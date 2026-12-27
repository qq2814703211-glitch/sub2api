//go:build integration

package handler_test

// gc320 B3·grok 运行态验收（同根缺口 #2327 / 明镜 r3 反例）。
//
// 真实生产调用链（不在 input 里手填失效器）：
//
//	Gin 请求上下文（api_key = 真实 ValidateKey 得到的团队 Key，ctx 带 request id）
//	→ OpenAIGatewayService.ForwardAsChatCompletions（handler/openai_chat_completions.go:346 的真实入口）
//	→ forwardAsRawChatCompletions → 假上游返回带 SAFETY_CHECK_TYPE marker 的 403
//	→ handleChatCompletionsErrorResponse → handleCompatErrorResponse
//	→ chargeGrokViolationFeeForRefusal → GrokViolationFeeInputFromGin
//	→ ChargeGrokViolationFeeIfNeeded → usageBillingRepo.Apply（真实 PG 团队钱包）
//
// 装配走生产同点 handler.ProvideOpenAIGatewayHandler(...)，其内部
// gatewayService.SetVideoBillingAuthCache(apiKeyService) 注入与认证中间件同一份
// *APIKeyService（L1 真实启用、先证明命中、不人工清缓存、不等 TTL）。
//
// 断言：扣团队 1.05 并把成员配额 / 团队日预算打满后，同一 Key 的下一笔立即在准入被拒；
// 同一 request id 重放只保留一条 :violation_fee 去重行、一条原 request id 审计行、钱包只扣一次；
// 无 marker 的 403 不收费、不驱逐。

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// gc320B3GrokMarkerBody 是 xAI 真实拒绝体：带 SAFETY_CHECK_TYPE marker 的 403。
const gc320B3GrokMarkerBody = `{"error":{"code":"content_filter","message":"I'm sorry, I can't help with that request. Failed check: SAFETY_CHECK_TYPE"}}`

// gc320B3GrokPlainRefusalBody 是无 marker 的普通拒绝（不收费）。
const gc320B3GrokPlainRefusalBody = `{"error":{"code":"content_filter","message":"I'm sorry, I can't help with that request."}}`

// countOf 统计 fake 缓存里针对某个 cacheKey 的删除次数（失效记录）。
func (c *mjR2FakeCache) countOf(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, k := range c.deleted {
		if k == key {
			n++
		}
	}
	return n
}

type gc320B3SettingRepo struct {
	service.SettingRepository
}

func (gc320B3SettingRepo) GetValue(_ context.Context, key string) (string, error) {
	if key == service.SettingKeyGrokViolationFeeSettings {
		return `{"enabled":true,"amount":1.05}`, nil
	}
	return "", service.ErrSettingNotFound
}

// gc320B3BillingRepo 透传真实仓储，并记录 Apply 返回结果（验证结算侧真的报告打满）。
type gc320B3BillingRepo struct {
	service.UsageBillingRepository
	lastResult *service.UsageBillingApplyResult
	lastCmd    *service.UsageBillingCommand
	lastErr    error
	calls      int
}

func (r *gc320B3BillingRepo) Apply(ctx context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	res, err := r.UsageBillingRepository.Apply(ctx, cmd)
	r.lastResult, r.lastCmd, r.lastErr = res, cmd, err
	r.calls++
	return res, err
}

// gc320B3GrokUpstream 假上游：固定回放给定的 Grok 拒绝响应。
type gc320B3GrokUpstream struct {
	status int
	body   string
	calls  int
	paths  []string
}

func (u *gc320B3GrokUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls++
	u.paths = append(u.paths, req.URL.Path)
	_, _ = io.ReadAll(req.Body)
	return &http.Response{
		StatusCode: u.status,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
			"x-request-id": []string{"upstream-grok-403"},
		},
		Body: io.NopCloser(strings.NewReader(u.body)),
	}, nil
}

func (u *gc320B3GrokUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestGC320B3GrokFeeProductionEntryEvictsTeamAuthCache(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name string
		// prep 只调打满前的阈值（成员配额/团队日预算），不碰任何认证缓存。
		prep func(t *testing.T, db *sql.DB, teamID, memberID int64)
		want string
	}{
		{
			name: "member_quota",
			prep: func(t *testing.T, db *sql.DB, teamID, memberID int64) {
				_, err := db.Exec(`UPDATE team_members SET quota_limit = 1, quota_used = 0 WHERE id = $1`, memberID)
				require.NoError(t, err)
				_, err = db.Exec(`UPDATE teams SET daily_limit_usd = 0, daily_usage_usd = 0, daily_window_start = NULL,
					monthly_limit_usd = 0, monthly_usage_usd = 0, monthly_window_start = NULL WHERE id = $1`, teamID)
				require.NoError(t, err)
			},
			want: "TEAM_MEMBER_QUOTA_EXHAUSTED",
		},
		{
			name: "team_daily_budget",
			prep: func(t *testing.T, db *sql.DB, teamID, memberID int64) {
				_, err := db.Exec(`UPDATE team_members SET quota_limit = 0, quota_used = 0 WHERE id = $1`, memberID)
				require.NoError(t, err)
				_, err = db.Exec(`UPDATE teams SET daily_limit_usd = 1, daily_usage_usd = 0, daily_window_start = NOW(),
					monthly_limit_usd = 0, monthly_usage_usd = 0, monthly_window_start = NULL WHERE id = $1`, teamID)
				require.NoError(t, err)
			},
			want: "TEAM_BUDGET_EXHAUSTED",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			base := newGC320TeamFixture(t)
			db := base.db
			// L1 真实启用（TTL 120s）、L2 关；真实 938 触发器 + outbox worker 同时在跑（与生产同形）。
			e := newMjR2EnvOpts(t, base, nil, true, 120, 0, nil)
			ctx := context.Background()

			owner, _ := base.createUser("gc320b3_grok_" + tc.name)
			teamID := e.createTeamDirect(owner, "GC320 B3 GROK "+tc.name)
			e.setTeamBalance(teamID, 100)
			e.setUserBalance(owner, 0) // 个人余额 0：任何个人扣款都会立刻显形
			var memberID int64
			require.NoError(t, db.QueryRow(`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2`, teamID, owner).Scan(&memberID))

			baseReqID := fmt.Sprintf("gc320b3-grok-%s-%d", tc.name, time.Now().UnixNano())
			keyValue := fmt.Sprintf("sk-gc320b3-grok-%s-%d", tc.name, time.Now().UnixNano())
			keyID := e.insertKey(owner, &teamID, keyValue)
			ck := mjR2CacheKey(keyValue)

			// 阈值写入是 938 监听列，会入 outbox；等 worker 首遍投递完成后才预热缓存。
			tc.prep(t, db, teamID, memberID)
			time.Sleep(1500 * time.Millisecond)
			t.Logf("SETUP_DRAINED outbox_rows=%d fake_deletes=%d", e.outboxRows(ck), e.fake.countOf(ck))

			// 预热并证明命中：改 teams.balance（不在触发器列）后仍读到旧快照 100。
			k1, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
			require.NoError(t, err)
			require.NotNil(t, k1.TeamID, "必须是团队 Key（身份前提）")
			require.Equal(t, teamID, *k1.TeamID)
			require.NotNil(t, k1.TeamMember)
			require.Equal(t, "", gc320ErrCode(e.elig(k1)), "预热时尚未打满，准入应放行")
			time.Sleep(60 * time.Millisecond)

			_, err = db.Exec(`UPDATE teams SET balance = 42 WHERE id = $1`, teamID)
			require.NoError(t, err)
			kHit, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
			require.NoError(t, err)
			require.InDelta(t, 100.0, kHit.Team.Balance, 1e-9, "缓存必须命中：旧快照 100 而非 DB 42")
			_, err = db.Exec(`UPDATE teams SET balance = 100 WHERE id = $1`, teamID)
			require.NoError(t, err)
			t.Logf("CACHE_HIT_PROOF snapshot_balance=%.2f db_balance_restored=100 keyID=%d teamID=%d", kHit.Team.Balance, keyID, teamID)

			// 真实上游账号行（usage_logs.account_id FK）。
			accID := gc320B3InsertGrokAccount(t, db)

			cfg := &config.Config{}
			cfg.Default.RateMultiplier = 1.0
			cfg.Security.URLAllowlist.Enabled = false
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true

			upstream := &gc320B3GrokUpstream{status: http.StatusForbidden, body: gc320B3GrokMarkerBody}
			settingSvc := service.NewSettingService(gc320B3SettingRepo{}, cfg)
			realRepo := repository.NewUsageBillingRepository(nil, db)
			wrapped := &gc320B3BillingRepo{UsageBillingRepository: realRepo}
			svc := service.NewOpenAIGatewayService(
				nil, // accountRepo
				repository.NewUsageLogRepository(nil, db),
				wrapped,
				nil, nil, nil, nil, // userRepo, userSubRepo, userGroupRateRepo, cache
				cfg,
				nil, nil, // schedulerSnapshot, concurrencyService
				service.NewBillingService(cfg, nil),
				nil, nil, upstream, nil, // rateLimit, billingCache, httpUpstream, deferred
				nil, nil, nil, nil, // openAI/grok token providers, resolver, channelService
				nil, // balanceNotifyService
				settingSvc,
				nil, // userPlatformQuotaRepo
			)
			// 生产装配点：handler.ProvideOpenAIGatewayHandler 内
			// gatewayService.SetVideoBillingAuthCache(apiKeyService)，注入认证中间件同一份 *APIKeyService。
			h := handler.ProvideOpenAIGatewayHandler(svc, nil, nil, nil, e.apiKeys, nil, nil, nil, nil, nil, cfg, nil, nil, nil)
			require.NotNil(t, h)

			deletesBeforeCharge := e.fake.countOf(ck)
			outboxBeforeCharge := e.outboxRows(ck)
			pre := e.wallet(teamID, memberID, owner, "", keyID)
			require.InDelta(t, 100.0, pre.TeamBalance, 1e-9)
			require.InDelta(t, 0.0, pre.MemberQuota, 1e-9)

			// —— 真实拒绝入口：ChatCompletions → ForwardAsChatCompletions → marker 403 ——
			body := []byte(`{"model":"grok-4.6","messages":[{"role":"user","content":"hello"}],"stream":false}`)
			account := &service.Account{
				ID:          accID,
				Name:        "gc320-b3-grok-acc",
				Platform:    service.PlatformGrok,
				Type:        service.AccountTypeAPIKey,
				Concurrency: 1,
				Credentials: map[string]any{
					"api_key":  "xai-test-key",
					"base_url": "http://127.0.0.1:9/v1",
				},
			}
			callRefused := func(reqID string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(
					context.WithValue(ctx, ctxkey.RequestID, reqID))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set("api_key", kHit)
				_, ferr := svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
				require.Error(t, ferr, "marker 403 必须以错误返回")
				return rec
			}
			rec := callRefused(baseReqID)
			require.Equal(t, http.StatusForbidden, rec.Code)
			require.Equal(t, 1, upstream.calls, "必须真的走了一次上游请求（真实拒绝链）")
			require.Equal(t, 1, wrapped.calls, "Apply 只允许一次")
			require.NoError(t, wrapped.lastErr)
			require.NotNil(t, wrapped.lastResult)
			require.True(t, wrapped.lastResult.Applied)
			require.NotNil(t, wrapped.lastResult.PayerTeamID, "必须走团队钱包（身份更正）")
			require.Equal(t, teamID, *wrapped.lastResult.PayerTeamID)
			feeReq := baseReqID + ":violation_fee"
			require.Equal(t, feeReq, wrapped.lastCmd.RequestID, "费用去重键应为 <request_id>:violation_fee")
			require.InDelta(t, 1.05, wrapped.lastCmd.BalanceCost, 1e-9, "费率必须保持 1.05（不擅改）")
			t.Logf("GROK_APPLY_RESULT applied=%v payer_team=%d budget_exhausted=%v member_quota_exhausted=%v balance_cost=%.4f req=%s upstream_paths=%v",
				wrapped.lastResult.Applied, *wrapped.lastResult.PayerTeamID,
				wrapped.lastResult.TeamBudgetExhausted, wrapped.lastResult.MemberQuotaExhausted,
				wrapped.lastCmd.BalanceCost, wrapped.lastCmd.RequestID, upstream.paths)

			post := e.wallet(teamID, memberID, owner, feeReq, keyID)
			var auditCount int
			var auditCost float64
			require.NoError(t, db.QueryRow(
				`SELECT count(*), COALESCE(MIN(actual_cost), -1)::double precision FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`,
				baseReqID, keyID).Scan(&auditCount, &auditCost))
			t.Logf("GROK_POST team=%.4f daily=%.4f monthly=%.4f memberQuota=%.4f personal=%.4f dedup(%s)=%d audit_rows(base_req)=%d audit_cost=%.4f team_daily_req=%d",
				post.TeamBalance, post.DailyUsage, post.MonthlyUsage, post.MemberQuota, post.UserBalance,
				feeReq, post.DedupCount, auditCount, auditCost, post.TeamDailyReq)
			require.InDelta(t, 98.95, post.TeamBalance, 1e-6, "团队钱包应扣 1.05")
			require.InDelta(t, 0.0, post.UserBalance, 1e-9, "团队 Key 不得扣个人钱包")
			require.Equal(t, 1, post.DedupCount, "费用去重键应为 :violation_fee 且只一行")
			require.Equal(t, int64(1), post.TeamDailyReq)
			require.Equal(t, 1, auditCount, "收费审计行应落一条 usage_logs（原 request id）")
			require.InDelta(t, 1.05, auditCost, 1e-6)
			if tc.name == "member_quota" {
				require.InDelta(t, 1.05, post.MemberQuota, 1e-6)
				require.True(t, wrapped.lastResult.MemberQuotaExhausted, "结算侧必须报告成员配额打满")
			} else {
				require.InDelta(t, 1.05, post.DailyUsage, 1e-6)
				require.True(t, wrapped.lastResult.TeamBudgetExhausted, "结算侧必须报告团队日预算打满")
			}
			t.Logf("EVICTION_EVIDENCE fake_deletes_for_key before=%d after=%d outbox_rows before=%d after=%d",
				deletesBeforeCharge, e.fake.countOf(ck), outboxBeforeCharge, e.outboxRows(ck))

			// 关键：不人工清缓存、不等 TTL。同一 Key 的下一笔必须立即看到打满并在准入被拒。
			kNext, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
			require.NoError(t, err)
			require.NotNil(t, kNext.Team)
			require.NotNil(t, kNext.TeamMember)
			eligErr := e.elig(kNext)
			t.Logf("POST_CHARGE_NEXT_SNAPSHOT snapshot_balance=%.4f snapshot_daily=%.4f snapshot_memberQuota=%.4f member_limit=%v exhausted=%v elig_code=%q",
				kNext.Team.Balance, kNext.Team.DailyUsageUSD, kNext.TeamMember.QuotaUsed, kNext.TeamMember.QuotaLimit,
				kNext.Team.IsBudgetExhausted(), gc320ErrCode(eligErr))
			require.Equal(t, tc.want, gc320ErrCode(eligErr),
				"打满后同一 Key 的下一笔必须立即在准入被拒（无人工清缓存、不等 TTL）")
			if tc.name == "member_quota" {
				require.InDelta(t, 1.05, kNext.TeamMember.QuotaUsed, 1e-6, "快照必须已回源到打满态")
				require.True(t, kNext.TeamMember.IsQuotaExhausted())
			} else {
				require.InDelta(t, 1.05, kNext.Team.DailyUsageUSD, 1e-6, "快照必须已回源到打满态")
				require.True(t, kNext.Team.IsBudgetExhausted())
			}

			// 准入被拒不得产生任何扣款/账行。
			afterDeny := e.wallet(teamID, memberID, owner, feeReq, keyID)
			require.Equal(t, post, afterDeny, "准入拒绝不得改变钱包/配额/账本行数")

			// 重放同一费用 request（同一 request id 再走一次真实拒绝链）：不二次扣款、不新增去重/审计行。
			rec2 := callRefused(baseReqID)
			require.Equal(t, http.StatusForbidden, rec2.Code)
			replay := e.wallet(teamID, memberID, owner, feeReq, keyID)
			var replayAudit int
			require.NoError(t, db.QueryRow(
				`SELECT count(*) FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, baseReqID, keyID).Scan(&replayAudit))
			t.Logf("GROK_REPLAY team=%.4f daily=%.4f memberQuota=%.4f dedup=%d audit_rows(base_req)=%d team_daily_req=%d apply_calls=%d",
				replay.TeamBalance, replay.DailyUsage, replay.MemberQuota, replay.DedupCount, replayAudit, replay.TeamDailyReq, wrapped.calls)
			require.InDelta(t, 98.95, replay.TeamBalance, 1e-6, "重放不得二次扣款")
			require.InDelta(t, 1.05, replay.DailyUsage, 1e-6)
			require.InDelta(t, 1.05, replay.MemberQuota, 1e-6)
			require.Equal(t, 1, replay.DedupCount, "重放只保留一条 :violation_fee 去重行")
			require.Equal(t, 1, replayAudit, "重放只保留一条原 request id 审计行")
			require.Equal(t, int64(1), replay.TeamDailyReq, "重放不得二次累加 team_usage_daily")
		})
	}

	// 正控：无 marker 的 403 不收费、不驱逐（同一真实入口）。
	t.Run("no_marker_no_charge_no_evict", func(t *testing.T) {
		base := newGC320TeamFixture(t)
		db := base.db
		e := newMjR2EnvOpts(t, base, nil, true, 120, 0, nil)
		ctx := context.Background()

		owner, _ := base.createUser("gc320b3_grok_plain")
		teamID := e.createTeamDirect(owner, "GC320 B3 GROK PLAIN")
		e.setTeamBalance(teamID, 100)
		keyValue := fmt.Sprintf("sk-gc320b3-grok-plain-%d", time.Now().UnixNano())
		keyID := e.insertKey(owner, &teamID, keyValue)
		ck := mjR2CacheKey(keyValue)
		var plainMemberID int64
		require.NoError(t, db.QueryRow(`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2`, teamID, owner).Scan(&plainMemberID))

		k1, _, err := e.apiKeys.ValidateKey(ctx, keyValue)
		require.NoError(t, err)
		require.NotNil(t, k1.TeamMember)
		require.Equal(t, "", gc320ErrCode(e.elig(k1)))
		time.Sleep(60 * time.Millisecond)
		deletesBefore := e.fake.countOf(ck)

		cfg := &config.Config{}
		cfg.Default.RateMultiplier = 1.0
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		accID := gc320B3InsertGrokAccount(t, db)
		upstream := &gc320B3GrokUpstream{status: http.StatusForbidden, body: gc320B3GrokPlainRefusalBody}
		settingSvc := service.NewSettingService(gc320B3SettingRepo{}, cfg)
		wrapped := &gc320B3BillingRepo{UsageBillingRepository: repository.NewUsageBillingRepository(nil, db)}
		svc := service.NewOpenAIGatewayService(
			nil,
			repository.NewUsageLogRepository(nil, db),
			wrapped,
			nil, nil, nil, nil,
			cfg,
			nil, nil,
			service.NewBillingService(cfg, nil),
			nil, nil, upstream, nil,
			nil, nil, nil, nil,
			nil,
			settingSvc,
			nil,
		)
		h := handler.ProvideOpenAIGatewayHandler(svc, nil, nil, nil, e.apiKeys, nil, nil, nil, nil, nil, cfg, nil, nil, nil)
		require.NotNil(t, h)

		reqID := fmt.Sprintf("gc320b3-grok-plain-%d", time.Now().UnixNano())
		body := []byte(`{"model":"grok-4.6","messages":[{"role":"user","content":"hello"}],"stream":false}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(
			context.WithValue(ctx, ctxkey.RequestID, reqID))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("api_key", k1)
		account := &service.Account{
			ID: accID, Name: "gc320-b3-grok-plain-acc", Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
			Concurrency: 1,
			Credentials: map[string]any{"api_key": "xai-test-key", "base_url": "http://127.0.0.1:9/v1"},
		}
		_, ferr := svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
		require.Error(t, ferr)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, 1, upstream.calls)
		require.Equal(t, 0, wrapped.calls, "无 marker 的拒绝不得进入收费 Apply")

		w := e.wallet(teamID, plainMemberID, owner, reqID+":violation_fee", keyID)
		t.Logf("NO_MARKER_CONTROL team=%.4f dedup=%d team_daily_req=%d fake_deletes before=%d after=%d",
			w.TeamBalance, w.DedupCount, w.TeamDailyReq, deletesBefore, e.fake.countOf(ck))
		require.InDelta(t, 100.0, w.TeamBalance, 1e-9, "无 marker 不得扣费")
		require.Equal(t, 0, w.DedupCount, "无 marker 不得产生 :violation_fee 去重行")
		require.Equal(t, int64(0), w.TeamDailyReq)
		require.Equal(t, deletesBefore, e.fake.countOf(ck), "无 marker 不得驱逐认证快照")
	})
}

func gc320B3InsertGrokAccount(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var accID int64
	require.NoError(t, db.QueryRow(
		`INSERT INTO accounts (name, platform, type, status) VALUES ($1, 'grok', 'api_key', 'active') RETURNING id`,
		fmt.Sprintf("gc320-b3-grok-acc-%d", time.Now().UnixNano())).Scan(&accID))
	return accID
}
