//go:build integration

package handler_test

// 明镜第二轮复审（t_ae3a9887，针对 #2288 B1/B2 与本轮 #2290 断言缺口）的独立探针。
// 只落在明镜自建副本 candtree 中，不改交付树。
//
// 目标：把交付方测试里被关掉的缓存与"手工 Invalidate/直写复位"换掉：
//   - APIKeyAuth 缓存真实启用（L1Size>0, L1TTLSeconds>0），并先用「改库不回源」证明命中；
//   - 结算走真实 GatewayService.RecordUsage，不经手工驱逐缓存；
//   - 暂停/退出/移除/管理员停用走 TeamService 业务写路径，配真实 938 触发器 + outbox worker；
//   - 业务 reset-quota 后观察同一 Key（无人工清缓存）能否恢复。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sync"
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

type mjR2FakeCache struct {
	service.APIKeyCache
	mu      sync.Mutex
	deleted []string
}

func (c *mjR2FakeCache) DeleteAuthCache(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleted = append(c.deleted, key)
	return nil
}

func (c *mjR2FakeCache) PublishAuthCacheInvalidation(_ context.Context, _ string) error { return nil }

func (c *mjR2FakeCache) deletedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.deleted)
}

type mjR2Env struct {
	t       *testing.T
	db      *sql.DB
	apiKeys *service.APIKeyService
	billing *service.BillingCacheService
	teamSvc *service.TeamService
	base    *gc320TeamFixture
	app     *gc320AppFixture
	worker  *service.AuthCacheInvalidationWorker
	fake    *mjR2FakeCache
}

func newMjR2Env(t *testing.T, base *gc320TeamFixture, app *gc320AppFixture, startWorker bool) *mjR2Env {
	t.Helper()
	return newMjR2EnvOpts(t, base, app, startWorker, 120, 0, nil)
}

func newMjR2EnvOpts(t *testing.T, base *gc320TeamFixture, app *gc320AppFixture, startWorker bool, l1TTLSeconds, l2TTLSeconds int, l2 service.APIKeyCache) *mjR2Env {
	t.Helper()
	db := base.db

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
	entClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = entClient.Close() })
	userRepo := repository.NewUserRepository(entClient, db)
	apiKeyRepo := repository.NewAPIKeyRepository(entClient, db)

	billing := service.NewBillingCacheService(nil, userRepo, nil, apiKeyRepo, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	billing.SetTeamRepository(teamRepo)

	apiKeys := service.NewAPIKeyService(apiKeyRepo, userRepo, nil, nil, nil, l2, cfg)
	// 唯一改动：按 xiao #1298 的要求改用与实际服务相同的绑定方式
	// （cmd/server/wire_gen.go:361 业务构造点），使失效作用于正在验同一 Key 的那份缓存。
	// 明镜原断言、初始数据、无人工清缓存口径全部保留。
	teamSvc := service.ProvideTeamService(teamRepo, nil, apiKeys)

	e := &mjR2Env{
		t: t, db: db, apiKeys: apiKeys, billing: billing, teamSvc: teamSvc,
		base: base, app: app,
	}
	if startWorker {
		fc := &mjR2FakeCache{}
		worker := service.NewAuthCacheInvalidationWorker(repository.NewAuthCacheInvalidationOutboxRepository(db), fc, apiKeys)
		worker.Start()
		t.Cleanup(worker.Stop)
		e.worker = worker
		e.fake = fc
	}
	return e
}

func mjR2CacheKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func (e *mjR2Env) createTeamDirect(ownerID int64, name string) int64 {
	e.t.Helper()
	var teamID int64
	require.NoError(e.t, e.db.QueryRow(
		`INSERT INTO teams (name, owner_user_id, status) VALUES ($1, $2, 'active') RETURNING id`,
		name, ownerID,
	).Scan(&teamID))
	_, err := e.db.Exec(
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used)
		 VALUES ($1, $2, 'owner', 'active', 0, 0)`, teamID, ownerID)
	require.NoError(e.t, err)
	e.t.Cleanup(func() { e.base.cleanupTeam(teamID) })
	return teamID
}

func (e *mjR2Env) addMember(teamID, userID int64, role string, quotaLimit, quotaUsed float64) int64 {
	e.t.Helper()
	var id int64
	require.NoError(e.t, e.db.QueryRow(
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used)
		 VALUES ($1, $2, $3, 'active', $4, $5) RETURNING id`,
		teamID, userID, role, quotaLimit, quotaUsed,
	).Scan(&id))
	return id
}

func (e *mjR2Env) insertKey(userID int64, teamID *int64, plain string) int64 {
	e.t.Helper()
	var id int64
	var err error
	if teamID != nil {
		err = e.db.QueryRow(
			`INSERT INTO api_keys (user_id, team_id, key, name, status, quota, quota_used)
			 VALUES ($1, $2, $3, 'mj-r2-key', 'active', 0, 0) RETURNING id`,
			userID, *teamID, plain,
		).Scan(&id)
	} else {
		err = e.db.QueryRow(
			`INSERT INTO api_keys (user_id, key, name, status, quota, quota_used)
			 VALUES ($1, $2, 'mj-r2-key', 'active', 0, 0) RETURNING id`,
			userID, plain,
		).Scan(&id)
	}
	require.NoError(e.t, err)
	return id
}

func (e *mjR2Env) setTeamBalance(teamID int64, v float64) {
	e.t.Helper()
	_, err := e.db.Exec(`UPDATE teams SET balance = $1 WHERE id = $2`, v, teamID)
	require.NoError(e.t, err)
}

func (e *mjR2Env) setUserBalance(userID int64, v float64) {
	e.t.Helper()
	_, err := e.db.Exec(`UPDATE users SET balance = $1 WHERE id = $2`, v, userID)
	require.NoError(e.t, err)
}

func (e *mjR2Env) elig(k *service.APIKey) error {
	return e.billing.CheckBillingEligibility(context.Background(), k.User, k, k.Group, nil, "")
}

func (e *mjR2Env) outboxRows(cacheKey string) int {
	e.t.Helper()
	var n int
	require.NoError(e.t, e.db.QueryRow(
		`SELECT count(*) FROM auth_cache_invalidation_outbox WHERE cache_key = $1`, cacheKey).Scan(&n))
	return n
}

type mjR2Wallet struct {
	TeamBalance   float64
	DailyUsage    float64
	MonthlyUsage  float64
	MemberQuota   float64
	UserBalance   float64
	DedupCount    int
	UsageLogCount int
	UsageLogCost  float64
	TeamDailyReq  int64
}

func (e *mjR2Env) wallet(teamID, memberRowID, userID int64, reqID string, keyID int64) mjR2Wallet {
	e.t.Helper()
	var w mjR2Wallet
	require.NoError(e.t, e.db.QueryRow(
		`SELECT balance::double precision, daily_usage_usd::double precision, monthly_usage_usd::double precision FROM teams WHERE id = $1`,
		teamID).Scan(&w.TeamBalance, &w.DailyUsage, &w.MonthlyUsage))
	require.NoError(e.t, e.db.QueryRow(
		`SELECT quota_used::double precision FROM team_members WHERE id = $1`, memberRowID).Scan(&w.MemberQuota))
	require.NoError(e.t, e.db.QueryRow(`SELECT balance::double precision FROM users WHERE id = $1`, userID).Scan(&w.UserBalance))
	if reqID != "" {
		require.NoError(e.t, e.db.QueryRow(
			`SELECT count(*) FROM usage_billing_dedup WHERE request_id = $1 AND api_key_id = $2`, reqID, keyID).Scan(&w.DedupCount))
		var minCost float64
		require.NoError(e.t, e.db.QueryRow(
			`SELECT count(*), COALESCE(MIN(actual_cost), -1)::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`,
			reqID, keyID).Scan(&w.UsageLogCount, &minCost))
		w.UsageLogCost = minCost
	}
	require.NoError(e.t, e.db.QueryRow(
		`SELECT COALESCE(SUM(requests), 0) FROM team_usage_daily WHERE team_id = $1`, teamID).Scan(&w.TeamDailyReq))
	return w
}

func (e *mjR2Env) recordUsageWithService(requestID string, k *service.APIKey, userID, accountID int64) error {
	payKey := *k
	payKey.Key = k.Key
	in := &service.RecordUsageInput{
		Result: &service.ForwardResult{
			RequestID: requestID,
			Usage:     service.ClaudeUsage{InputTokens: 100000, OutputTokens: 50000},
			Model:     "claude-3-5-sonnet",
			Duration:  time.Second,
		},
		User:    &service.User{ID: userID},
		Account: &service.Account{ID: accountID, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey},
	}
	in.APIKey = &payKey
	in.APIKeyService = e.apiKeys
	return e.app.gw.RecordUsage(context.Background(), in)
}

// TestMingjingR2B1CacheHitAndGates：缓存真实启用且已证明命中；单变量闸门逐个拒绝且不改钱包。
func TestMingjingR2B1CacheHitAndGates(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	e := newMjR2Env(t, base, nil, false)
	ctx := context.Background()

	owner, _ := base.createUser("mjr2_hit_owner")
	teamID := e.createTeamDirect(owner, "MJ R2 HIT")
	e.setTeamBalance(teamID, 100)
	keyValue := fmt.Sprintf("sk-mjr2-hit-%d", time.Now().UnixNano())
	keyID := e.insertKey(owner, &teamID, keyValue)
	ck := mjR2CacheKey(keyValue)

	k1, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.NotNil(t, k1.TeamID)
	require.NotNil(t, k1.Team)
	require.NotNil(t, k1.TeamMember)
	t.Logf("AUTH1 keyID=%d teamID=%d snapshot_balance=%.2f member_status=%s quota_limit=%v",
		keyID, *k1.TeamID, k1.Team.Balance, k1.TeamMember.Status, k1.TeamMember.QuotaLimit)
	time.Sleep(60 * time.Millisecond) // ristretto 入队是异步缓冲

	// 改余额（balance 不在 938 触发器列里，不入 outbox），第二次认证必须读到旧的快照余额 → 证明缓存命中
	_, err = db.Exec(`UPDATE teams SET balance = 42 WHERE id = $1`, teamID)
	require.NoError(t, err)
	require.Equal(t, 0, e.outboxRows(ck), "balance 更新不应入失效 outbox")
	k2, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.InDelta(t, 100.0, k2.Team.Balance, 1e-9, "缓存必须命中：读到的是旧快照 100 而不是 DB 42")
	t.Logf("CACHE_HIT_PROOF snapshot_balance=%.2f db_balance=42 outbox_rows=%d", k2.Team.Balance, e.outboxRows(ck))

	// 显式驱逐后回源
	e.apiKeys.InvalidateAuthCacheByTeamID(ctx, teamID)
	time.Sleep(30 * time.Millisecond)
	k3, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.InDelta(t, 42.0, k3.Team.Balance, 1e-9)
	t.Logf("AFTER_EVICT balance=%.2f", k3.Team.Balance)

	// ---- 单变量闸门表 ----
	type gateCase struct {
		name     string
		personal float64
		pre      func(teamID, memberID, ownerID int64)
		want     string
	}
	cases := []gateCase{
		{name: "allow_team_wallet_personal_zero", personal: 0, want: ""},
		{name: "team_balance_zero_member_rich", personal: 100, pre: func(teamID, _ int64, _ int64) {
			e.setTeamBalance(teamID, 0)
		}, want: "INSUFFICIENT_TEAM_BALANCE"},
		{name: "member_quota_exhausted", personal: 0, pre: func(_ int64, memberID int64, _ int64) {
			_, err := db.Exec(`UPDATE team_members SET quota_limit = 1, quota_used = 5 WHERE id = $1`, memberID)
			require.NoError(t, err)
		}, want: "TEAM_MEMBER_QUOTA_EXHAUSTED"},
		{name: "team_daily_budget_exhausted", personal: 0, pre: func(teamID int64, _ int64, _ int64) {
			_, err := db.Exec(`UPDATE teams SET daily_limit_usd = 1, daily_usage_usd = 10, daily_window_start = NOW() WHERE id = $1`, teamID)
			require.NoError(t, err)
		}, want: "TEAM_BUDGET_EXHAUSTED"},
		{name: "team_monthly_budget_exhausted", personal: 0, pre: func(teamID int64, _ int64, _ int64) {
			_, err := db.Exec(`UPDATE teams SET monthly_limit_usd = 1, monthly_usage_usd = 10, monthly_window_start = NOW() WHERE id = $1`, teamID)
			require.NoError(t, err)
		}, want: "TEAM_BUDGET_EXHAUSTED"},
		{name: "daily_window_expired_allows", personal: 0, pre: func(teamID int64, _ int64, _ int64) {
			_, err := db.Exec(`UPDATE teams SET daily_limit_usd = 1, daily_usage_usd = 10, daily_window_start = NOW() - interval '25 hours' WHERE id = $1`, teamID)
			require.NoError(t, err)
		}, want: ""},
		{name: "member_suspended", personal: 0, pre: func(_ int64, memberID int64, _ int64) {
			_, err := db.Exec(`UPDATE team_members SET status = 'suspended' WHERE id = $1`, memberID)
			require.NoError(t, err)
		}, want: "TEAM_NOT_MEMBER"},
		{name: "member_removed", personal: 0, pre: func(_ int64, memberID int64, _ int64) {
			_, err := db.Exec(`UPDATE team_members SET status = 'removed', deleted_at = NOW() WHERE id = $1`, memberID)
			require.NoError(t, err)
		}, want: "TEAM_NOT_MEMBER"},
		{name: "team_disabled", personal: 0, pre: func(teamID int64, _ int64, _ int64) {
			_, err := db.Exec(`UPDATE teams SET status = 'disabled' WHERE id = $1`, teamID)
			require.NoError(t, err)
		}, want: "TEAM_DISABLED"},
		{name: "team_dissolved", personal: 100, pre: func(teamID int64, _ int64, _ int64) {
			_, err := db.Exec(`UPDATE teams SET deleted_at = NOW() WHERE id = $1`, teamID)
			require.NoError(t, err)
		}, want: "TEAM_DISABLED"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			u, _ := base.createUser("mjr2_" + tc.name)
			tid := e.createTeamDirect(u, "MJ "+tc.name)
			e.setTeamBalance(tid, 100)
			e.setUserBalance(u, tc.personal)
			kv := fmt.Sprintf("sk-mjr2-%s-%d", tc.name, time.Now().UnixNano())
			kid := e.insertKey(u, &tid, kv)
			var mid int64
			require.NoError(t, db.QueryRow(`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2`, tid, u).Scan(&mid))
			var ql float64
			require.NoError(t, db.QueryRow(`SELECT quota_limit::double precision FROM team_members WHERE id = $1`, mid).Scan(&ql))
			if tc.pre != nil {
				tc.pre(tid, mid, u)
			}
			before := e.wallet(tid, mid, u, "", kid)
			k, _, err := e.apiKeys.ValidateKey(ctx, kv)
			require.NoError(t, err)
			errcode := gc320ErrCode(e.elig(k))
			teamBal, daily, monthly, mquota := -1.0, -1.0, -1.0, -1.0
			if k.Team != nil {
				teamBal, daily, monthly = k.Team.Balance, k.Team.DailyUsageUSD, k.Team.MonthlyUsageUSD
			}
			if k.TeamMember != nil {
				mquota = k.TeamMember.QuotaUsed
			}
			pers := -1.0
			if k.User != nil {
				pers = k.User.Balance
			}
			t.Logf("GATE %s code=%q teamBal=%.2f daily=%.2f monthly=%.2f memberQuotaUsed=%.2f personal=%.2f",
				tc.name, errcode, teamBal, daily, monthly, mquota, pers)
			require.Equal(t, tc.want, errcode)
			after := e.wallet(tid, mid, u, "", kid)
			require.Equal(t, before, after, "准入判定不得改钱包/配额")
			if tc.name == "team_balance_zero_member_rich" || tc.name == "team_dissolved" {
				require.InDelta(t, 100.0, after.UserBalance, 1e-9, "团队 Key 不得回落个人余额")
			}
		})
	}

	// 订阅组：团队 Key + 订阅组 → TEAM_SUBSCRIPTION_NOT_SUPPORTED（不过 DB，合成 Group 参数）
	t.Run("subscription_group_denied", func(t *testing.T) {
		u, _ := base.createUser("mjr2_sub")
		tid := e.createTeamDirect(u, "MJ SUB")
		e.setTeamBalance(tid, 100)
		kv := fmt.Sprintf("sk-mjr2-sub-%d", time.Now().UnixNano())
		e.insertKey(u, &tid, kv)
		k, _, err := e.apiKeys.ValidateKey(ctx, kv)
		require.NoError(t, err)
		grp := &service.Group{ID: 999001, SubscriptionType: service.SubscriptionTypeSubscription}
		err = e.billing.CheckBillingEligibility(ctx, k.User, k, grp, nil, "")
		t.Logf("GATE subscription_group code=%q", gc320ErrCode(err))
		require.Equal(t, "TEAM_SUBSCRIPTION_NOT_SUPPORTED", gc320ErrCode(err))
	})

	// 个人 Key 对照：余额 0 拒、余额 50 放行，且无团队上下文
	t.Run("personal_key_control", func(t *testing.T) {
		u, _ := base.createUser("mjr2_personal")
		e.setUserBalance(u, 0)
		kv := fmt.Sprintf("sk-mjr2-personal-%d", time.Now().UnixNano())
		e.insertKey(u, nil, kv)
		k, _, err := e.apiKeys.ValidateKey(ctx, kv)
		require.NoError(t, err)
		require.Nil(t, k.TeamID)
		require.Equal(t, "INSUFFICIENT_BALANCE", gc320ErrCode(e.elig(k)))
		e.setUserBalance(u, 50)
		e.apiKeys.InvalidateAuthCacheByKey(ctx, kv)
		time.Sleep(30 * time.Millisecond)
		k2, _, err := e.apiKeys.ValidateKey(ctx, kv)
		require.NoError(t, err)
		require.Nil(t, k2.TeamID)
		require.NoError(t, e.elig(k2))
		t.Logf("PERSONAL_CONTROL teamID=nil balance0=INSUFFICIENT_BALANCE balance50=ok")
	})
}

// TestMingjingR2B2DailyBudgetWarmCacheSettle：预热缓存 + 真实 RecordUsage 打满日预算 →
// 不动缓存，下一笔准入必须被拒（TEAM_BUDGET_EXHAUSTED），钱包/配额/账本零新增，重放不二次扣。
func TestMingjingR2B2DailyBudgetWarmCacheSettle(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	app := newGC320GatewayApp(t, db)
	e := newMjR2Env(t, base, app, true)
	ctx := context.Background()

	owner, _ := base.createUser("mjr2_b2d_owner")
	teamID := e.createTeamDirect(owner, "MJ R2 B2 DAILY")
	_, err := db.Exec(`UPDATE teams SET balance = 100, daily_limit_usd = 1, daily_usage_usd = 0, daily_window_start = NOW(),
		monthly_limit_usd = 0, monthly_usage_usd = 0, monthly_window_start = NULL WHERE id = $1`, teamID)
	require.NoError(t, err)
	e.setUserBalance(owner, 0)
	keyValue := fmt.Sprintf("sk-mjr2-b2d-%d", time.Now().UnixNano())
	keyID := e.insertKey(owner, &teamID, keyValue)
	ck := mjR2CacheKey(keyValue)
	var memberID int64
	require.NoError(t, db.QueryRow(`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2`, teamID, owner).Scan(&memberID))

	// 预热：准入通过
	k1, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.False(t, k1.Team.IsBudgetExhausted(), "precondition: 结算前预算未打满")
	require.NoError(t, e.elig(k1))
	time.Sleep(60 * time.Millisecond)

	// 证明快照命中（daily_usage_usd 不在 938 触发器列 → 不入 outbox）
	_, err = db.Exec(`UPDATE teams SET daily_usage_usd = 0.5 WHERE id = $1`, teamID)
	require.NoError(t, err)
	kHit, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	t.Logf("WARM_PROOF snapshot_daily=%.4f db_daily=0.5 outbox=%d", kHit.Team.DailyUsageUSD, e.outboxRows(ck))
	require.InDelta(t, 0.0, kHit.Team.DailyUsageUSD, 1e-9, "认证快照必须命中（旧日用量 0）")
	_, err = db.Exec(`UPDATE teams SET daily_usage_usd = 0 WHERE id = $1`, teamID)
	require.NoError(t, err)

	acc := app.createAccount()
	reqID := fmt.Sprintf("mjr2-b2d-%d", time.Now().UnixNano())
	pre := e.wallet(teamID, memberID, owner, "", keyID)
	t.Logf("PRE_SETTLE %+v", pre)

	err = e.recordUsageWithService(reqID, kHit, owner, acc)
	require.NoError(t, err)

	post := e.wallet(teamID, memberID, owner, reqID, keyID)
	t.Logf("POST_SETTLE %+v", post)
	require.Equal(t, 1, post.DedupCount, "一次结算只允许一条 dedup")
	require.Equal(t, 1, post.UsageLogCount, "一次结算只允许一条 usage_logs")
	require.InDelta(t, 1.05, post.UsageLogCost, 1e-6)
	require.InDelta(t, 98.95, post.TeamBalance, 1e-6, "团队钱包扣 1.05")
	require.InDelta(t, 1.05, post.DailyUsage, 1e-6, "日用量累计 1.05")
	require.InDelta(t, 1.05, post.MemberQuota, 1e-6, "成员 quota_used 累计 1.05")
	require.InDelta(t, 0.0, post.UserBalance, 1e-9, "团队 Key 不得扣个人钱包")
	require.Equal(t, int64(1), post.TeamDailyReq)

	// 不人工清缓存：结算自身必须已驱逐认证快照
	k2, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	t.Logf("POST_SETTLE_SNAPSHOT daily=%.4f exhausted=%v balance=%.4f fakeDeleted=%d",
		k2.Team.DailyUsageUSD, k2.Team.IsBudgetExhausted(), k2.Team.Balance, e.fake.deletedCount())
	require.InDelta(t, 1.05, k2.Team.DailyUsageUSD, 1e-6, "结算后认证快照必须被驱逐并回源到 1.05")
	require.True(t, k2.Team.IsBudgetExhausted(), "日预算 1.05 ≥ 1 必须打满")

	rej := e.elig(k2)
	t.Logf("POST_SETTLE_ELIG code=%q", gc320ErrCode(rej))
	require.Equal(t, "TEAM_BUDGET_EXHAUSTED", gc320ErrCode(rej))

	afterRej := e.wallet(teamID, memberID, owner, reqID, keyID)
	require.Equal(t, post, afterRej, "准入拒绝不得产生任何扣款/账行")

	// 同 request 重放：不二次扣团队钱包、不多出分录
	require.NoError(t, e.recordUsageWithService(reqID, k2, owner, acc))
	replay := e.wallet(teamID, memberID, owner, reqID, keyID)
	t.Logf("REPLAY %+v", replay)
	require.InDelta(t, 98.95, replay.TeamBalance, 1e-6, "重放不得二次扣款")
	require.Equal(t, 1, replay.DedupCount)
	require.Equal(t, 1, replay.UsageLogCount)
	require.InDelta(t, 1.05, replay.MemberQuota, 1e-6)
	require.Equal(t, int64(1), replay.TeamDailyReq, "重放不得二次累加 team_usage_daily")

	// 新 request 仍被拒（且无扣款）
	reqID2 := reqID + "-next"
	k3, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.Equal(t, "TEAM_BUDGET_EXHAUSTED", gc320ErrCode(e.elig(k3)))
	_ = reqID2
}

// TestMingjingR2B2MemberQuotaResetRestore：成员配额打满 → 下一笔被拒（无人工清缓存）→
// 业务 reset-quota → 同 Key 应恢复放行。
func TestMingjingR2B2MemberQuotaResetRestore(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	app := newGC320GatewayApp(t, db)
	e := newMjR2Env(t, base, app, true)
	ctx := context.Background()

	owner, _ := base.createUser("mjr2_b2q_owner")
	member, _ := base.createUser("mjr2_b2q_member")
	teamID := e.createTeamDirect(owner, "MJ R2 B2 QUOTA")
	e.setTeamBalance(teamID, 100)
	e.setUserBalance(member, 200)
	memberRow := e.addMember(teamID, member, "member", 1, 0)

	keyValue := fmt.Sprintf("sk-mjr2-b2q-%d", time.Now().UnixNano())
	keyID := e.insertKey(member, &teamID, keyValue)
	ck := mjR2CacheKey(keyValue)

	k1, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	require.NotNil(t, k1.TeamMember)
	require.False(t, k1.TeamMember.IsQuotaExhausted())
	require.NoError(t, e.elig(k1))
	time.Sleep(60 * time.Millisecond)

	acc := app.createAccount()
	reqID := fmt.Sprintf("mjr2-b2q-%d", time.Now().UnixNano())
	require.NoError(t, e.recordUsageWithService(reqID, k1, member, acc))
	post := e.wallet(teamID, memberRow, member, reqID, keyID)
	t.Logf("POST_SETTLE %+v", post)
	require.Equal(t, 1, post.DedupCount)
	require.InDelta(t, 98.95, post.TeamBalance, 1e-6)
	require.InDelta(t, 1.05, post.MemberQuota, 1e-6)
	require.InDelta(t, 200.0, post.UserBalance, 1e-9)

	// 不人工清缓存：成员配额打满 → 驱逐 → 下一笔拒绝
	k2, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	t.Logf("POST_SETTLE_SNAPSHOT quota_limit=%v quota_used=%.4f exhausted=%v fakeDeleted=%d",
		k2.TeamMember.QuotaLimit, k2.TeamMember.QuotaUsed, k2.TeamMember.IsQuotaExhausted(), e.fake.deletedCount())
	require.True(t, k2.TeamMember.IsQuotaExhausted(), "结算后快照必须回源到配额打满")
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(e.elig(k2)))
	require.Equal(t, post, e.wallet(teamID, memberRow, member, reqID, keyID), "拒绝不得改钱包/配额/账本")

	// 业务 reset-quota（TeamService.ResetMemberQuota，owner 操作）
	updated, err := e.teamSvc.ResetMemberQuota(ctx, teamID, owner, member)
	require.NoError(t, err)
	require.NotNil(t, updated)
	var dbQuota float64
	require.NoError(t, db.QueryRow(`SELECT quota_used::double precision FROM team_members WHERE id = $1`, memberRow).Scan(&dbQuota))
	t.Logf("AFTER_RESET db_quota_used=%.4f outbox_rows=%d fakeDeleted=%d", dbQuota, e.outboxRows(ck), e.fake.deletedCount())
	require.InDelta(t, 0.0, dbQuota, 1e-9)

	// 给 outbox worker（500ms 轮询）足够时间处理可能的失效事件
	time.Sleep(1500 * time.Millisecond)
	k3, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
	require.NoError(t, err)
	restored := gc320ErrCode(e.elig(k3))
	t.Logf("AFTER_RESET_SNAPSHOT quota_used=%.4f exhausted=%v elig=%q outbox_rows=%d fakeDeleted=%d",
		k3.TeamMember.QuotaUsed, k3.TeamMember.IsQuotaExhausted(), restored, e.outboxRows(ck), e.fake.deletedCount())

	// 等待 L1 TTL 过期（本探针 L1TTL=120s 太长；改看快照是否因业务复位被驱逐）
	require.Equal(t, "", restored, "reset-quota 后同 Key 必须恢复放行（无人工清缓存）")
}

// TestMingjingR2B1WritePathWarmCache：预热缓存后走真实业务写路径（暂停/移除/退出/管理员停用团队），
// 触发器+outbox worker 必须让同一 Key 在有限时间内被拒，且钱包不变。
func TestMingjingR2B1WritePathWarmCache(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	app := newGC320GatewayApp(t, db)
	e := newMjR2Env(t, base, app, true)
	ctx := context.Background()

	type wcase struct {
		name  string
		write func(teamID, ownerID, memberID int64) error
		check func(teamID, memberID int64) string
	}
	strPtr := func(s string) *string { return &s }
	cases := []wcase{
		{
			name: "suspend_member",
			write: func(teamID, ownerID, memberID int64) error {
				_, err := e.teamSvc.UpdateMember(ctx, teamID, ownerID, memberID, service.UpdateTeamMemberRequest{Status: strPtr("suspended")})
				return err
			},
			check: func(teamID, memberID int64) string {
				var st string
				var del sql.NullTime
				_ = db.QueryRow(`SELECT status, deleted_at FROM team_members WHERE id = $1`, memberID).Scan(&st, &del)
				return fmt.Sprintf("member.status=%s deleted=%v", st, del.Valid)
			},
		},
		{
			name: "remove_member",
			write: func(teamID, ownerID, memberID int64) error {
				return e.teamSvc.RemoveMember(ctx, teamID, ownerID, memberID)
			},
			check: func(teamID, memberID int64) string {
				var st string
				var del sql.NullTime
				_ = db.QueryRow(`SELECT status, deleted_at FROM team_members WHERE id = $1`, memberID).Scan(&st, &del)
				return fmt.Sprintf("member.status=%s deleted=%v", st, del.Valid)
			},
		},
		{
			name: "leave_team",
			write: func(teamID, ownerID, memberID int64) error {
				return e.teamSvc.LeaveTeam(ctx, teamID, memberID)
			},
			check: func(teamID, memberID int64) string {
				var st string
				var del sql.NullTime
				_ = db.QueryRow(`SELECT status, deleted_at FROM team_members WHERE id = $1`, memberID).Scan(&st, &del)
				return fmt.Sprintf("member.status=%s deleted=%v", st, del.Valid)
			},
		},
		{
			name: "admin_disable_team",
			write: func(teamID, ownerID, memberID int64) error {
				_, err := e.teamSvc.AdminSetTeamStatus(ctx, teamID, service.TeamStatusDisabled)
				return err
			},
			check: func(teamID, memberID int64) string {
				var st string
				_ = db.QueryRow(`SELECT status FROM teams WHERE id = $1`, teamID).Scan(&st)
				return fmt.Sprintf("team.status=%s", st)
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			owner, _ := base.createUser("mjr2_wp_" + tc.name + "_owner")
			member, _ := base.createUser("mjr2_wp_" + tc.name + "_member")
			teamID := e.createTeamDirect(owner, "MJ WP "+tc.name)
			e.setTeamBalance(teamID, 100)
			memberRow := e.addMember(teamID, member, "member", 0, 0)
			keyValue := fmt.Sprintf("sk-mjr2-wp-%s-%d", tc.name, time.Now().UnixNano())
			keyID := e.insertKey(member, &teamID, keyValue)
			ck := mjR2CacheKey(keyValue)

			k1, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
			require.NoError(t, err)
			require.NoError(t, e.elig(k1), "precondition: 写前放行")
			time.Sleep(60 * time.Millisecond)
			// 证明预热命中（改余额不回源）
			_, _ = db.Exec(`UPDATE teams SET balance = 88 WHERE id = $1`, teamID)
			kProbe, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
			require.NoError(t, err)
			require.InDelta(t, 100.0, kProbe.Team.Balance, 1e-9, "写前必须命中缓存")
			_, _ = db.Exec(`UPDATE teams SET balance = 100 WHERE id = $1`, teamID)

			before := e.wallet(teamID, memberRow, member, "", keyID)
			start := time.Now()
			require.NoError(t, tc.write(teamID, owner, memberIDOf(member)))
			writeMS := time.Since(start).Milliseconds()

			state := tc.check(teamID, memberRow)
			var keyStatus string
			_ = db.QueryRow(`SELECT status FROM api_keys WHERE id = $1`, keyID).Scan(&keyStatus)
			t.Logf("%s write_ms=%d %s api_key.status=%s outbox_rows=%d", tc.name, writeMS, state, keyStatus, e.outboxRows(ck))

			// 立刻探测（未等 worker）：记录是否仍有窗口
			var immediate string
			if kk, _, err := e.apiKeys.ValidateKey(ctx, keyValue); err != nil {
				immediate = "auth_err:" + gc320ErrCode(err)
			} else if e2 := e.elig(kk); e2 != nil {
				immediate = "elig:" + gc320ErrCode(e2)
			} else {
				immediate = "ADMITTED(stale snapshot)"
			}
			t.Logf("%s immediate_probe=%s", tc.name, immediate)

			// 轮询至 3s，等触发器 + outbox worker 驱逐
			deadline := time.Now().Add(3 * time.Second)
			var final string
			deniedAt := int64(-1)
			for {
				kk, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
				if err != nil {
					final = "auth_err:" + gc320ErrCode(err)
					deniedAt = time.Since(start).Milliseconds()
					break
				}
				if e2 := e.elig(kk); e2 != nil {
					final = "elig:" + gc320ErrCode(e2)
					deniedAt = time.Since(start).Milliseconds()
					break
				}
				if time.Now().After(deadline) {
					final = "STILL_ADMITTED_AFTER_3S"
					break
				}
				time.Sleep(150 * time.Millisecond)
			}
			t.Logf("%s after_worker final=%s denied_after_ms=%d fakeDeleted=%d", tc.name, final, deniedAt, e.fake.deletedCount())
			require.NotContains(t, final, "STILL_ADMITTED", "业务写路径后 3s 内同一 Key 必须被拒")
			require.Equal(t, before, e.wallet(teamID, memberRow, member, "", keyID), "写路径不得动钱包")
		})
	}
}

// memberIDOf 占位：WritePath 用例里 memberID 传用户 ID，而 check/wallet 用 member 行 ID；
// 为了不混淆，write 侧直接用 userID。
func memberIDOf(userID int64) int64 { return userID }

// TestMingjingR2B1DepositWarmCache：团队余额为 0 被拒后，owner 走业务充值入金 → 同一 Key 应恢复放行。
func TestMingjingR2B1DepositWarmCache(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	e := newMjR2Env(t, base, nil, true)
	ctx := context.Background()

	owner, _ := base.createUser("mjr2_dep_owner")
	teamID := e.createTeamDirect(owner, "MJ R2 DEPOSIT")
	e.setTeamBalance(teamID, 0)
	e.setUserBalance(owner, 100)
	kv := fmt.Sprintf("sk-mjr2-dep-%d", time.Now().UnixNano())
	e.insertKey(owner, &teamID, kv)
	ck := mjR2CacheKey(kv)

	k1, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	require.InDelta(t, 0.0, k1.Team.Balance, 1e-9)
	require.Equal(t, "INSUFFICIENT_TEAM_BALANCE", gc320ErrCode(e.elig(k1)))
	time.Sleep(60 * time.Millisecond)

	_, err = e.teamSvc.DepositToTeam(ctx, teamID, owner, service.TeamDepositRequest{
		Amount: 50, RefID: fmt.Sprintf("mjr2-dep-%d", time.Now().UnixNano()),
	})
	require.NoError(t, err)
	var dbBal float64
	require.NoError(t, db.QueryRow(`SELECT balance::double precision FROM teams WHERE id = $1`, teamID).Scan(&dbBal))
	t.Logf("AFTER_DEPOSIT db_team_balance=%.4f outbox_rows=%d", dbBal, e.outboxRows(ck))
	require.InDelta(t, 50.0, dbBal, 1e-6)

	time.Sleep(1500 * time.Millisecond) // 给 outbox worker（500ms 轮询）处理机会
	k2, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	afterDep := gc320ErrCode(e.elig(k2))
	t.Logf("AFTER_DEPOSIT_SNAPSHOT balance=%.4f elig=%q outbox_rows=%d fakeDeleted=%d",
		k2.Team.Balance, afterDep, e.outboxRows(ck), e.fake.deletedCount())

	// 对照：人工驱逐后确实放行
	e.apiKeys.InvalidateAuthCacheByTeamID(ctx, teamID)
	time.Sleep(30 * time.Millisecond)
	k3, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	t.Logf("AFTER_MANUAL_EVICT balance=%.4f elig=%q", k3.Team.Balance, gc320ErrCode(e.elig(k3)))
	require.Equal(t, "", gc320ErrCode(e.elig(k3)))

	require.Equal(t, "", afterDep, "充值后同一 Key 必须恢复放行（不得停在 INSUFFICIENT_TEAM_BALANCE）")
}

// mjR2L2Cache 模拟生产 Redis（L2）：只实现认证快照四个方法，TTL 语义与 redis 实现一致。
type mjR2L2Cache struct {
	service.APIKeyCache
	mu   sync.Mutex
	data map[string]mjR2L2Entry
}

type mjR2L2Entry struct {
	entry   *service.APIKeyAuthCacheEntry
	expires time.Time
}

func newMjR2L2Cache() *mjR2L2Cache {
	return &mjR2L2Cache{data: map[string]mjR2L2Entry{}}
}

func (c *mjR2L2Cache) GetAuthCache(_ context.Context, key string) (*service.APIKeyAuthCacheEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.data[key]
	if !ok || time.Now().After(e.expires) {
		return nil, nil
	}
	return e.entry, nil
}

func (c *mjR2L2Cache) SetAuthCache(_ context.Context, key string, entry *service.APIKeyAuthCacheEntry, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = mjR2L2Entry{entry: entry, expires: time.Now().Add(ttl)}
	return nil
}

func (c *mjR2L2Cache) DeleteAuthCache(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, key)
	return nil
}

func (c *mjR2L2Cache) PublishAuthCacheInvalidation(_ context.Context, _ string) error { return nil }

// TestMingjingR2B2QuotaResetStaleAcrossL1Expiry：生产形态（L1 短 TTL + L2 长 TTL）下，
// 业务 reset-quota 未失效缓存 → L1 过期后仍由 L2 旧快照继续拒绝，直到 L2 TTL（默认 300s）。
func TestMingjingR2B2QuotaResetStaleAcrossL1Expiry(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	app := newGC320GatewayApp(t, db)
	l2 := newMjR2L2Cache()
	e := newMjR2EnvOpts(t, base, app, true, 1, 300, l2) // L1=1s（生产 15s），L2=300s（生产同值）
	ctx := context.Background()

	owner, _ := base.createUser("mjr2_l2_owner")
	member, _ := base.createUser("mjr2_l2_member")
	teamID := e.createTeamDirect(owner, "MJ R2 L2 QUOTA")
	e.setTeamBalance(teamID, 100)
	memberRow := e.addMember(teamID, member, "member", 1, 0)
	kv := fmt.Sprintf("sk-mjr2-l2-%d", time.Now().UnixNano())
	keyID := e.insertKey(member, &teamID, kv)
	ck := mjR2CacheKey(kv)

	k1, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	require.NoError(t, e.elig(k1))
	time.Sleep(60 * time.Millisecond)

	acc := app.createAccount()
	reqID := fmt.Sprintf("mjr2-l2-%d", time.Now().UnixNano())
	require.NoError(t, e.recordUsageWithService(reqID, k1, member, acc))

	post := e.wallet(teamID, memberRow, member, reqID, keyID)
	require.InDelta(t, 1.05, post.MemberQuota, 1e-6)

	// 结算后下一次认证回源（L1+L2 写入打满状态），再被拒
	k2, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	require.True(t, k2.TeamMember.IsQuotaExhausted())
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(e.elig(k2)))
	time.Sleep(60 * time.Millisecond)

	// 业务 reset-quota
	updated, err := e.teamSvc.ResetMemberQuota(ctx, teamID, owner, member)
	require.NoError(t, err)
	require.NotNil(t, updated)
	var dbQuota float64
	require.NoError(t, db.QueryRow(`SELECT quota_used::double precision FROM team_members WHERE id = $1`, memberRow).Scan(&dbQuota))
	require.InDelta(t, 0.0, dbQuota, 1e-9)
	t.Logf("RESET db_quota=%.4f outbox=%d", dbQuota, e.outboxRows(ck))

	// 等 L1（1s）过期后再认证：必须由 L2 旧快照接管（仍显示打满）
	time.Sleep(1500 * time.Millisecond)
	k3, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	code := gc320ErrCode(e.elig(k3))
	t.Logf("STALE_AFTER_L1_EXPIRY snapshot_quota_used=%.4f exhausted=%v elig=%q l2_deleted=%d",
		k3.TeamMember.QuotaUsed, k3.TeamMember.IsQuotaExhausted(), code, e.fake.deletedCount())
	require.Equal(t, "", code, "reset-quota 后 L1 过期仍不得由 L2 旧快照继续拒绝")
}

// TestMingjingR2B2QuotaResetRecoversAfterL2Expiry：把 L2 TTL 缩到 2s 证明陈旧窗口是 TTL 有界
// （生产默认 L2=300s），并非永久失效；用于给缺陷定性「卡多久」。
func TestMingjingR2B2QuotaResetRecoversAfterL2Expiry(t *testing.T) {
	base := newGC320TeamFixture(t)
	db := base.db
	app := newGC320GatewayApp(t, db)
	l2 := newMjR2L2Cache()
	e := newMjR2EnvOpts(t, base, app, false, 1, 2, l2)
	ctx := context.Background()

	owner, _ := base.createUser("mjr2_l2b_owner")
	member, _ := base.createUser("mjr2_l2b_member")
	teamID := e.createTeamDirect(owner, "MJ R2 L2B QUOTA")
	e.setTeamBalance(teamID, 100)
	memberRow := e.addMember(teamID, member, "member", 1, 0)
	kv := fmt.Sprintf("sk-mjr2-l2b-%d", time.Now().UnixNano())
	keyID := e.insertKey(member, &teamID, kv)

	k1, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	require.NoError(t, e.elig(k1))
	time.Sleep(60 * time.Millisecond)

	acc := app.createAccount()
	reqID := fmt.Sprintf("mjr2-l2b-%d", time.Now().UnixNano())
	require.NoError(t, e.recordUsageWithService(reqID, k1, member, acc))
	post := e.wallet(teamID, memberRow, member, reqID, keyID)
	require.InDelta(t, 1.05, post.MemberQuota, 1e-6)

	k2, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(e.elig(k2)))
	time.Sleep(60 * time.Millisecond)

	_, err = e.teamSvc.ResetMemberQuota(ctx, teamID, owner, member)
	require.NoError(t, err)

	// 1.5s 时（L1 已过期、L2 未过期）仍陈旧
	time.Sleep(1500 * time.Millisecond)
	kmid, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	t.Logf("AT_1.5S snapshot_quota=%.4f elig=%q", kmid.TeamMember.QuotaUsed, gc320ErrCode(e.elig(kmid)))
	// 3.5s 时（L2 也过期）回源恢复
	time.Sleep(2000 * time.Millisecond)
	kend, _, err := e.apiKeys.ValidateKey(ctx, kv)
	require.NoError(t, err)
	t.Logf("AT_3.5S snapshot_quota=%.4f elig=%q", kend.TeamMember.QuotaUsed, gc320ErrCode(e.elig(kend)))
	require.Equal(t, "", gc320ErrCode(e.elig(kend)))
}
