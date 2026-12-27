//go:build integration

package handler_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
)

// gc320 B3 验收（#2290 / #2327 / 明镜 round2 B3 阻断）。
//
// 必须证明的四件事，全部走「与实际启动相同的绑定方式」：
//  1. 认证缓存真实启用且先证明命中（不是零值 cfg 的关闭态）；
//  2. 业务 reset-quota 之后同一 Key 的**下一笔**请求即恢复，不等 TTL、不人工清缓存；
//  3. 打满后的拒绝不产生任何扣款，重放不二次扣；
//  4. 生产形态（L1 短 TTL + L2 长 TTL）下也必须恢复——这正是原先被 L2 旧快照挡住 300s 的场景。
//
// 绑定方式与 cmd/server/wire_gen.go 的业务构造点一致：
//
//	apiKeys  := service.NewAPIKeyService(...)                  // 认证中间件用的那一份
//	teamSvc  := service.ProvideTeamService(repo, nil, apiKeys) // 同一个 apiKeys 注入失效能力
//
// 因此失效作用于「正在校验同一 Key 的那份缓存」。

const gc320B3DefaultDSN = "postgres://postgres@127.0.0.1:55460/gc320_team_lifecycle?sslmode=disable"

type gc320B3Fixture struct {
	t       *testing.T
	db      *sql.DB
	apiKeys *service.APIKeyService
	billing *service.BillingCacheService
	teamSvc *service.TeamService
	team    *gc320TeamFixture
	l2      *gc320B3L2Cache
}

// gc320B3L2Cache 模拟生产 Redis（L2）：带 TTL 语义，只实现认证快照四个方法。
type gc320B3L2Cache struct {
	service.APIKeyCache
	data map[string]gc320B3L2Entry
}

type gc320B3L2Entry struct {
	entry   *service.APIKeyAuthCacheEntry
	expires time.Time
}

func newGC320B3L2Cache() *gc320B3L2Cache {
	return &gc320B3L2Cache{data: map[string]gc320B3L2Entry{}}
}

func (c *gc320B3L2Cache) GetAuthCache(_ context.Context, key string) (*service.APIKeyAuthCacheEntry, error) {
	e, ok := c.data[key]
	if !ok || time.Now().After(e.expires) {
		return nil, nil
	}
	return e.entry, nil
}

func (c *gc320B3L2Cache) SetAuthCache(_ context.Context, key string, entry *service.APIKeyAuthCacheEntry, ttl time.Duration) error {
	c.data[key] = gc320B3L2Entry{entry: entry, expires: time.Now().Add(ttl)}
	return nil
}

func (c *gc320B3L2Cache) DeleteAuthCache(_ context.Context, key string) error {
	delete(c.data, key)
	return nil
}

func (c *gc320B3L2Cache) PublishAuthCacheInvalidation(_ context.Context, _ string) error { return nil }

// newGC320B3Fixture 用与业务启动相同的绑定方式装配，并启用 L1/L2 缓存。
// l1TTLSeconds / l2TTLSeconds 与 internal/config/config.go 的生产默认口径一致可调。
//
// bindInvalidator=false 用于「红」对照：只把 NewTeamService 直接构出来、不注入失效器，
// 等价于改造前的生产形态，用来证明「没有这条同步驱逐就一定失败」。
func newGC320B3FixtureOpts(t *testing.T, db *sql.DB, l1TTLSeconds, l2TTLSeconds int, l2 service.APIKeyCache, bindInvalidator bool) *gc320B3Fixture {
	t.Helper()

	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1.0
	// 生产默认：l1_size=65535, l1_ttl_seconds=15, l2_ttl_seconds=300（config.go:2542-2544）。
	cfg.APIKeyAuth.L1Size = 4096
	cfg.APIKeyAuth.L1TTLSeconds = l1TTLSeconds
	cfg.APIKeyAuth.L2TTLSeconds = l2TTLSeconds
	cfg.APIKeyAuth.NegativeTTLSeconds = 0
	cfg.APIKeyAuth.JitterPercent = 0
	cfg.APIKeyAuth.Singleflight = true

	teamRepo := repository.NewTeamCollaborationRepository(db)
	// 注意：entsql.OpenDB 包装的是调用方传入的共享 *sql.DB，
	// 关闭 ent 客户端会连带关闭父连接池（后续子测试报 "database is closed"），
	// 故此处不注册 Close——连接池生命周期归调用方。
	entClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	userRepo := repository.NewUserRepository(entClient, db)
	apiKeyRepo := repository.NewAPIKeyRepository(entClient, db)

	billing := service.NewBillingCacheService(nil, userRepo, nil, apiKeyRepo, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	billing.SetTeamRepository(teamRepo)

	apiKeys := service.NewAPIKeyService(apiKeyRepo, userRepo, nil, nil, nil, l2, cfg)
	var teamSvc *service.TeamService
	if bindInvalidator {
		// 业务构造点同款绑定：同一个 apiKeys 既做认证又做驱逐。
		teamSvc = service.ProvideTeamService(teamRepo, nil, apiKeys)
	} else {
		// 红对照：改造前的构造方式（无失效注入）。
		teamSvc = service.NewTeamService(teamRepo, nil)
	}

	f := &gc320B3Fixture{
		t: t, db: db, apiKeys: apiKeys, billing: billing, teamSvc: teamSvc,
		team: newGC320TeamFixtureForDB(t, db),
	}
	if c, ok := l2.(*gc320B3L2Cache); ok {
		f.l2 = c
	}
	return f
}

func newGC320B3Fixture(t *testing.T, db *sql.DB, l1TTLSeconds, l2TTLSeconds int, l2 service.APIKeyCache) *gc320B3Fixture {
	return newGC320B3FixtureOpts(t, db, l1TTLSeconds, l2TTLSeconds, l2, true)
}

func gc320B3CacheKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func (f *gc320B3Fixture) createTeamDirect(ownerID int64, name string) int64 {
	f.t.Helper()
	var teamID int64
	require.NoError(f.t, f.db.QueryRow(
		`INSERT INTO teams (name, owner_user_id, status) VALUES ($1, $2, 'active') RETURNING id`,
		name, ownerID,
	).Scan(&teamID))
	_, err := f.db.Exec(
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used)
		 VALUES ($1, $2, 'owner', 'active', 0, 0)`, teamID, ownerID)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { f.team.cleanupTeam(teamID) })
	return teamID
}

func (f *gc320B3Fixture) addMember(teamID, userID int64, role string, quotaLimit, quotaUsed float64) int64 {
	f.t.Helper()
	var id int64
	require.NoError(f.t, f.db.QueryRow(
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used)
		 VALUES ($1, $2, $3, 'active', $4, $5) RETURNING id`,
		teamID, userID, role, quotaLimit, quotaUsed,
	).Scan(&id))
	return id
}

func (f *gc320B3Fixture) insertKey(userID int64, teamID *int64, plain string) int64 {
	f.t.Helper()
	var id int64
	var err error
	if teamID != nil {
		err = f.db.QueryRow(
			`INSERT INTO api_keys (user_id, team_id, key, name, status, quota, quota_used)
			 VALUES ($1, $2, $3, 'b3-key', 'active', 0, 0) RETURNING id`,
			userID, *teamID, plain,
		).Scan(&id)
	} else {
		err = f.db.QueryRow(
			`INSERT INTO api_keys (user_id, key, name, status, quota, quota_used)
			 VALUES ($1, $2, 'b3-key', 'active', 0, 0) RETURNING id`,
			userID, plain,
		).Scan(&id)
	}
	require.NoError(f.t, err)
	return id
}

func (f *gc320B3Fixture) elig(k *service.APIKey) error {
	return f.billing.CheckBillingEligibility(context.Background(), k.User, k, k.Group, nil, "")
}

func (f *gc320B3Fixture) memberQuotaUsed(memberID int64) float64 {
	f.t.Helper()
	var v float64
	require.NoError(f.t, f.db.QueryRow(
		`SELECT quota_used::double precision FROM team_members WHERE id = $1`, memberID).Scan(&v))
	return v
}

// gc320B3Wallet 团队钱包/成员配额/账本行数的只读快照（用于「拒绝零新增」断言）。
type gc320B3Wallet struct {
	TeamBalance float64
	MemberQuota float64
	LedgerRows  int
	UsageLogs   int
}

func (f *gc320B3Fixture) wallet(teamID, memberID, userID int64) gc320B3Wallet {
	f.t.Helper()
	var w gc320B3Wallet
	require.NoError(f.t, f.db.QueryRow(
		`SELECT balance::double precision FROM teams WHERE id = $1`, teamID).Scan(&w.TeamBalance))
	require.NoError(f.t, f.db.QueryRow(
		`SELECT quota_used::double precision FROM team_members WHERE id = $1`, memberID).Scan(&w.MemberQuota))
	require.NoError(f.t, f.db.QueryRow(
		`SELECT COUNT(*) FROM team_wallet_ledger WHERE team_id = $1`, teamID).Scan(&w.LedgerRows))
	require.NoError(f.t, f.db.QueryRow(
		`SELECT COUNT(*) FROM usage_logs WHERE user_id = $1`, userID).Scan(&w.UsageLogs))
	return w
}

// TestGC320B3RedControlResetQuotaWithoutBinding 是主用例的红对照：
// 同一场景、同一 L1=120s 配置，只是不注入失效器（等价改造前的生产形态）。
// reset-quota 之后同一 Key 的下一笔**必须仍被拒**——否则主用例无法证明修复生效。
func TestGC320B3RedControlResetQuotaWithoutBinding(t *testing.T) {
	db := newGC320TeamFixture(t).db
	f := newGC320B3FixtureOpts(t, db, 120, 0, nil, false)
	ctx := context.Background()

	owner, _ := f.team.createUser("b3red_owner")
	member, _ := f.team.createUser("b3red_member")
	teamID := f.createTeamDirect(owner, "B3 RED")
	_, err := f.db.Exec(`UPDATE teams SET balance = 100 WHERE id = $1`, teamID)
	require.NoError(t, err)
	memberRow := f.addMember(teamID, member, "member", 1, 5)

	keyValue := fmt.Sprintf("sk-b3red-%d", time.Now().UnixNano())
	f.insertKey(member, &teamID, keyValue)

	k1, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(f.elig(k1)))
	time.Sleep(60 * time.Millisecond)
	kHit, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.True(t, kHit.TeamMember.IsQuotaExhausted(), "CACHE_HIT_PROOF: 快照必须命中打满态")

	_, err = f.teamSvc.ResetMemberQuota(ctx, teamID, owner, member)
	require.NoError(t, err)
	require.InDelta(t, 0.0, f.memberQuotaUsed(memberRow), 1e-9, "DB quota_used 必须归零")

	// 红：DB 已归零，但未注入失效器 → 快照仍是旧值 → 下一笔仍被拒。
	k2, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	code := gc320ErrCode(f.elig(k2))
	t.Logf("RED_CONTROL after reset: code=%q quota_used=%.4f db_quota_used=0",
		code, k2.TeamMember.QuotaUsed)
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", code,
		"RED_CONTROL: 不注入失效器时必须复现 B3 阻断（DB 已复位但快照仍拒）")
}

// TestGC320B3ResetMemberQuotaRestoresNextRequest 是 B3 的红→绿主用例：
// 配额打满 → 下一笔被拒（无人工清缓存）→ 业务 ResetMemberQuota → **下一笔即恢复**。
func TestGC320B3ResetMemberQuotaRestoresNextRequest(t *testing.T) {
	db := newGC320TeamFixture(t).db
	// L1=120s、L2 关闭：证明恢复不是靠 TTL 过期，而是靠业务写路径同步驱逐。
	f := newGC320B3Fixture(t, db, 120, 0, nil)
	ctx := context.Background()

	owner, _ := f.team.createUser("b3_reset_owner")
	member, _ := f.team.createUser("b3_reset_member")
	teamID := f.createTeamDirect(owner, "B3 RESET")
	_, err := f.db.Exec(`UPDATE teams SET balance = 100 WHERE id = $1`, teamID)
	require.NoError(t, err)
	// 单变量：成员配额 limit=1、used=5（已打满），团队余额 100、无团队预算。
	memberRow := f.addMember(teamID, member, "member", 1, 5)

	keyValue := fmt.Sprintf("sk-b3-reset-%d", time.Now().UnixNano())
	f.insertKey(member, &teamID, keyValue)

	// 预热并证明命中。
	k1, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.NotNil(t, k1.TeamMember)
	require.True(t, k1.TeamMember.IsQuotaExhausted(), "precondition: quota already exhausted")
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(f.elig(k1)))
	time.Sleep(60 * time.Millisecond) // ristretto 入队是异步缓冲

	// 命中证明：把 DB 的 quota_used 改成 9（quota_used 不在 938 触发器列里 → 不入 outbox），
	// 第二次认证必须仍读到旧快照 5，而不是 9。
	_, err = f.db.Exec(`UPDATE team_members SET quota_used = 9 WHERE id = $1`, memberRow)
	require.NoError(t, err)
	kHit, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.InDelta(t, 5.0, kHit.TeamMember.QuotaUsed, 1e-9,
		"CACHE_HIT_PROOF: 快照必须命中，读到旧 quota_used=5 而不是 DB 的 9")
	// 拒绝时零新增：钱包/配额/账本/用量行全部不动。
	beforeDeny := f.wallet(teamID, memberRow, member)
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(f.elig(kHit)))
	afterDeny := f.wallet(teamID, memberRow, member)
	require.Equal(t, beforeDeny, afterDeny,
		"B3: 被拒时不得新增扣款/账本/用量行（before=%+v after=%+v）", beforeDeny, afterDeny)

	// 回到打满态并走真实业务 reset-quota。
	_, err = f.db.Exec(`UPDATE team_members SET quota_used = 5 WHERE id = $1`, memberRow)
	require.NoError(t, err)
	updated, err := f.teamSvc.ResetMemberQuota(ctx, teamID, owner, member)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.InDelta(t, 0.0, f.memberQuotaUsed(memberRow), 1e-9, "DB quota_used 必须归零")

	// 关键断言：**下一笔**请求即恢复，不等 TTL（L1=120s）、不人工清缓存。
	k3, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.InDelta(t, 0.0, k3.TeamMember.QuotaUsed, 1e-9,
		"B3: reset-quota 后快照必须同步驱逐，读到 quota_used=0")
	require.False(t, k3.TeamMember.IsQuotaExhausted())
	require.NoError(t, f.elig(k3), "B3: reset-quota 后同一 Key 的下一笔必须恢复放行")
}

// TestGC320B3ResetMemberQuotaRestoresAcrossL1Expiry 是明镜 round2 的阻断场景：
// L1=1s、L2=300s（生产默认），reset-quota 后 L1 过期也必须恢复——原先由 L2 旧快照继续拒绝。
func TestGC320B3ResetMemberQuotaRestoresAcrossL1Expiry(t *testing.T) {
	db := newGC320TeamFixture(t).db
	l2 := newGC320B3L2Cache()
	f := newGC320B3Fixture(t, db, 1, 300, l2)
	ctx := context.Background()

	owner, _ := f.team.createUser("b3_l2_owner")
	member, _ := f.team.createUser("b3_l2_member")
	teamID := f.createTeamDirect(owner, "B3 L2 RESET")
	_, err := f.db.Exec(`UPDATE teams SET balance = 100 WHERE id = $1`, teamID)
	require.NoError(t, err)
	memberRow := f.addMember(teamID, member, "member", 1, 5) // 直接以打满状态起步

	keyValue := fmt.Sprintf("sk-b3-l2-%d", time.Now().UnixNano())
	f.insertKey(member, &teamID, keyValue)
	cacheKey := gc320B3CacheKey(keyValue)

	k1, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.True(t, k1.TeamMember.IsQuotaExhausted())
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(f.elig(k1)))
	time.Sleep(60 * time.Millisecond)

	// 证明 L2 已写入旧快照（打满态）：直接读 L2 必须命中。
	l2Entry, err := l2.GetAuthCache(ctx, cacheKey)
	require.NoError(t, err)
	require.NotNil(t, l2Entry, "L2 必须已写入认证快照（生产 Redis 形态）")
	require.InDelta(t, 5.0, l2Entry.Snapshot.TeamMember.QuotaUsed, 1e-9)

	// 业务 reset-quota。
	_, err = f.teamSvc.ResetMemberQuota(ctx, teamID, owner, member)
	require.NoError(t, err)
	require.InDelta(t, 0.0, f.memberQuotaUsed(memberRow), 1e-9)

	// 同步驱逐必须连 L2 一起删掉（否则 L1 过期后旧快照接管）。
	l2After, err := l2.GetAuthCache(ctx, cacheKey)
	require.NoError(t, err)
	require.Nil(t, l2After, "B3: reset-quota 必须同步删除 L2 旧快照，否则 L1 过期后继续拒绝")

	// 等 L1（1s）过期，再认证：必须由 DB 回源得到已复位状态。
	time.Sleep(1500 * time.Millisecond)
	k2, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.InDelta(t, 0.0, k2.TeamMember.QuotaUsed, 1e-9,
		"B3: L1 过期后不得由 L2 旧快照继续拒绝")
	require.NoError(t, f.elig(k2), "B3: 生产形态（L1 短 + L2 长）下 reset-quota 后必须恢复")
}

// TestGC320B3MemberSuspendAndLeaveEvictSync 覆盖同根写路径：暂停 / 移除 / 退出。
//
// 这三条写路径在事务内会把该成员的团队 Key 置为 inactive（disableTeamKeysForMemberTx），
// 因此同一把 Key 的下一笔认证直接 401 API_KEY_INACTIVE —— 比 TEAM_NOT_MEMBER 更前置。
// 这里要证明的是：这个更强结论**在写返回时立刻可见**，不能等 938 触发器的 outbox 窗口；
// 同时把「不注入失效器」的红对照跑在同一场景上。
func TestGC320B3MemberSuspendAndLeaveEvictSync(t *testing.T) {
	db := newGC320TeamFixture(t).db
	ctx := context.Background()

	type wcase struct {
		name  string
		write func(f *gc320B3Fixture, teamID, ownerID, memberID int64) error
	}
	suspend := "suspended"
	cases := []wcase{
		{
			name: "suspend_member",
			write: func(f *gc320B3Fixture, teamID, ownerID, memberID int64) error {
				_, err := f.teamSvc.UpdateMember(ctx, teamID, ownerID, memberID,
					service.UpdateTeamMemberRequest{Status: &suspend})
				return err
			},
		},
		{
			name: "remove_member",
			write: func(f *gc320B3Fixture, teamID, ownerID, memberID int64) error {
				return f.teamSvc.RemoveMember(ctx, teamID, ownerID, memberID)
			},
		},
		{
			name: "leave_team",
			write: func(f *gc320B3Fixture, teamID, ownerID, memberID int64) error {
				return f.teamSvc.LeaveTeam(ctx, teamID, memberID)
			},
		},
	}

	// run 在同一场景上分别跑「已绑定（绿）」与「未绑定（红）」，输出可对照的证据。
	run := func(t *testing.T, bindInvalidator bool, tc wcase) (errCode string, teamID int64) {
		f := newGC320B3FixtureOpts(t, db, 120, 0, nil, bindInvalidator)

		owner, _ := f.team.createUser("b3w_" + tc.name + "_owner")
		member, _ := f.team.createUser("b3w_" + tc.name + "_member")
		teamID = f.createTeamDirect(owner, "B3W "+tc.name)
		_, err := f.db.Exec(`UPDATE teams SET balance = 100 WHERE id = $1`, teamID)
		require.NoError(t, err)
		f.addMember(teamID, member, "member", 0, 0)

		keyValue := fmt.Sprintf("sk-b3w-%s-%d-%v", tc.name, time.Now().UnixNano(), bindInvalidator)
		f.insertKey(member, &teamID, keyValue)

		// 预热并证明命中。
		k1, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
		require.NoError(t, err)
		require.NoError(t, f.elig(k1), "precondition: admitted before write")
		time.Sleep(60 * time.Millisecond)
		kHit, _, err := f.apiKeys.ValidateKey(ctx, keyValue)
		require.NoError(t, err)
		require.Equal(t, service.TeamMemberStatusActive, kHit.TeamMember.Status,
			"CACHE_HIT_PROOF: 快照必须命中")

		// 业务写路径的 targetUserID 是 users.id，不是 team_members.id。
		require.NoError(t, tc.write(f, teamID, owner, member), "business write path must succeed")

		// 写返回后**立即**认证：不得等到 outbox worker（500ms 轮询）。
		_, _, err = f.apiKeys.ValidateKey(ctx, keyValue)
		return gc320ErrCode(err), teamID
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// 绿：注入失效器后，写返回即 401 API_KEY_INACTIVE。
			greenCode, _ := run(t, true, tc)
			t.Logf("GREEN %s code=%q", tc.name, greenCode)
			require.Equal(t, "API_KEY_INACTIVE", greenCode,
				"B3: 写路径必须在返回前同步驱逐，不能等 938 触发器的异步窗口")

			// 红对照：不注入失效器时同一场景仍读到旧快照（放行），证明绿不是环境自带。
			redCode, _ := run(t, false, tc)
			t.Logf("RED %s code=%q", tc.name, redCode)
			require.Equal(t, "", redCode,
				"RED_CONTROL: 未注入失效器时必须仍按旧快照放行（否则本用例无法证明修复生效）")
		})
	}
}
