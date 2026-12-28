package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const upMonBillingTestReply = `{
	"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token",
	"group_name":"Direct","group_rate_multiplier":0.8,"user_rate_multiplier":0.6,
	"resolved_rate_multiplier":0.6,"effective_rate_multiplier":0.6,"peak_rate_enabled":false,
	"observed_at":"2026-12-28T13:00:00Z"
}`

const upMonUsageTestReply = `{
	"isValid":true,"mode":"unrestricted","unit":"USD",
	"daily_usage":[{"date":"2026-12-27","actual_cost":1.1234567,"requests":3,"cost":999}],
	"usage":{"today":{"actual_cost":0,"requests":0},"total":{"actual_cost":123}}
}`

type upMonKeyProbeTestRepo struct {
	*upstreamBillingProbeAccountRepo
	target       UpMonProbeTarget
	listErr      error
	listCall     int
	listLimit    int
	beforeList   func(context.Context)
	beforeRecord func(context.Context)
	recorded     []map[string]decimal.Decimal
	at           time.Time
}

func (r *upMonKeyProbeTestRepo) ListDueUpMonKeyProbes(ctx context.Context, _ time.Time, limit int) ([]UpMonProbeTarget, error) {
	r.listCall++
	r.listLimit = limit
	if r.beforeList != nil {
		r.beforeList(ctx)
	}
	return []UpMonProbeTarget{r.target}, r.listErr
}

func (r *upMonKeyProbeTestRepo) RecordUpMonKeyProbe(ctx context.Context, _ UpMonProbeTarget, at time.Time, days map[string]decimal.Decimal) error {
	if r.beforeRecord != nil {
		r.beforeRecord(ctx)
	}
	r.recorded = append(r.recorded, days)
	r.at = at
	return nil
}

type upMonKeyProbeHTTPFunc func(*http.Request, string, int64, int) (*http.Response, error)

func (f upMonKeyProbeHTTPFunc) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	return f(req, proxy, accountID, concurrency)
}

func (f upMonKeyProbeHTTPFunc) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return f(req, proxy, accountID, concurrency)
}

func newUpMonKeyProbeTestRepo() (*upMonKeyProbeTestRepo, *Account) {
	target := UpMonProbeTarget{
		AccountID: 17, BindingID: 21, ChannelID: 1, GroupID: 2, KeyID: 3, ChannelRevision: 4,
		SiteURL: "https://upstream.example", GroupName: "Direct", Timezone: "Asia/Shanghai",
		KeySource: UpMonProbeKeySource("test-only-key"), Rate: decimal.RequireFromString("0.6"),
	}
	account := &Account{
		ID: target.AccountID, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive, Concurrency: 2,
		Credentials: map[string]any{"api_key": "test-only-key", "base_url": "https://upstream.example/v1/"},
		Extra: map[string]any{
			UpstreamBillingProbeEnabledExtraKey:     true,
			UpstreamBillingRateSyncEnabledExtraKey:  true,
			UpstreamBillingGroupSyncEnabledExtraKey: true,
		},
		UpstreamMonitorBinding: &UpstreamMonitorBindingState{
			BindingID: target.BindingID, ChannelID: target.ChannelID, GroupID: target.GroupID, RemoteKeyID: &target.KeyID,
			GroupName: target.GroupName, BaseRateSource: UpMonProbeSource,
		},
	}
	return &upMonKeyProbeTestRepo{
		upstreamBillingProbeAccountRepo: &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}},
		target:                          target,
	}, account
}

func TestUpMonKeyProbeRunDueUsesBoundKeyAndLeavesNormalProbesRunning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		disable bool
		listErr error
	}{
		{name: "with ledger"},
		{name: "optional list failed", listErr: errors.New("unavailable")},
		{name: "globally disabled", disable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, account := newUpMonKeyProbeTestRepo()
			repo.listErr = tc.listErr
			proxyID := int64(91)
			account.ProxyID = &proxyID
			account.Proxy = &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.example", Port: 8080}
			ordinary := &Account{
				ID: 32, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive,
				Credentials: map[string]any{"api_key": "ordinary-key", "base_url": "https://ordinary.example"},
				Extra:       map[string]any{UpstreamBillingProbeEnabledExtraKey: true},
			}
			repo.accounts[ordinary.ID] = ordinary
			var callsMu sync.Mutex
			var calls []string
			upstream := upMonKeyProbeHTTPFunc(func(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
				callsMu.Lock()
				calls = append(calls, req.URL.String())
				callsMu.Unlock()
				body := upMonBillingTestReply
				if req.URL.Path == "/v1/usage" {
					body = upMonUsageTestReply
				}
				if accountID == account.ID {
					require.Equal(t, http.MethodGet, req.Method)
					require.Equal(t, "Bearer test-only-key", req.Header.Get("Authorization"))
					require.Equal(t, "http://proxy.example:8080", proxy)
					require.Equal(t, 2, concurrency)
					require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
					require.Equal(t, HTTPUpstreamProfileOpenAI, HTTPUpstreamProfileFromContext(req.Context()))
					deadline, ok := req.Context().Deadline()
					require.True(t, ok)
					require.LessOrEqual(t, time.Until(deadline), upstreamBillingProbeRequestTimeout)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			settings := &upstreamBillingProbeSettingRepo{}
			if tc.disable {
				settings.values = map[string]string{SettingKeyUpstreamBillingProbeSettings: `{"enabled":false}`}
			}
			svc := newUpstreamBillingProbeTestService(repo, upstream, settings)
			now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
			svc.now = func() time.Time { return now }
			require.NoError(t, svc.RunDue(context.Background()))
			require.Nil(t, decodeUpstreamBillingProbeSnapshot(account.Extra))
			require.Nil(t, account.RateMultiplier)
			require.Empty(t, account.Name)
			if tc.disable {
				require.Empty(t, calls)
				require.Zero(t, repo.listCall)
				return
			}
			require.NotNil(t, decodeUpstreamBillingProbeSnapshot(ordinary.Extra))
			require.Equal(t, 1, repo.listCall)
			if tc.listErr != nil {
				require.Equal(t, []string{"https://ordinary.example/v1/sub2api/billing"}, calls)
				require.Empty(t, repo.recorded)
				return
			}
			require.ElementsMatch(t, []string{
				"https://ordinary.example/v1/sub2api/billing", "https://upstream.example/v1/sub2api/billing?include=group",
				"https://upstream.example/v1/usage?days=2&timezone=Asia%2FShanghai",
			}, calls)
			require.Equal(t, now, repo.at)
			require.Len(t, repo.recorded, 1)
			require.Equal(t, "1.1234567", repo.recorded[0]["2026-12-27"].String())
			require.Contains(t, repo.recorded[0], "2026-12-28")
			require.True(t, repo.recorded[0]["2026-12-28"].IsZero())
		})
	}
}

func TestUpMonKeyProbeRunDueSharesSlotsAndWaitsForBothBatches(t *testing.T) {
	repo, bound := newUpMonKeyProbeTestRepo()
	for id := int64(100); id < 100+upstreamBillingProbeMaxPerCycle; id++ {
		repo.accounts[id] = &Account{
			ID: id, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive,
			Credentials: map[string]any{"api_key": "ordinary-key", "base_url": "https://ordinary.example"},
			Extra:       map[string]any{UpstreamBillingProbeEnabledExtraKey: true},
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	monitorDeadline := make(chan time.Time, 1)
	ordinaryStarted := make(chan struct{}, upstreamBillingProbeMaxPerCycle)
	allowOrdinary := make(chan struct{})
	monitorRecording := make(chan struct{})
	allowMonitorWrite := make(chan struct{})
	repo.beforeList = func(ctx context.Context) {
		deadline, _ := ctx.Deadline()
		monitorDeadline <- deadline
	}
	repo.beforeRecord = func(ctx context.Context) {
		close(monitorRecording)
		select {
		case <-allowMonitorWrite:
		case <-ctx.Done():
		}
	}
	upstream := upMonKeyProbeHTTPFunc(func(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
		body := upMonBillingTestReply
		if accountID != bound.ID {
			ordinaryStarted <- struct{}{}
			select {
			case <-allowOrdinary:
			case <-req.Context().Done():
			}
		} else if req.URL.Path == "/v1/usage" {
			body = upMonUsageTestReply
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	svc := newUpstreamBillingProbeTestService(repo, upstream, &upstreamBillingProbeSettingRepo{})
	svc.now = func() time.Time { return time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC) }
	startedAt := time.Now()
	result := make(chan error, 1)
	go func() { result <- svc.RunDue(ctx) }()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	select {
	case deadline := <-monitorDeadline:
		require.WithinDuration(t, startedAt.Add(time.Minute), deadline, 2*time.Second)
	case <-timeout.C:
		t.Fatal("monitor did not list in the active cycle")
	}
	for range upstreamBillingProbeConcurrency - 1 {
		select {
		case <-ordinaryStarted:
		case <-timeout.C:
			t.Fatal("regular probe did not receive its slot")
		}
	}
	select {
	case <-monitorRecording:
	case <-timeout.C:
		t.Fatal("regular batch blocked the monitor sample")
	}
	require.Equal(t, upstreamBillingProbeConcurrency, len(svc.probeSlots))
	require.Empty(t, ordinaryStarted)
	close(allowOrdinary)
	for range upstreamBillingProbeMaxPerCycle - (upstreamBillingProbeConcurrency - 1) {
		select {
		case <-ordinaryStarted:
		case <-timeout.C:
			t.Fatal("monitor write blocked the regular batch")
		}
	}
	select {
	case <-result:
		t.Fatal("runner returned before the monitor write")
	default:
	}
	close(allowMonitorWrite)
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-timeout.C:
		t.Fatal("runner failed to finish both batches")
	}
	require.Len(t, repo.recorded, 1)
	require.Equal(t, upMonKeyProbeMaxPerCycle, repo.listLimit)
}

func TestUpMonKeyProbeRefusesIdentityDriftAndMidnight(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		change func(*Account, *time.Time, *string)
		when   int
		calls  int
	}{
		{name: "disabled before request", change: func(a *Account, _ *time.Time, _ *string) { a.Extra[UpstreamBillingProbeEnabledExtraKey] = false }},
		{name: "wrong binding", change: func(a *Account, _ *time.Time, _ *string) { a.UpstreamMonitorBinding.BaseRateSource = "admin" }},
		{name: "wrong site", change: func(a *Account, _ *time.Time, _ *string) { a.Credentials["base_url"] = "https://elsewhere.example/v1" }},
		{name: "unverified group", when: 1, calls: 1, change: func(_ *Account, _ *time.Time, body *string) {
			*body = strings.Replace(*body, `"Direct"`, `"Other"`, 1)
		}},
		{name: "changed remote rate", when: 1, calls: 1, change: func(_ *Account, _ *time.Time, body *string) {
			*body = strings.ReplaceAll(*body, "0.6", "0.7")
		}},
		{name: "redirect", status: http.StatusFound, calls: 1},
		{name: "disabled during billing", when: 1, calls: 1, change: func(a *Account, _ *time.Time, _ *string) {
			a.Extra[UpstreamBillingProbeEnabledExtraKey] = false
		}},
		{name: "oversized response", when: 2, calls: 2, change: func(_ *Account, _ *time.Time, body *string) {
			*body += strings.Repeat(" ", upstreamBillingProbeMaxBodyBytes)
		}},
		{name: "key rotated in flight", when: 2, calls: 2, change: func(a *Account, _ *time.Time, _ *string) { a.Credentials["api_key"] = "rotated" }},
		{name: "binding changed in flight", when: 2, calls: 2, change: func(a *Account, _ *time.Time, _ *string) { a.UpstreamMonitorBinding = nil }},
		{name: "midnight during fetch", when: 2, calls: 2, change: func(_ *Account, now *time.Time, _ *string) { *now = now.Add(time.Second) }},
		{name: "midnight during billing", when: 1, calls: 1, change: func(_ *Account, now *time.Time, _ *string) { *now = now.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, account := newUpMonKeyProbeTestRepo()
			now := time.Date(2026, 12, 28, 15, 59, 59, 0, time.UTC)
			if tc.when == 0 && tc.change != nil {
				tc.change(account, &now, nil)
			}
			calls := 0
			upstream := upMonKeyProbeHTTPFunc(func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				calls++
				body := upMonBillingTestReply
				if req.URL.Path == "/v1/usage" {
					body = upMonUsageTestReply
				}
				if calls == tc.when && tc.change != nil {
					tc.change(account, &now, &body)
				}
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			svc := newUpstreamBillingProbeTestService(repo, upstream, &upstreamBillingProbeSettingRepo{})
			svc.now = func() time.Time { return now }
			svc.probeUpMonKey(context.Background(), repo, repo.target)
			require.Empty(t, repo.recorded)
			require.Equal(t, tc.calls, calls)
		})
	}
}

func TestParseUpMonKeyProbeDaysRequiresExplicitDailyCharges(t *testing.T) {
	valid := strings.Replace(upMonUsageTestReply, `"daily_usage":[`, `"daily_usage":[{"date":"2026-12-28","actual_cost":0.5,"requests":1},`, 1)
	days := parseUpMonKeyProbeDays([]byte(valid), "2026-12-28", "2026-12-27")
	require.Equal(t, "0.5", days["2026-12-28"].String())
	yesterday := `{"date":"2026-12-27","actual_cost":1.1234567,"requests":3,"cost":999}`
	emptyDaily := strings.Replace(upMonUsageTestReply, yesterday, "", 1)
	days = parseUpMonKeyProbeDays([]byte(emptyDaily), "2026-12-28", "2026-12-27")
	require.Equal(t, map[string]decimal.Decimal{"2026-12-28": decimal.Zero}, days)
	todayOnly := strings.Replace(upMonUsageTestReply, yesterday, `{"date":"2026-12-28","actual_cost":2.5,"requests":1}`, 1)
	days = parseUpMonKeyProbeDays([]byte(todayOnly), "2026-12-28", "2026-12-27")
	require.Equal(t, map[string]decimal.Decimal{"2026-12-28": decimal.RequireFromString("2.5")}, days)
	for _, tc := range []struct{ name, old, new string }{
		{"invalid key", `"isValid":true`, `"isValid":false`},
		{"unknown mode", `"unrestricted"`, `"estimated"`},
		{"other unit", `"USD"`, `"CNY"`},
		{"missing daily", `"daily_usage"`, `"old_usage"`},
		{"daily null", `[{"date":"2026-12-27","actual_cost":1.1234567,"requests":3,"cost":999}]`, "null"},
		{"yesterday cost absent", `"actual_cost":1.1234567,`, ""},
		{"yesterday cost quoted", `"actual_cost":1.1234567`, `"actual_cost":"1.1234567"`},
		{"yesterday cost too large", `"actual_cost":1.1234567`, `"actual_cost":1e2147483647`},
		{"yesterday cost negative", `"actual_cost":1.1234567`, `"actual_cost":-1`},
		{"yesterday requests absent", `"requests":3,`, ""},
		{"yesterday requests negative", `"requests":3`, `"requests":-1`},
		{"yesterday requests fractional", `"requests":3`, `"requests":0.9`},
		{"today requests found without daily charge", `"requests":0`, `"requests":1`},
		{"today summary cost absent", `"actual_cost":0,`, ""},
		{"today summary cost nonzero", `"actual_cost":0,`, `"actual_cost":1,`},
		{"today summary count absent", `"requests":0`, `"ignored":0`},
		{"duplicate day", `"daily_usage":[`, `"daily_usage":[{"date":"2026-12-27","actual_cost":0,"requests":0},`},
		{"different dates", `"daily_usage":[`, `"daily_usage":[{"date":"2026-12-26","actual_cost":0,"requests":0},`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, upMonUsageTestReply, tc.old)
			body := strings.Replace(upMonUsageTestReply, tc.old, tc.new, 1)
			require.Nil(t, parseUpMonKeyProbeDays([]byte(body), "2026-12-28", "2026-12-27"))
		})
	}
}

func TestParseUpMonKeyProbeDaysAcceptsQuotaLimitedUSD(t *testing.T) {
	quotaLimited := strings.Replace(upMonUsageTestReply, `"mode":"unrestricted","unit":"USD"`,
		`"mode":"quota_limited","unit":"USD","status":"quota_exhausted","quota":{"limit":5,"used":5,"remaining":0,"unit":"USD"}`, 1)
	days := parseUpMonKeyProbeDays([]byte(quotaLimited), "2026-12-28", "2026-12-27")
	require.Len(t, days, 2)
	require.Equal(t, "1.1234567", days["2026-12-27"].String())
	require.True(t, days["2026-12-28"].IsZero())
	for _, body := range []string{
		strings.Replace(quotaLimited, `,"unit":"USD"`, "", 1),
		strings.Replace(quotaLimited, `"unit":"USD"`, `"unit":"CNY"`, 1),
		strings.Replace(quotaLimited, `"isValid":true`, `"isValid":false`, 1),
		strings.Replace(quotaLimited, `"actual_cost":1.1234567`, `"actual_cost":-1`, 1),
	} {
		require.Nil(t, parseUpMonKeyProbeDays([]byte(body), "2026-12-28", "2026-12-27"))
	}
}

func TestUpMonProbeSiteMatches(t *testing.T) {
	require.True(t, UpMonProbeSiteMatches("https://upstream.example", "https://UPSTREAM.EXAMPLE/v1/"))
	require.True(t, UpMonProbeSiteMatches("https://upstream.example:8443", "https://upstream.example:8443/v1"))
	for _, base := range []string{
		"http://upstream.example/v1", "https://upstream.example:443", "https://elsewhere.example",
		"https://upstream.example/v2", "https://upstream.example/prefix/v1", "https://upstream.example/%76%31",
		"https://upstream.example?", "https://upstream.example#", "https://user@upstream.example",
	} {
		require.False(t, UpMonProbeSiteMatches("https://upstream.example", base), base)
	}
	require.Equal(t, "billing_probe:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", UpMonProbeKeySource("abc"))
	require.NotEqual(t, UpMonProbeKeySource("abc"), UpMonProbeKeySource(" abc "))
}
