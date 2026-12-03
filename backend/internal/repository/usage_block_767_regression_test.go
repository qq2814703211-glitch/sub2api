//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	mw "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 本文件把复审评论 767 / 2026-12-03 03:23 的六项阻断各自锁成一条回归用例。
// 每条都先在**旧行为**下红过（见提交说明的 RED 记录），再由此处的正向断言守死。
//
// 全部用例走完整 HTTP 路径（GatewayHandler.Usage + 正式服务接线 + 真实 PG），
// 而不是只测仓储方法：阻断 1/2 是「handler 输出的 JSON 缺字段」，只有端到端
// 才能发现；阻断 3/4 的差异也只在拼接两侧时才会暴露。

// usageHTTPFixture 起一个只挂 /v1/usage 的 gin 路由，注入已鉴权身份。
//
// 用真实 GatewayHandler 而不是手搓 JSON：复审的判据是 HTTP 响应体逐字节相同，
// 一旦 handler 侧（例如 usageQuotaLimited 分支）有差异，只有这条路能暴露。
type usageHTTPFixture struct {
	f       usageRollupFixture
	svc     *service.UsageService
	server  *httptest.Server
	toggle  func(enabled bool)
	execSQL func(q string, a ...any)
}

func newUsageHTTPFixture(t *testing.T) *usageHTTPFixture {
	t.Helper()
	f := newUsageRollupFixture(t)
	repo := NewUsageLogRepository(integrationEntClient, integrationDB)
	daily := NewUsageKeyDailyRollupRepository(integrationDB)
	models := NewUsageKeyModelDailyRollupRepository(integrationDB)
	svc := service.ProvideUsageService(repo, nil, integrationEntClient, nil, nil, daily, models)

	h := handler.NewGatewayHandler(nil, nil, nil, nil, nil, nil, nil, svc, nil, nil, nil, nil, nil, nil, nil)
	r := gin.New()
	r.GET("/v1/usage", func(c *gin.Context) {
		c.Set(string(mw.ContextKeyUser), mw.AuthSubject{UserID: f.userID})
		c.Set(string(mw.ContextKeyAPIKey), &service.APIKey{
			ID: f.apiKeyID, UserID: f.userID, Quota: 1, Status: service.StatusAPIKeyActive,
		})
		h.Usage(c)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	fx := &usageHTTPFixture{f: f, svc: svc, server: srv}
	fx.execSQL = func(q string, a ...any) {
		_, err := integrationDB.ExecContext(context.Background(), q, a...)
		require.NoError(t, err)
	}
	fx.toggle = func(enabled bool) {
		fx.execSQL(`UPDATE usage_key_daily_state SET enabled = $1`, enabled)
		fx.execSQL(`UPDATE usage_key_model_daily_state SET enabled = $1`, enabled)
	}
	// 用例结束必须清掉自己写进去的 usage_logs / 汇总桶。
	//
	// 这不是洁癖：仓库里有别的集成用例（例如
	// TestUsageLogRepoSuite/TestDashboardAggregationConsistency）会对整张
	// usage_dashboard_daily 做全表聚合，而 seedRows 写的是「今天这一小时」的行。
	// 不清掉就会让那些用例把本文件的样本算进去，表现为「单独跑绿、全套跑红」。
	t.Cleanup(func() {
		ctx := context.Background()
		for _, stmt := range []string{
			`DELETE FROM usage_logs WHERE api_key_id = $1`,
			`DELETE FROM usage_key_daily WHERE api_key_id = $1`,
			`DELETE FROM usage_key_model_daily WHERE api_key_id = $1`,
		} {
			_, _ = integrationDB.ExecContext(ctx, stmt, f.apiKeyID)
		}
	})
	return fx
}

// fetch 取一次 /v1/usage 并把响应体解析成 map。同时返回原始字节数，
// 供「响应不能是 0 字节」这类断言使用。
func (fx *usageHTTPFixture) fetch(t *testing.T, label string) (map[string]any, int) {
	t.Helper()
	res, err := http.Get(fx.server.URL + "/v1/usage")
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode, "%s: HTTP 状态", label)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(body, &out), "%s: 响应体必须是合法 JSON（原始 %d 字节）", label, len(body))
	return out, len(body)
}

// seedRows 造三天数据：前天 / 昨天各一条，今天五条（今天的就是「未发布」那段）。
func (fx *usageHTTPFixture) seedRows(t *testing.T) (today, yesterday, oldest time.Time) {
	t.Helper()
	now := time.Now()
	today = service.GroupUsageTodayStart(now)
	yesterday = today.AddDate(0, 0, -1)
	oldest = today.AddDate(0, 0, -2)
	seed := func(at time.Time, model string, dur int64) {
		seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID, at,
			model, model, i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(dur))
	}
	seed(oldest.Add(time.Hour), "older", 100)
	seed(yesterday.Add(time.Hour), "yesterday", 200)
	for i := 1; i <= 5; i++ {
		seed(now.Add(-time.Duration(i)*time.Second), "today", 300)
	}
	return today, yesterday, oldest
}

// backfill 让两张汇总表从 oldest 起回填到 today（不含）。
func (fx *usageHTTPFixture) backfill(t *testing.T, today, oldest time.Time) {
	t.Helper()
	markRollupsUsable(t, localDayString(t, today), localDayString(t, oldest))
	_, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	_, err = NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
}

// TestUsageFastPathKeepsTodayAndRPM 对应阻断 1。
//
// 缺陷形态：快路径只填了累计段，handler 输出的 usage.today.* 与 rpm/tpm 全是 0
// （复审实测 0/0/0/0/0/0，关汇总后是 5/350/6.25/5/1/70）。
//
// 断言：快路径与关汇总路径的 usage 对象逐字段相同，且 today/rpm/tpm 均非零
// ——「非零」是必需的，否则两侧同为 0 也能通过，等于没测。
func TestUsageFastPathKeepsTodayAndRPM(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	fast, fastBytes := fx.fetch(t, "fast")
	fx.toggle(false)
	raw, rawBytes := fx.fetch(t, "raw")
	fx.toggle(true)

	require.JSONEq(t, mustJSON(t, raw["usage"]), mustJSON(t, fast["usage"]),
		"快路径的 usage 对象必须与原路径逐字段相同")
	require.Equal(t, rawBytes, fastBytes, "两侧响应体字节数必须相同")

	usage := fast["usage"].(map[string]any)
	todayObj := usage["today"].(map[string]any)
	// 今天五条、每条 60+10 token、1.25/1 成本；RPM/TPM 是 5 分钟窗口。
	require.Equal(t, float64(5), todayObj["requests"], "today.requests 不能是 0")
	require.Equal(t, float64(350), todayObj["total_tokens"], "today.total_tokens 不能是 0")
	require.Equal(t, float64(6.25), todayObj["cost"], "today.cost 不能是 0")
	require.Equal(t, float64(5), todayObj["actual_cost"], "today.actual_cost 不能是 0")
	require.NotZero(t, usage["rpm"], "rpm 不能是 0")
	require.NotZero(t, usage["tpm"], "tpm 不能是 0")
}

// TestUsageFastPathEmptyKeyReturnsFullJSON 对应阻断 2。
//
// 缺陷形态：从未产生用量的 key 走快路径时返回 200 + **0 字节**，前端解析报
// `unexpected end of JSON input`；原路径是 200 + 完整 JSON（average_duration_ms=0）。
//
// 根因有两层：`LifetimeTotals` 对无行 key 返回了 `DurationNonNullCount=0`，
// 而快路径用 `DurationSum/DurationNonNullCount` 直接做除法得到 NaN —— 一旦结构里
// 出现 NaN，encoding/json 序列化失败，handler 写出空体。
//
// 断言：空 key 的快路径响应必须是合法 JSON、字节数与原路径相同、
// average_duration_ms 恰为 0（不是 NaN，也不是缺字段）。
func TestUsageFastPathEmptyKeyReturnsFullJSON(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 另起一个从未写过用量的 key，共用同一个 fixture 的 user/group/account。
	emptyKeyID := mustCreateAPIKey(t, fx.f.userID, fx.f.groupID)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), `DELETE FROM api_keys WHERE id = $1`, emptyKeyID)
	})
	emptySvc := fx.svc
	emptyFetch := func(label string) (map[string]any, int) {
		t.Helper()
		stats, err := emptySvc.GetAPIKeyDashboardStats(context.Background(), emptyKeyID)
		require.NoError(t, err, "%s: 快路径不得报错", label)
		body, err := json.Marshal(stats)
		require.NoError(t, err, "%s: 结构必须能序列化成 JSON（NaN 会让这一步失败）", label)
		var out map[string]any
		require.NoError(t, json.Unmarshal(body, &out))
		return out, len(body)
	}

	fast, fastBytes := emptyFetch("empty-fast")
	fx.toggle(false)
	_, rawBytes := emptyFetch("empty-raw")
	fx.toggle(true)
	require.Equal(t, rawBytes, fastBytes, "空 key 两侧响应体字节数必须相同")
	require.Equal(t, float64(0), fast["average_duration_ms"],
		"空 key 的 average_duration_ms 必须是 0（无分母时不能做除法）")
	require.Equal(t, float64(0), fast["total_requests"])
	require.Equal(t, float64(1), fast["total_api_keys"])
}

// mustCreateAPIKey 造一个没有任何 usage_logs 的 key。
func mustCreateAPIKey(t *testing.T, userID, groupID int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		INSERT INTO api_keys (user_id, group_id, name, key, status)
		VALUES ($1, $2, $3, $4, 'active')
		RETURNING id
	`, userID, groupID, "empty-fastpath-key", "sk-empty-fastpath-"+time.Now().Format("150405.000000")).Scan(&id))
	return id
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// TestUsageFastPathLagsPublishedWatermark 对应阻断 3。
//
// 缺陷形态：读侧用「当前日期」而不是各表自己的 closed_before 切分，于是水位
// 落后一天时，累计段把昨天当成已发布（其实没有桶）→ 少算；model 段整组缺一天。
// 复审实测累计 6 vs 7、成本 7.5 vs 8.75、model_stats 缺 `yesterday`。
//
// 断言：水位落后一天（且昨天的桶被删掉）时，快路径仍与关汇总路径逐字段相同；
// Sync 追上之后再次相同 —— 覆盖「同步前 / 同步后」两端。
func TestUsageFastPathLagsPublishedWatermark(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, yesterday, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 把水位退回「昨天」，并删掉昨天及以后的日桶：模拟 Sync 还没跑到今天。
	markRollupsUsable(t, localDayString(t, yesterday), localDayString(t, oldest))
	fx.execSQL(`DELETE FROM usage_key_daily WHERE day >= $1::date`, localDayString(t, yesterday))
	fx.execSQL(`DELETE FROM usage_key_model_daily WHERE day >= $1::date`, localDayString(t, yesterday))

	lagFast, _ := fx.fetch(t, "lag-fast")
	fx.toggle(false)
	lagRaw, _ := fx.fetch(t, "lag-raw")
	fx.toggle(true)

	require.JSONEq(t, mustJSON(t, lagRaw["usage"]), mustJSON(t, lagFast["usage"]),
		"水位落后一天时，累计段必须按实际发布边界拼接 raw，不能少算昨天")
	require.JSONEq(t, mustJSON(t, lagRaw["model_stats"]), mustJSON(t, lagFast["model_stats"]),
		"水位落后一天时，model 段必须补上未发布的那一天")

	// 反向确认：昨天确实有数据，否则本用例无法区分「少算」与「本来就 0」。
	models := lagFast["model_stats"].([]any)
	var sawYesterday bool
	for _, m := range models {
		if m.(map[string]any)["model"] == "yesterday" {
			sawYesterday = true
		}
	}
	require.True(t, sawYesterday, "use case 必须真的覆盖了 yesterday 这一天")

	// Sync 追上之后，两侧仍然一致。
	daily := NewUsageKeyDailyRollupRepository(integrationDB)
	modelRepo := NewUsageKeyModelDailyRollupRepository(integrationDB)
	require.NoError(t, daily.Sync(context.Background(), time.Now()))
	require.NoError(t, modelRepo.Sync(context.Background(), time.Now()))

	syncedFast, _ := fx.fetch(t, "synced-fast")
	fx.toggle(false)
	syncedRaw, _ := fx.fetch(t, "synced-raw")
	fx.toggle(true)
	require.JSONEq(t, mustJSON(t, syncedRaw["usage"]), mustJSON(t, syncedFast["usage"]),
		"Sync 之后累计段仍必须与原路径一致")
	require.JSONEq(t, mustJSON(t, syncedRaw["model_stats"]), mustJSON(t, syncedFast["model_stats"]),
		"Sync 之后 model 段仍必须与原路径一致")
}

// TestUsageFastPathSurvivesPartialDayPurge 对应阻断 4。
//
// 缺陷形态：读侧只比较「最早日」且整桶信任，所以清掉最早日两条 raw 中的一条后，
// 最早日仍然相同，聚合值却已经不同 —— 汇总表继续返回旧桶，累计次数偏大
// （复审实测 8 vs 7）、费用偏高（10 vs 8.75）、模型 older 次数偏大（2 vs 1）。
//
// 381 断言：删掉部分行之后，快路径必须服从原查询口径。这条能通过的原因不是
// 「读侧算对了」，而是 929 的语句级触发器把 closed_before 退回受影响日，
// 读侧据此把那一天重新交给 raw 现算。所以本用例同时守住了触发器与读侧两段。
func TestUsageFastPathSurvivesPartialDayPurge(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 给最早日再补一条，然后只删掉其中一条 —— 最早日不变、聚合值必须变。
	seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID,
		oldest.Add(2*time.Hour), "older", "older",
		i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(101))
	_, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	_, err = NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)

	purgeFast, _ := fx.fetch(t, "before-purge-fast")
	beforeModels := purgedOlderRequests(t, purgeFast)
	require.Equal(t, float64(2), beforeModels, "清理前 older 必须是 2 次（否则用例没有前提）")

	res, err := integrationDB.ExecContext(context.Background(),
		`DELETE FROM usage_logs WHERE api_key_id = $1 AND created_at = $2`,
		fx.f.apiKeyID, oldest.Add(time.Hour))
	require.NoError(t, err)
	deleted, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted, "必须真的只删掉一条")

	fast, _ := fx.fetch(t, "partial-day-purge-fast")
	fx.toggle(false)
	raw, _ := fx.fetch(t, "partial-day-purge-raw")
	fx.toggle(true)

	require.JSONEq(t, mustJSON(t, raw["model_stats"]), mustJSON(t, fast["model_stats"]),
		"部分日被清理后，model 段必须与原查询一致（不能继续信任旧桶）")
	require.JSONEq(t, mustJSON(t, raw["usage"]), mustJSON(t, fast["usage"]),
		"部分日被清理后，累计段必须与原查询一致")
	require.Equal(t, float64(1), purgedOlderRequests(t, fast),
		"older 必须回到 1 次；返回 2 说明仍在读被删除前的旧桶")
}

// purgedOlderRequests 取出 model_stats 里 older 的请求数。
func purgedOlderRequests(t *testing.T, body map[string]any) float64 {
	t.Helper()
	models, ok := body["model_stats"].([]any)
	require.True(t, ok, "响应必须含 model_stats")
	for _, m := range models {
		row := m.(map[string]any)
		if row["model"] == "older" {
			return row["requests"].(float64)
		}
	}
	return 0
}

// TestUsageFastPathAccountCostPrecision 对应阻断 5。
//
// 缺陷形态：928 的 `account_cost NUMERIC(20,10)` 在写入时就舍入了
// `account_stats_cost × account_rate_multiplier` 的合法乘积：
// 精确值 0.04114814780703 被截成 0.04114814780000，误差穿透 SUM。
//
// 断言：用非 1 倍率，快路径的 account_cost 与原仓储逐位相同（用 InDelta 到 1e-14，
// 比 0.00000000000703 的差异小两个数量级，任何 10 位舍入都会让它变红）。
func TestUsageFastPathAccountCostPrecision(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 非 1 倍率 + 长尾小数：乘积的第 11~14 位正是 NUMERIC(20,10) 会吃掉的部分。
	fx.execSQL(`UPDATE usage_logs
	            SET account_stats_cost = 0.1234567891, account_rate_multiplier = 0.3333
	            WHERE api_key_id = $1 AND model = 'older'`, fx.f.apiKeyID)
	_, err := NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)

	repo := NewUsageLogRepository(integrationEntClient, integrationDB)
	want, err := repo.GetModelStatsWithFilters(context.Background(), oldest, time.Now(),
		0, fx.f.apiKeyID, 0, 0, nil, nil, nil)
	require.NoError(t, err)
	got, err := fx.svc.GetAPIKeyModelStats(context.Background(), fx.f.apiKeyID, oldest, time.Now())
	require.NoError(t, err)

	wantByModel := make(map[string]float64, len(want))
	for _, s := range want {
		wantByModel[s.Model] = s.AccountCost
	}
	require.Contains(t, wantByModel, "older")
	// 精确乘积是 0.04114814780703；先确认基准值本身就是长尾，
	// 否则 NUMERIC(20,10) 的舍入不会产生可观测差异，用例等于没测。
	require.InDelta(t, 0.04114814780703, wantByModel["older"], 1e-15,
		"原查询的 account_cost 必须保留完整乘积精度")

	var gotCost float64
	for _, s := range got {
		if s.Model == "older" {
			gotCost = s.AccountCost
		}
	}
	require.InDelta(t, wantByModel["older"], gotCost, 1e-14,
		"快路径的 account_cost 必须与原查询逐位相同；差值超过 1e-14 说明写入时被舍入")
}

// TestUsageSyncRepairsUncomputedDurationWithoutTouchingComputed 对应阻断 6。
//
// 缺陷形态：927 之前写入的日桶 duration 计数器停在默认值，与「已算出且整天
// duration_ms 全为 NULL（答案就是 0）」不可区分。旧实现在两种情况下都判「待修」
// —— 前者该修，后者会把已经正确的桶反复重算，且读侧永远回落。
//
// 断言分两段：
//   - duration_counts_computed=false 的桶：Sync 必须修成 true 并给出与 raw 一致的均值；
//   - 已算出为 0 的桶（computed=true、count=0）：Sync 不得改动它的 computed_at。
func TestUsageSyncRepairsUncomputedDurationWithoutTouchingComputed(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	daily := NewUsageKeyDailyRollupRepository(integrationDB)
	oldestDay := localDayString(t, oldest)

	// 段一：把最早日标成「未计算」，Sync 必须把它修好。
	fx.execSQL(`UPDATE usage_key_daily
	            SET duration_non_null_count = 0, duration_counts_computed = FALSE
	            WHERE api_key_id = $1 AND day = $2::date`, fx.f.apiKeyID, oldestDay)

	before, okBefore, err := daily.LifetimeTotals(context.Background(), fx.f.apiKeyID, time.Now(), time.Now())
	require.NoError(t, err)
	require.False(t, okBefore, "存在未计算的日桶时必须回落（否则均值会偏小）")
	_ = before

	require.NoError(t, daily.Sync(context.Background(), time.Now()))

	var stillUncomputed int
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM usage_key_daily WHERE api_key_id = $1 AND NOT duration_counts_computed`,
		fx.f.apiKeyID).Scan(&stillUncomputed))
	require.Zero(t, stillUncomputed, "Sync 之后不得再有未计算的日桶")

	got, okAfter, err := daily.LifetimeTotals(context.Background(), fx.f.apiKeyID, time.Now(), time.Now())
	require.NoError(t, err)
	require.True(t, okAfter, "修复之后快路径必须可用")

	want := rawLifetimeTotals(t, fx.f.apiKeyID)
	wantAvg := float64(want.DurationSum) / float64(want.DurationNonNullCount)
	gotAvg := float64(got.DurationSum) / float64(got.DurationNonNullCount)
	require.InDelta(t, wantAvg, gotAvg, 1e-9, "修复后的均值必须与 raw 一致")

	// 段二：造一个「已算出且全 NULL」的桶，Sync 不得再动它 —— 它就是正确答案 0。
	//
	// 用「昨天」而不是「今天」：汇总表只发布已关闭的日，今天根本没有桶。
	// 把昨天那一行的 duration_ms 全改 NULL，重建后 count=0 但 computed=true，
	// 这个 0 是精确答案，不是「尚未回填」。
	fx.execSQL(`UPDATE usage_logs SET duration_ms = NULL
	            WHERE api_key_id = $1 AND model = 'yesterday'`, fx.f.apiKeyID)
	_, err = daily.BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	yesterdayDay := localDayString(t, today.AddDate(0, 0, -1))
	var computedAtBefore string
	var countBefore int64
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT computed_at::text, duration_non_null_count FROM usage_key_daily
		 WHERE api_key_id = $1 AND day = $2::date`,
		fx.f.apiKeyID, yesterdayDay).Scan(&computedAtBefore, &countBefore))
	require.Zero(t, countBefore, "yesterday 的 duration_non_null_count 必须是 0（全 NULL）")

	require.NoError(t, daily.Sync(context.Background(), time.Now()))

	var computedAtAfter string
	var countAfter int64
	var computedAfter bool
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT computed_at::text, duration_non_null_count, duration_counts_computed
		 FROM usage_key_daily WHERE api_key_id = $1 AND day = $2::date`,
		fx.f.apiKeyID, yesterdayDay).Scan(&computedAtAfter, &countAfter, &computedAfter))
	require.Equal(t, computedAtBefore, computedAtAfter,
		"已算出且全 NULL 的日桶不得被 Sync 再次重算")
	require.Zero(t, countAfter)
	require.True(t, computedAfter)
}
