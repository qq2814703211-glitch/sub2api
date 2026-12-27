//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// GC320 团队计费应用路径验收（TC13–TC16 补验）。
//
// 原 gc320_team_billing_test.go 直接调用 UsageBillingRepository.Apply，只能证明仓储层局部行为；
// 本文件改走真实应用入口 GatewayService.RecordUsage（service/gateway_usage_billing.go:29978 →
// recordUsageCore → applyUsageBilling → UsageBillingRepository.Apply），在同一个隔离库上
// 读回个人余额、团队余额与真实分录（usage_logs / team_usage_daily / usage_billing_dedup）。

// gc320AppFixture 绑定真实数据库上的 GatewayService 应用路径夹具。
type gc320AppFixture struct {
	t       *testing.T
	db      *sql.DB
	team    *gc320TeamFixture
	gw      *service.GatewayService
	seq     int
	cfg     *config.Config
	billSvc *service.BillingService
}

// newGC320GatewayApp 用 28 参 NewGatewayService 装配真实应用服务：
// usageLogRepo / usageBillingRepo / userRepo 全部指向隔离库，BillingService 走回退定价
// （claude-3-5-sonnet = $3/$15 per MTok），BillingCacheService 为零值（不连 Redis）。
func newGC320GatewayApp(t *testing.T, db *sql.DB) *gc320AppFixture {
	t.Helper()
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1.0
	billingService := service.NewBillingService(cfg, nil)
	gw := service.NewGatewayService(
		nil, // accountRepo
		nil, // groupRepo
		repository.NewUsageLogRepository(nil, db),
		repository.NewUsageBillingRepository(nil, db),
		repository.NewUserRepository(nil, db),
		nil, // userSubRepo
		nil, // userGroupRateRepo
		nil, // cache
		cfg,
		nil, // schedulerSnapshot
		nil, // concurrencyService
		billingService,
		nil, // rateLimitService
		&service.BillingCacheService{},
		nil, // identityService
		nil, // httpUpstream
		&service.DeferredService{},
		nil, // claudeTokenProvider
		nil, // sessionLimitCache
		nil, // rpmCache
		nil, // digestStore
		nil, // settingService
		nil, // tlsFPProfileService
		nil, // channelService
		nil, // resolver
		nil, // compositeResolver
		nil, // balanceNotifyService
		nil, // userPlatformQuotaRepo
	)
	team := newGC320TeamFixtureForDB(t, db)
	return &gc320AppFixture{t: t, db: db, team: team, gw: gw, cfg: cfg, billSvc: billingService}
}

// createAccount 落一个真实上游账号行（usage_logs.account_id 有 FK 约束）。
func (f *gc320AppFixture) createAccount() int64 {
	f.t.Helper()
	var id int64
	require.NoError(f.t, f.db.QueryRow(
		`INSERT INTO accounts (name, platform, type, status) VALUES ($1, 'anthropic', 'api_key', 'active') RETURNING id`,
		fmt.Sprintf("gc320-app-acc-%d", time.Now().UnixNano()),
	).Scan(&id))
	return id
}

// createKey 建个人或团队 Key（teamID=nil 表示个人 Key）；group_id 留空。
func (f *gc320AppFixture) createKey(userID int64, teamID *int64) int64 {
	f.t.Helper()
	f.seq++
	key := fmt.Sprintf("gc320appkey%d-%d", time.Now().UnixNano(), f.seq)
	var id int64
	var err error
	if teamID != nil {
		err = f.db.QueryRow(
			`INSERT INTO api_keys (user_id, team_id, key, name, status) VALUES ($1, $2, $3, 'gc320-app-key', 'active') RETURNING id`,
			userID, *teamID, key,
		).Scan(&id)
	} else {
		err = f.db.QueryRow(
			`INSERT INTO api_keys (user_id, key, name, status) VALUES ($1, $2, 'gc320-app-key', 'active') RETURNING id`,
			userID, key,
		).Scan(&id)
	}
	require.NoError(f.t, err)
	return id
}

// recordUsage 通过真实 GatewayService.RecordUsage 记一笔 claude-3-5-sonnet 用量。
// 100k input + 50k output @ $3/$15 per MTok，倍率 1.0 → 期望成本 1.05。
func (f *gc320AppFixture) recordUsage(requestID string, keyID, userID, accountID int64) error {
	f.t.Helper()
	return f.gw.RecordUsage(context.Background(), &service.RecordUsageInput{
		Result: &service.ForwardResult{
			RequestID: requestID,
			Usage: service.ClaudeUsage{
				InputTokens:  100000,
				OutputTokens: 50000,
			},
			Model:    "claude-3-5-sonnet",
			Duration: time.Second,
		},
		APIKey: &service.APIKey{
			ID:     keyID,
			UserID: userID,
			Key:    fmt.Sprintf("key-%d", keyID),
		},
		User:    &service.User{ID: userID},
		Account: &service.Account{ID: accountID, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey},
	})
}

// 唯一口径对齐生产：usage_billing_dedup 与 usage_logs 均按 (request_id, api_key_id) 归属；
// 本文件每次运行都会新建 api_keys 行，所以读回必须带本次 api_key_id，否则会数到上一轮的同一 request_id。
const gc320AppExpectedCost = 1.05

// TestGC320TC13App GatewayService.RecordUsage 应用路径：团队 Key 只扣团队钱包并记团队用量，
// 个人 Key 只扣本人；同一 request_id 重放不重复扣、不产生第二条分录。
func TestGC320TC13App(t *testing.T) {
	f := newGC320GatewayApp(t, newGC320TeamDB(t))

	owner, _ := f.team.createUser("tc13app_owner")
	member, _ := f.team.createUser("tc13app_member")
	require.NoError(t, f.team.setBalance(owner, "200.00000000"))
	require.NoError(t, f.team.setBalance(member, "200.00000000"))

	teamID := gc320TeamID(t, f.team.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC13 App Team"}))
	defer f.team.cleanupTeam(teamID)
	dep := f.team.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 100, "ref_id": "tc13app-dep",
	})
	require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)
	f.team.joinTeam(t, teamID, owner, member)

	accountID := f.createAccount()
	teamKeyID := f.createKey(member, &teamID)
	personalKeyID := f.createKey(member, nil)

	teamBase := f.team.userBalanceFloat(teamID, "team")
	memberBase := f.team.userBalanceFloat(member)
	ownerBase := f.team.userBalanceFloat(owner)
	t.Logf("PRE team=%.4f member=%.4f owner=%.4f", teamBase, memberBase, ownerBase)

	teamReq := "tc13app-req-team-1"
	require.NoError(t, f.recordUsage(teamReq, teamKeyID, member, accountID))

	teamAfter := f.team.userBalanceFloat(teamID, "team")
	memberAfter := f.team.userBalanceFloat(member)
	ownerAfter := f.team.userBalanceFloat(owner)
	t.Logf("POST-TEAM team=%.4f member=%.4f owner=%.4f", teamAfter, memberAfter, ownerAfter)
	require.InDelta(t, teamBase-gc320AppExpectedCost, teamAfter, 1e-6, "团队 Key 必须扣团队钱包")
	require.InDelta(t, memberBase, memberAfter, 1e-6, "团队 Key 不得扣成员个人")
	require.InDelta(t, ownerBase, ownerAfter, 1e-6, "团队 Key 不得扣 owner 个人")

	// 真实分录 1：usage_logs 一条该 request_id，actual_cost = 1.05
	var actualCost float64
	var logCount int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(actual_cost), -1)::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, teamReq, teamKeyID).Scan(&logCount, &actualCost))
	t.Logf("TEAM usage_logs count=%d actual_cost=%.6f", logCount, actualCost)
	require.Equal(t, 1, logCount)
	require.InDelta(t, gc320AppExpectedCost, actualCost, 1e-6)

	// 真实分录 2：team_usage_daily 记到该成员当日聚合
	var requests int64
	var dailyCost string
	require.NoError(t, f.db.QueryRow(
		`SELECT requests, actual_cost::text FROM team_usage_daily
		  WHERE team_id = $1 AND user_id = $2 AND bucket_date = (NOW() AT TIME ZONE 'UTC')::date`,
		teamID, member,
	).Scan(&requests, &dailyCost))
	t.Logf("TEAM team_usage_daily requests=%d actual_cost=%s", requests, dailyCost)
	require.Equal(t, int64(1), requests)
	require.InDelta(t, gc320AppExpectedCost, mustParseFloat(t, dailyCost), 1e-6)

	// 真实分录 3：team_members.quota_used 累加
	var quotaUsed float64
	require.NoError(t, f.db.QueryRow(`SELECT quota_used::double precision FROM team_members WHERE team_id = $1 AND user_id = $2`, teamID, member).Scan(&quotaUsed))
	t.Logf("TEAM member quota_used=%.6f", quotaUsed)
	require.InDelta(t, gc320AppExpectedCost, quotaUsed, 1e-6)

	// 同一逻辑请求重放（同 request_id）：不重复扣团队、不多出分录
	require.NoError(t, f.recordUsage(teamReq, teamKeyID, member, accountID))
	require.InDelta(t, teamAfter, f.team.userBalanceFloat(teamID, "team"), 1e-6, "重放不得二次扣团队")
	require.InDelta(t, memberAfter, f.team.userBalanceFloat(member), 1e-6, "重放不得扣成员")
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(actual_cost), -1)::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, teamReq, teamKeyID).Scan(&logCount, &actualCost))
	require.Equal(t, 1, logCount, "重放不得多出 usage_logs 分录")
	require.NoError(t, f.db.QueryRow(
		`SELECT requests FROM team_usage_daily WHERE team_id = $1 AND user_id = $2 AND bucket_date = (NOW() AT TIME ZONE 'UTC')::date`,
		teamID, member,
	).Scan(&requests))
	require.Equal(t, int64(1), requests, "重放不得二次累加 team_usage_daily")
	var dedupCount int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM usage_billing_dedup WHERE request_id = $1 AND api_key_id = $2`, teamReq, teamKeyID).Scan(&dedupCount))
	t.Logf("REPLAY dedup=%d logs=%d team=%.4f", dedupCount, logCount, f.team.userBalanceFloat(teamID, "team"))
	require.Equal(t, 1, dedupCount, "同 request_id 只应有一条去重记录")

	// 个人 Key：扣本人、不扣团队
	personalReq := "tc13app-req-personal-1"
	require.NoError(t, f.recordUsage(personalReq, personalKeyID, member, accountID))
	personalAfter := f.team.userBalanceFloat(member)
	teamStill := f.team.userBalanceFloat(teamID, "team")
	t.Logf("POST-PERSONAL member=%.4f team=%.4f", personalAfter, teamStill)
	require.InDelta(t, memberAfter-gc320AppExpectedCost, personalAfter, 1e-6, "个人 Key 必须扣本人")
	require.InDelta(t, teamAfter, teamStill, 1e-6, "个人 Key 不得扣团队")

	// 个人请求不进团队用量
	var teamReqCount int64
	require.NoError(t, f.db.QueryRow(
		`SELECT requests FROM team_usage_daily WHERE team_id = $1 AND user_id = $2 AND bucket_date = (NOW() AT TIME ZONE 'UTC')::date`,
		teamID, member,
	).Scan(&teamReqCount))
	require.Equal(t, int64(1), teamReqCount, "个人 Key 请求不计入团队用量")
}

// recordUsageTokens 用指定 token 数走 GatewayService.RecordUsage（claude-3-5-sonnet $3/$15 per MTok，
// 倍率 1.0 → 成本 = in*3e-6 + out*15e-6）。
func (f *gc320AppFixture) recordUsageTokens(requestID string, keyID, userID, accountID int64, in, out int) error {
	f.t.Helper()
	return f.gw.RecordUsage(context.Background(), &service.RecordUsageInput{
		Result: &service.ForwardResult{
			RequestID: requestID,
			Usage: service.ClaudeUsage{
				InputTokens:  in,
				OutputTokens: out,
			},
			Model:    "claude-3-5-sonnet",
			Duration: time.Second,
		},
		APIKey: &service.APIKey{
			ID:     keyID,
			UserID: userID,
			Key:    fmt.Sprintf("key-%d", keyID),
		},
		User:    &service.User{ID: userID},
		Account: &service.Account{ID: accountID, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey},
	})
}

// TestGC320TC14App GatewayService.RecordUsage 应用路径的 owner 兜底边界：
//  1. 团队余额不足（超额）只把团队钱包扣成负数，不转扣 owner/成员；
//  2. 团队在途已软删 → 转扣 owner 个人，成员不动；
//  3. 团队行硬删后 api_keys.team_id 由 FK 置 NULL → 按个人 Key 扣成员本人。
func TestGC320TC14App(t *testing.T) {
	f := newGC320GatewayApp(t, newGC320TeamDB(t))

	owner, _ := f.team.createUser("tc14app_owner")
	member, _ := f.team.createUser("tc14app_member")
	require.NoError(t, f.team.setBalance(owner, "500.00000000"))
	require.NoError(t, f.team.setBalance(member, "500.00000000"))

	teamID := gc320TeamID(t, f.team.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC14 App Team"}))
	f.team.joinTeam(t, teamID, owner, member)

	accountID := f.createAccount()
	teamKeyID := f.createKey(member, &teamID)

	dep := f.team.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 1, "ref_id": "tc14app-dep",
	})
	require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)

	ownerBase := f.team.userBalanceFloat(owner)
	memberBase := f.team.userBalanceFloat(member)
	teamBase := f.team.userBalanceFloat(teamID, "team")
	t.Logf("PRE owner=%.4f member=%.4f team=%.4f", ownerBase, memberBase, teamBase)

	// 1) 超额：成本 $6（1M input + 200k output），团队余额只有 1 → 团队变 -5，owner/成员不动
	overdraftReq := "tc14app-req-overdraft"
	require.NoError(t, f.recordUsageTokens(overdraftReq, teamKeyID, member, accountID, 1000000, 200000))
	teamAfter := f.team.userBalanceFloat(teamID, "team")
	t.Logf("OVERDRAFT team=%.4f owner=%.4f member=%.4f", teamAfter, f.team.userBalanceFloat(owner), f.team.userBalanceFloat(member))
	require.InDelta(t, teamBase-6.0, teamAfter, 1e-6, "超额只扣团队钱包，扣成负数")
	require.InDelta(t, ownerBase, f.team.userBalanceFloat(owner), 1e-6, "余额不足不得转扣 owner")
	require.InDelta(t, memberBase, f.team.userBalanceFloat(member), 1e-6, "余额不足不得转扣成员")
	var overdraftLogCost float64
	require.NoError(t, f.db.QueryRow(`SELECT actual_cost::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, overdraftReq, teamKeyID).Scan(&overdraftLogCost))
	require.InDelta(t, 6.0, overdraftLogCost, 1e-6)
	var requests int64
	require.NoError(t, f.db.QueryRow(
		`SELECT requests FROM team_usage_daily WHERE team_id = $1 AND user_id = $2 AND bucket_date = (NOW() AT TIME ZONE 'UTC')::date`,
		teamID, member,
	).Scan(&requests))
	require.Equal(t, int64(1), requests)

	// 2) 在途解散：软删团队行后再结算既有团队 Key 的请求 → 转扣 owner（$1.05），团队与成员不动
	_, err := f.db.Exec(`UPDATE teams SET deleted_at = NOW() WHERE id = $1`, teamID)
	require.NoError(t, err)

	ownerBefore := f.team.userBalanceFloat(owner)
	memberBefore := f.team.userBalanceFloat(member)
	teamBefore := f.team.userBalanceFloat(teamID, "team")

	dissolvedReq := "tc14app-req-dissolved"
	require.NoError(t, f.recordUsageTokens(dissolvedReq, teamKeyID, member, accountID, 100000, 50000))
	t.Logf("DISSOLVED owner=%.4f member=%.4f team=%.4f",
		f.team.userBalanceFloat(owner), f.team.userBalanceFloat(member), f.team.userBalanceFloat(teamID, "team"))
	require.InDelta(t, ownerBefore-1.05, f.team.userBalanceFloat(owner), 1e-6, "在途解散转扣 owner")
	require.InDelta(t, memberBefore, f.team.userBalanceFloat(member), 1e-6, "在途解散不得扣成员")
	require.InDelta(t, teamBefore, f.team.userBalanceFloat(teamID, "team"), 1e-6, "软删团队行余额不应再被改")
	var dissolvedCost float64
	require.NoError(t, f.db.QueryRow(`SELECT actual_cost::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, dissolvedReq, teamKeyID).Scan(&dissolvedCost))
	require.InDelta(t, 1.05, dissolvedCost, 1e-6)
	// 3) 团队行硬删 → api_keys.team_id 由 FK 置 NULL → 按个人 Key 扣成员（$0.60 = 200k input）
	_, err = f.db.Exec(`DELETE FROM teams WHERE id = $1`, teamID)
	require.NoError(t, err)
	var teamRef sql.NullInt64
	require.NoError(t, f.db.QueryRow(`SELECT team_id FROM api_keys WHERE id = $1`, teamKeyID).Scan(&teamRef))
	require.False(t, teamRef.Valid, "FK 必须把 api_keys.team_id 置 NULL")

	memberBeforeDetach := f.team.userBalanceFloat(member)
	detachedReq := "tc14app-req-detached"
	require.NoError(t, f.recordUsageTokens(detachedReq, teamKeyID, member, accountID, 200000, 0))
	t.Logf("DETACHED member=%.4f owner=%.4f", f.team.userBalanceFloat(member), f.team.userBalanceFloat(owner))
	require.InDelta(t, memberBeforeDetach-0.60, f.team.userBalanceFloat(member), 1e-6, "team_id 置 NULL 后按个人 Key 扣成员")
	var detachedCost float64
	require.NoError(t, f.db.QueryRow(`SELECT actual_cost::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, detachedReq, teamKeyID).Scan(&detachedCost))
	require.InDelta(t, 0.60, detachedCost, 1e-6)
}

// newGC320TeamDB 打开隔离库连接（GC320_TEAM_DATABASE_URL，默认 55440 仅在未设置时回退）。
func newGC320TeamDB(t *testing.T) *sql.DB {
	t.Helper()
	base := newGC320TeamFixture(t)
	return base.db
}
