//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// V3 must be independent of V1/V2's global switches (ADR 0008). These tests pin
// that down from the service side: the only thing that decides whether V3 runs is
// channel_monitor_v3_config.enabled.

type channelMonitorV3RepoStub struct {
	cfg         *ChannelMonitorV3Config
	groups      map[int64]ChannelMonitorV3GroupInfo
	monitorable []ChannelMonitorV3MonitorableGroup
	cacheRates  map[int64]float64
	traffic     map[int64][]time.Time
	keys        map[int64]ChannelMonitorV3ProbeCredential
	mu          sync.Mutex
	samples     []ChannelMonitorV3ProbeSample
	updates     int
	lastUpdate  ChannelMonitorV3Config
	conflict    bool
}

func (r *channelMonitorV3RepoStub) ProbeKeyGroups(context.Context, []int64) (map[int64]bool, error) {
	return nil, nil
}
func (r *channelMonitorV3RepoStub) EnsureProbeKey(_ context.Context, groupID int64) (ChannelMonitorV3ProbeCredential, error) {
	if r.keys == nil {
		return ChannelMonitorV3ProbeCredential{GroupID: groupID}, nil
	}
	if key, ok := r.keys[groupID]; ok {
		return key, nil
	}
	return ChannelMonitorV3ProbeCredential{}, ErrChannelMonitorMissingAPIKey
}

func (r *channelMonitorV3RepoStub) GetConfig(context.Context) (*ChannelMonitorV3Config, error) {
	if r.cfg == nil {
		return defaultTestV3Config(), nil
	}
	return r.cfg, nil
}

func (r *channelMonitorV3RepoStub) UpdateConfig(_ context.Context, cfg ChannelMonitorV3Config, _ int) (*ChannelMonitorV3Config, error) {
	if r.conflict {
		return nil, ErrChannelMonitorV3ConfigConflict
	}
	r.updates++
	// 深拷贝分组切片：服务层返回前会对配置做 redact（清空密文），如果 lastUpdate
	// 与返回值的 Groups 共用底层数组，redact 会把断言要看的密文一起擦掉。
	r.lastUpdate = cfg
	r.lastUpdate.Groups = cloneV3Groups(cfg.Groups)
	cfg.Version = 2
	r.cfg = &cfg
	return &cfg, nil
}

// cloneV3Groups 复制分组切片与其内部的探针配置，避免测试断言被 redact 影响。
func cloneV3Groups(groups []ChannelMonitorV3Group) []ChannelMonitorV3Group {
	if groups == nil {
		return nil
	}
	out := make([]ChannelMonitorV3Group, len(groups))
	for i, group := range groups {
		out[i] = group
		out[i].Models = append([]string{}, group.Models...)
		out[i].Probe.ExtraModels = append([]string{}, group.Probe.ExtraModels...)
	}
	return out
}

func (r *channelMonitorV3RepoStub) InsertProbeSamples(ctx context.Context, samples []ChannelMonitorV3ProbeSample) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.samples = append(r.samples, samples...)
	return nil
}

func (r *channelMonitorV3RepoStub) ListProbeSamples(context.Context, time.Time, time.Time) ([]ChannelMonitorV3ProbeSample, error) {
	return r.samples, nil
}

func (r *channelMonitorV3RepoStub) LoadMonitorableGroups(context.Context, []int64) (map[int64]ChannelMonitorV3GroupInfo, error) {
	if r.groups == nil {
		return map[int64]ChannelMonitorV3GroupInfo{}, nil
	}
	return r.groups, nil
}

func (r *channelMonitorV3RepoStub) ListMonitorableGroups(context.Context) ([]ChannelMonitorV3MonitorableGroup, error) {
	return r.monitorable, nil
}

func (r *channelMonitorV3RepoStub) GroupCacheRates(context.Context, []int64, int) (map[int64]float64, error) {
	return r.cacheRates, nil
}

func (r *channelMonitorV3RepoStub) GroupHasOrganicTraffic(_ context.Context, groupID int64, start, end time.Time) (bool, error) {
	for _, seen := range r.traffic[groupID] {
		if !seen.Before(start) && seen.Before(end) {
			return true, nil
		}
	}
	return false, nil
}

func (r *channelMonitorV3RepoStub) GroupHasProbeSample(_ context.Context, groupID int64, start, end time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sample := range r.samples {
		if sample.GroupID == groupID && !sample.CheckedAt.Before(start) && sample.CheckedAt.Before(end) {
			return true, nil
		}
	}
	return false, nil
}

func defaultTestV3Config() *ChannelMonitorV3Config {
	return &ChannelMonitorV3Config{
		Version:                1,
		Enabled:                false,
		Groups:                 []ChannelMonitorV3Group{},
		CacheAverageWindowDays: ChannelMonitorV3DefaultCacheAverageWindowDays,
	}
}

type channelMonitorV3ProberFunc func(context.Context, ChannelMonitorV3ProbeCredential, string) (*int, error)

func (fn channelMonitorV3ProberFunc) ProbeGroup(ctx context.Context, key ChannelMonitorV3ProbeCredential, model string) (*int, error) {
	return fn(ctx, key, model)
}

// enabledV3Config is a config that is on and has one probed group.
func enabledV3Config() *ChannelMonitorV3Config {
	cfg := defaultTestV3Config()
	cfg.Enabled = true
	cfg.Groups = []ChannelMonitorV3Group{{GroupID: 7, Enabled: true, ProbeEnabled: true}}
	cfg.Groups[0].Probe = ChannelMonitorV3Probe{
		Endpoint:        "https://api.openai.com",
		APIKeyEncrypted: "ciphertext",
		Provider:        MonitorProviderAnthropic,
		PrimaryModel:    "claude-sonnet-4",
		ExtraModels:     []string{},
		IntervalSeconds: 300,
	}
	return cfg
}

// (a) Global channel_monitor_enabled / channel_monitor_mode are not consulted.
// The V3 runner has no dependency on the setting service at all, so turning the V1
// feature off cannot influence it. This test proves the runner probes with the
// global switches off, and that nothing but V3's own switch stops it.
func TestChannelMonitorV3ProbeRunnerIgnoresGlobalMonitorSwitches(t *testing.T) {
	repo := &channelMonitorV3RepoStub{cfg: enabledV3Config()}
	calls := 0
	prober := channelMonitorV3ProberFunc(func(_ context.Context, _ ChannelMonitorV3ProbeCredential, _ string) (*int, error) {
		calls++
		return nil, nil
	})
	runner := NewChannelMonitorV3ProbeRunner(NewChannelMonitorV3Service(repo), prober, nil)

	// The global V1 feature switch is off and the mode is v1. V3 must not care.
	if err := runner.ProbeOnce(context.Background()); err != nil {
		t.Fatalf("V3 must run while the global channel monitor is off, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected exactly one probe round, got %d", calls)
	}
	if len(repo.samples) != 1 {
		t.Fatalf("probe samples must be persisted, got %d", len(repo.samples))
	}

	// Flipping V3's own switch off is what stops it.
	repo.cfg.Enabled = false
	if err := runner.ProbeOnce(context.Background()); !errors.Is(err, ErrChannelMonitorV3ProbeDisabled) {
		t.Fatalf("V3's own switch must gate it, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("a disabled V3 must not probe, got %d calls", calls)
	}
}

func TestChannelMonitorV3ServicePublicStatusTracksOnlyItsOwnSwitch(t *testing.T) {
	repo := &channelMonitorV3RepoStub{cfg: defaultTestV3Config()}
	svc := NewChannelMonitorV3Service(repo)

	status, err := svc.PublicStatus(context.Background())
	if err != nil {
		t.Fatalf("public status: %v", err)
	}
	if status["enabled"] {
		t.Fatal("V3 must report disabled when its own switch is off")
	}

	repo.cfg = enabledV3Config()
	status, err = svc.PublicStatus(context.Background())
	if err != nil {
		t.Fatalf("public status: %v", err)
	}
	if !status["enabled"] {
		t.Fatal("V3 must report enabled from its own switch")
	}
}

// (b) V3 does not consult model_allowlist / model_pricing / platforms. The
// repository contract only exposes group name + platform, and the derived V2
// config carries an empty model list — which is exactly "no allow-list".
func TestChannelMonitorV3DeriveScopeKeepsGroupsWithoutAllowlistOrPricing(t *testing.T) {
	cfg := enabledV3Config()
	cfg.Groups = []ChannelMonitorV3Group{
		{GroupID: 7, Enabled: true},
		{GroupID: 9, Enabled: true},
		{GroupID: 11, Enabled: false},
	}
	// Note the group info carries nothing but a name and a platform: there is no
	// allow-list or pricing field for V3 to filter on.
	groups := map[int64]ChannelMonitorV3GroupInfo{
		7:  {Name: "claude-main", Platform: "anthropic"},
		9:  {Name: "gpt-main", Platform: "openai"},
		11: {Name: "disabled-one", Platform: "openai"},
	}

	scope := cfg.DeriveScope(groups)
	if len(scope.GroupIDs) != 2 || scope.GroupIDs[0] != 7 || scope.GroupIDs[1] != 9 {
		t.Fatalf("only enabled groups belong in scope, got %v", scope.GroupIDs)
	}
	if len(scope.Platforms) != 2 || scope.Platforms[0] != "anthropic" || scope.Platforms[1] != "openai" {
		t.Fatalf("platforms must be derived from the selected groups, got %v", scope.Platforms)
	}
	if scope.Empty() {
		t.Fatal("a scope with two groups must not be empty")
	}

	// Unknown / deleted groups drop out instead of leaving a permanent empty card.
	groups[9] = ChannelMonitorV3GroupInfo{}
	scope = cfg.DeriveScope(groups)
	if len(scope.GroupIDs) != 2 {
		t.Fatalf("a group with an empty platform is still a group, got %v", scope.GroupIDs)
	}
	delete(groups, 9)
	scope = cfg.DeriveScope(groups)
	if len(scope.GroupIDs) != 1 || scope.GroupIDs[0] != 7 {
		t.Fatalf("a deleted group must not stay on the board, got %v", scope.GroupIDs)
	}
}

// The V3 board must refuse to serve anything while its own switch is off, and it
// must not fall back to V1/V2 data to fill the gap.
func TestChannelMonitorV3BoardRequiresItsOwnSwitch(t *testing.T) {
	repo := &channelMonitorV3RepoStub{cfg: defaultTestV3Config()}
	svc := NewChannelMonitorV3Service(repo)

	if _, err := svc.Snapshot(context.Background(), ChannelMonitorV2Filter{}, true); !errors.Is(err, ErrChannelMonitorDisabled) {
		t.Fatalf("snapshot must be refused while V3 is off, got %v", err)
	}
	if _, err := svc.Matrix(context.Background(), ChannelMonitorV2Filter{}, ChannelMonitorV2GroupByPlatformGroup, true); !errors.Is(err, ErrChannelMonitorDisabled) {
		t.Fatalf("matrix must be refused while V3 is off, got %v", err)
	}
}

func TestChannelMonitorV3ProbeRunnerUsesCurrentBucketAndKeepsGroupsIndependent(t *testing.T) {
	at := time.Date(2026, time.November, 8, 10, 5, 1, 0, time.UTC)
	cfg := enabledV3Config()
	for _, id := range []int64{9, 11, 13} {
		cfg.Groups = append(cfg.Groups, ChannelMonitorV3Group{GroupID: id, Enabled: true, ProbeEnabled: true,
			Probe:  ChannelMonitorV3Probe{PrimaryModel: "gpt-5", IntervalSeconds: 120, ExtraModels: []string{"ignored"}},
			Models: []string{"ignored"},
		})
	}
	repo := &channelMonitorV3RepoStub{cfg: cfg,
		traffic: map[int64][]time.Time{9: {at.Add(-2 * time.Second)}, 11: {at.Add(-time.Millisecond)}},
		keys:    map[int64]ChannelMonitorV3ProbeCredential{7: {GroupID: 7, Key: "group-7"}, 9: {GroupID: 9, Key: "group-9"}},
	}
	slow := make(chan struct{})
	fast := make(chan struct{})
	prober := channelMonitorV3ProberFunc(func(ctx context.Context, key ChannelMonitorV3ProbeCredential, model string) (*int, error) {
		switch key.GroupID {
		case 7:
			if key.Key != "group-7" || model != "claude-sonnet-4" {
				t.Error("unexpected slow target")
			}
			select {
			case <-slow:
			case <-ctx.Done():
			}
			return nil, errors.New("probe timed out")
		case 9:
			if key.Key != "group-9" || model != "gpt-5" {
				t.Error("unexpected fast target")
			}
			close(fast)
			ttft := 12
			return &ttft, nil
		default:
			t.Errorf("unexpected probe for busy or invalid group %d", key.GroupID)
			return nil, nil
		}
	})
	runner := NewChannelMonitorV3ProbeRunner(NewChannelMonitorV3Service(repo), prober, nil)
	runner.now = func() time.Time { return at }
	done := make(chan error, 1)
	go func() { done <- runner.ProbeOnce(t.Context()) }()
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		close(slow)
		t.Fatal("group 9 must start while group 7 is still waiting")
	}
	close(slow)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	samples := make(map[int64]ChannelMonitorV3ProbeSample)
	for _, sample := range repo.samples {
		samples[sample.GroupID] = sample
	}
	if len(samples) != 3 || samples[7].Success || samples[7].Model != "claude-sonnet-4" ||
		!samples[9].Success || samples[9].TTFTMs == nil || samples[9].Model != "gpt-5" || samples[13].Success || samples[13].Model != "gpt-5" {
		t.Fatalf("incorrect probe samples: %+v", repo.samples)
	}
}

func TestChannelMonitorV3ProbeRunnerKeepsCadenceAndWaitsForTraffic(t *testing.T) {
	cfg := enabledV3Config()
	cfg.Groups[0].Probe.IntervalSeconds = 300
	for i, interval := range []int{300, 120, 3600} {
		cfg.Groups = append(cfg.Groups, ChannelMonitorV3Group{GroupID: int64(8 + i), Enabled: true, ProbeEnabled: true,
			Probe: ChannelMonitorV3Probe{PrimaryModel: "gpt-5", IntervalSeconds: interval}})
	}
	at := time.Date(2026, time.November, 8, 10, 0, 0, 0, time.UTC)
	repo := &channelMonitorV3RepoStub{cfg: cfg, traffic: map[int64][]time.Time{
		7: {at.Add(-time.Second)}, // Prior bucket only.
		8: {at.Add(8 * time.Second), at.Add(308 * time.Second), at.Add(608 * time.Second), at.Add(3308 * time.Second)},
	}}
	var calls [4]int
	var mu sync.Mutex
	prober := channelMonitorV3ProberFunc(func(_ context.Context, key ChannelMonitorV3ProbeCredential, _ string) (*int, error) {
		mu.Lock()
		calls[key.GroupID-7]++
		mu.Unlock()
		return nil, nil
	})
	for _, step := range []struct {
		seconds int
		want    [4]int // Idle 300s, busy 300s, idle 120s, idle 3600s.
	}{
		{0, [4]int{}}, {10, [4]int{}}, {89, [4]int{}}, {90, [4]int{0, 0, 1, 0}},
		{210, [4]int{0, 0, 2, 0}}, {270, [4]int{1, 0, 2, 0}},
		{300, [4]int{1, 0, 2, 0}}, {310, [4]int{1, 0, 2, 0}},
		{330, [4]int{1, 0, 3, 0}}, {450, [4]int{1, 0, 4, 0}},
		{570, [4]int{2, 0, 5, 0}}, {599, [4]int{2, 0, 5, 0}},
		{600, [4]int{2, 0, 5, 0}}, {690, [4]int{2, 0, 6, 0}},
		{3570, [4]int{3, 0, 7, 1}}, {3571, [4]int{3, 0, 7, 1}},
		{3600, [4]int{3, 0, 7, 1}},
	} {
		now := at.Add(time.Duration(step.seconds) * time.Second)
		// A fresh runner at each timestamp exercises recovery using persisted samples.
		runner := NewChannelMonitorV3ProbeRunner(NewChannelMonitorV3Service(repo), prober, nil)
		runner.now = func() time.Time { return now }
		runner.schedule(t.Context(), make(map[int64]chan struct{}))
		runner.workers.Wait()
		if calls != step.want {
			t.Fatalf("at %s upstream calls = %v, want %v", runner.now().Format(time.TimeOnly), calls, step.want)
		}
	}
	t.Logf("upstream calls after bucket changes/restarts: idle 300s=%d, busy 300s=%d, idle 120s=%d, idle 3600s=%d", calls[0], calls[1], calls[2], calls[3])
}

func TestChannelMonitorV3ProbeRunnerPersistsTimedOutRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &channelMonitorV3RepoStub{cfg: enabledV3Config()}
		prober := channelMonitorV3ProberFunc(func(ctx context.Context, _ ChannelMonitorV3ProbeCredential, _ string) (*int, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		runner := NewChannelMonitorV3ProbeRunner(NewChannelMonitorV3Service(repo), prober, nil)
		startedAt := time.Now().Truncate(5 * time.Minute).Add(5*time.Minute - 500*time.Millisecond)
		started := time.Now()
		runner.now = func() time.Time { return startedAt.Add(time.Since(started)) }
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := runner.ProbeOnce(ctx); err != nil {
			t.Fatalf("a completed timeout must be persisted: %v", err)
		}
		if len(repo.samples) != 1 || repo.samples[0].Success || repo.samples[0].Model != "claude-sonnet-4" || repo.samples[0].TTFTMs != nil {
			t.Fatalf("expected one failed sample with its original model and no TTFT, got %+v", repo.samples)
		}
		if !repo.samples[0].CheckedAt.Equal(startedAt) || runner.now().Truncate(5*time.Minute).Equal(startedAt.Truncate(5*time.Minute)) {
			t.Fatalf("timeout crossed the bucket boundary, sample must stay at %s, got %s", startedAt, repo.samples[0].CheckedAt)
		}
	})
}
