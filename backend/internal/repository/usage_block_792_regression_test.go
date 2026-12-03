//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	mw "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 本文件固化第八轮复审（评论 792 / 793）的唯一一条阻断：**跨时区发布后的在途读**。
//
// 缺陷形态（`key_usage_daily_read_repo.go:257`、`:406`、`key_model_daily_rollup_repo.go:488`）：
// snapshot.usable 只比较 state.timezone_name 与请求时区 $6，没有确认它同时等于读节点的
// 分日时区 $4。于是：
//
//	读节点 Go 时区 UTC、DB 会话 TimeZone=UTC，请求 ?timezone=Asia/Shanghai
//	一条 2026-11-29 20:00:00+00 的用量在 UTC 日历属于 11-29（慢路径就是这么归的）
//	另一个节点以 Asia/Shanghai 回填并发布 → 它被写进 day=2026-11-30 的桶
//	在途请求 $6 与新的 state 时区相等 → usable=true → 读到 11-30 的桶
//	→ 该请求返回 11 月 30 日 1 次，而原查询、发布前请求、发布后新请求都是 11 月 29 日 1 次
//
// 修法：usable 判据里再加一项 state.timezone_name = $4（读节点分日时区），三者相等
// 才允许读桶。三处同构，本文件对三处分别给出行为回归。
//
// 另一个方向也有正控：state 时区 = 读节点 = 请求时区时，必须仍然读桶（用可识别的
// 大数 71 标记桶，而不是只断言数值相等）——否则「快路径被静默关闭」会表现为全绿。
//
// 时序由闸门控制：只在目标 SQL 送往数据库前暂停，不替换 SQL、不改结果。写入节点是
// 独立的子进程（`USAGE_CROSS_ZONE_WRITER=1`），因为 timezone.Init 是进程级全局状态，
// 同一进程里换不掉。

// TestUsageCrossZoneWriter 是子进程入口：以 Asia/Shanghai 重建并发布两张汇总表。
//
// 它跑的是正式实现（NewUsageKeyDailyRollupRepository / NewUsageKeyModelDailyRollupRepository），
// 不做任何手工写桶或手改 state —— 发布路径上的 timezone_name 必须由 publish 自己写成
// Asia/Shanghai，这正是被验证的那一段。
func TestUsageCrossZoneWriter(t *testing.T) {
	if os.Getenv("USAGE_CROSS_ZONE_WRITER") != "1" {
		t.Skip("child process only")
	}
	require.NoError(t, timezone.Init("Asia/Shanghai"))
	ctx := context.Background()
	if _, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(ctx, 1); err != nil {
		t.Fatalf("daily backfill: %v", err)
	}
	if _, err := NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(ctx, 1); err != nil {
		t.Fatalf("model backfill: %v", err)
	}
}

// runCrossZoneWriter 起子进程跑一次 Shanghai 节点的正式回填，并回读 state 时区。
//
// 回读是必需的：如果发布没有把 timezone_name 写成 Asia/Shanghai，那么「在途读错日」
// 这个反例根本不会被触发，测试会假绿。
func runCrossZoneWriter(t *testing.T, ctx context.Context) {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	w := exec.CommandContext(ctx, bin, "-test.run=^TestUsageCrossZoneWriter$", "-test.v")
	w.Env = append(os.Environ(), "USAGE_CROSS_ZONE_WRITER=1")
	out, err := w.CombinedOutput()
	require.NoError(t, err, "写入节点子进程失败：\n%s", out)

	for _, table := range []string{"usage_key_daily_state", "usage_key_model_daily_state"} {
		var zone string
		require.NoError(t, integrationDB.QueryRowContext(ctx,
			`SELECT timezone_name FROM `+table+` WHERE id = 1`).Scan(&zone))
		require.Equal(t, "Asia/Shanghai", zone,
			"%s 必须被发布节点写成 Asia/Shanghai（否则本用例测不到跨时区发布）", table)
	}
}

// crossZoneFixture 造一份「一个跨时区边界行 + 三天常规样本」的夹具，并以读节点
// （UTC）的口径回填发布，使 state.timezone_name = UTC。
func crossZoneFixture(t *testing.T) (fx *usageHTTPFixture, edge time.Time, edgeUTC, edgeOther string) {
	t.Helper()
	fx = newUsageHTTPFixture(t)
	today, _, _ := fx.seedRows(t)
	// 20:00 UTC 的行在 UTC 日历是 D 日，在 Asia/Shanghai 日历是 D+1 日 —— 两个
	// 日历的日键必然不同，这个用例才有区分力。
	edge = today.AddDate(0, 0, -4).Add(20 * time.Hour)
	seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID, edge,
		"edge", "edge", i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(100))
	fx.backfill(t, today, edge)

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	return fx, edge, edge.UTC().Format("2006-01-02"), edge.In(shanghai).Format("2006-01-02")
}

// fetchUsageDays 解析 /v1/usage 的 daily_usage 成 date → requests。
func fetchUsageDays(t *testing.T, url string) (usageDays, map[string]any) {
	t.Helper()
	days, body := fetchUsageBody(t, url)
	return days, body
}

// usageDays 是 daily_usage 的 date → requests。
type usageDays map[string]float64

// fetchUsageBody 同时返回 daily_usage 的 date→requests 与完整响应体。
func fetchUsageBody(t *testing.T, url string) (usageDays, map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	days := usageDays{}
	raw, ok := body["daily_usage"].([]any)
	require.True(t, ok, "响应必须含 daily_usage 数组")
	for _, item := range raw {
		row := item.(map[string]any)
		days[row["date"].(string)] = row["requests"].(float64)
	}
	return days, body
}

// rawDayCounts 按数据库会话日历（= 慢路径 date_trunc 口径）从 usage_logs 现算日键。
//
// 不拿 Go 算日期：测试进程的时区在子进程里会被改成 Asia/Shanghai，只有数据库侧
// 现算才能代表「慢路径与 raw 段」的真实口径。
func rawDayCounts(t *testing.T, apiKeyID int64, start, end time.Time) usageDays {
	t.Helper()
	rows, err := integrationDB.QueryContext(context.Background(), `
		SELECT to_char(date_trunc('day', created_at), 'YYYY-MM-DD'), COUNT(*)
		FROM usage_logs
		WHERE api_key_id = $1 AND created_at >= $2 AND created_at < $3
		GROUP BY 1`, apiKeyID, start, end)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := usageDays{}
	for rows.Next() {
		var day string
		var n int64
		require.NoError(t, rows.Scan(&day, &n))
		out[day] = float64(n)
	}
	require.NoError(t, rows.Err())
	return out
}

// gatedUsageServer 用注入闸门的仓储起一个只挂 /v1/usage 的服务。
//
// 闸门 match 指定要暂停的 SQL 常量；命中时关闭 ready 并等 release，期间不改变
// 任何 SQL 语义。
func gatedUsageServer(t *testing.T, fx *usageHTTPFixture, match string) (*httptest.Server, *reviewQueryGate) {
	t.Helper()
	g := &reviewQueryGate{integrationDB, match, make(chan struct{}), make(chan struct{})}
	svc := service.ProvideUsageService(
		NewUsageLogRepository(integrationEntClient, integrationDB), nil, integrationEntClient, nil, nil,
		newUsageKeyDailyRollupRepositoryWithSQL(g),
		newUsageKeyModelDailyRollupRepositoryWithSQL(g),
	)
	h := handler.NewGatewayHandler(nil, nil, nil, nil, nil, nil, nil, svc, nil, nil, nil, nil, nil, nil, nil)
	r := gin.New()
	r.GET("/v1/usage", func(c *gin.Context) {
		c.Set(string(mw.ContextKeyUser), mw.AuthSubject{UserID: fx.f.userID})
		c.Set(string(mw.ContextKeyAPIKey), &service.APIKey{
			ID: fx.f.apiKeyID, UserID: fx.f.userID, Quota: 1, Status: service.StatusAPIKeyActive,
		})
		h.Usage(c)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv, g
}

// waitGate 等闸门命中；超时说明被测 SQL 根本没走这条分支，用例不该静默通过。
func waitGate(t *testing.T, ctx context.Context, g *reviewQueryGate) {
	t.Helper()
	select {
	case <-g.ready:
	case <-ctx.Done():
		t.Fatalf("闸门未命中：%q", g.query)
	}
}

type usageResult struct {
	days  usageDays
	usage map[string]any
	err   error
}

// TestUsageRollupCrossZonePublishDaily 锁定 keyDailyPointsSQL 的三时区判据。
func TestUsageRollupCrossZonePublishDaily(t *testing.T) {
	fx, edge, edgeUTC, edgeOther := crossZoneFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 关汇总的原查询基线：慢路径按数据库会话日历（UTC）归日。
	fx.toggle(false)
	raw, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	fx.toggle(true)
	require.Equal(t, float64(1), raw[edgeUTC], "原查询必须把边界行归到 UTC 日历那一天")
	require.NotContains(t, raw, edgeOther, "原查询不得出现 Shanghai 日历的次日")

	// 独立现算一遍：证明 raw 侧确实来自 usage_logs 而不是某个被缓存的快照。
	now := time.Now()
	direct := rawDayCounts(t, fx.f.apiKeyID, now.AddDate(0, 0, -7), now.AddDate(0, 0, 1))
	require.Equal(t, float64(1), direct[edgeUTC], "usage_logs 现算必须与慢路径同口径")
	require.NotContains(t, direct, edgeOther)

	// 发布前的新请求：state 仍是 UTC，快路径能读桶（与 raw 相同）。
	before, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	require.Equal(t, raw, before)

	srv, g := gatedUsageServer(t, fx, keyDailyPointsSQL)
	done := make(chan usageResult, 1)
	go func() {
		days, usage := fetchUsageBody(t, srv.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
		done <- usageResult{days: days, usage: usage}
	}()
	waitGate(t, ctx, g)

	// 在途请求停在日点 SQL 前，另一个节点以 Asia/Shanghai 回填并发布。
	runCrossZoneWriter(t, ctx)

	// 发布后的新请求：同样必须回落 raw（state 时区已不是读节点的 UTC）。
	fresh, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	require.Equal(t, raw, fresh, "发布后的新请求必须与原查询一致")

	close(g.release)
	res := <-done
	require.NoError(t, res.err)
	t.Logf("edge_utc=%s utc_day=%s shanghai_day=%s raw=%v before=%v fresh=%v in_flight=%v",
		edge.UTC(), edgeUTC, edgeOther, raw, before, fresh, res.days)
	require.Equal(t, raw, res.days,
		"跨时区发布后的在途请求必须回落 raw：桶的日键与读节点日历不同，不能读")
	require.NotContains(t, res.days, edgeOther,
		"在途请求不得把 UTC 日历的用量记到 Shanghai 日历的次日")
}

// TestUsageRollupCrossZonePublishModel 锁定 keyModelPointsSQL 的同构判据。
//
// 窗口取「边界行所在 UTC 日历日的整天」：这一天在 UTC 日历下有一行（11-29 20:00），
// 而在 Shanghai 日历下这一行属于 11-30。发布成 Shanghai 桶之后，若快照仍认为桶可用，
// rollup 段会按 UTC 日键 [11-29, 11-30) 去取一个根本不存在于该键上的桶 —— 这一天
// 两边都不覆盖，model_stats 直接丢掉这个模型。回落 raw 才得到 1 次。
func TestUsageRollupCrossZonePublishModel(t *testing.T) {
	fx, edge, edgeUTC, _ := crossZoneFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// 窗口 = edge 所在 UTC 日的整天，经 HTTP 的 start_date / end_date 表达。
	window := "start_date=" + edgeUTC + "&end_date=" + edgeUTC

	fetchModels := func(t *testing.T, url string) map[string]any {
		t.Helper()
		resp, err := http.Get(url)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	fx.toggle(false)
	raw := fetchModels(t, fx.server.URL+"/v1/usage?days=1&"+window+"&timezone=Asia%2FShanghai")
	fx.toggle(true)
	require.Contains(t, mustJSON(t, raw["model_stats"]), "edge",
		"原查询必须在这个 UTC 日窗口里看到 boundary 模型，否则用例没有前提")

	srv, g := gatedUsageServer(t, fx, keyModelPointsSQL)
	done := make(chan map[string]any, 1)
	go func() {
		done <- fetchModels(t, srv.URL+"/v1/usage?days=1&"+window+"&timezone=Asia%2FShanghai")
	}()
	waitGate(t, ctx, g)
	runCrossZoneWriter(t, ctx)
	close(g.release)
	got := <-done

	t.Logf("raw model_stats=%s", mustJSON(t, raw["model_stats"]))
	t.Logf("in_flight model_stats=%s", mustJSON(t, got["model_stats"]))
	require.JSONEq(t, mustJSON(t, raw["model_stats"]), mustJSON(t, got["model_stats"]),
		"跨时区发布后的在途请求，model_stats 必须与原查询逐字段相同")
	require.Equal(t, edge.UTC().Format("2006-01-02"), edgeUTC)
}

// TestUsageRollupCrossZonePublishTotals 锁定 keyDailyTotalsSQL 的同构判据。
//
// 窗口取「边界行所在 UTC 日历日的整天」[11-29, 11-30)。发布成 Shanghai 桶之后，
// 该行落在 day=11-30 的桶里，而 11-30 已经不在 [lo, hi) 内；raw 段又从 hi=11-30
// 开始 —— 这一天两边都不覆盖，合计从 1 掉到 0。回落 raw 才得到 1。
func TestUsageRollupCrossZonePublishTotals(t *testing.T) {
	fx, edge, _, _ := crossZoneFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 窗口 = 边界行所在 UTC 日历日的整天。测试进程与 DB 会话都是 UTC
	// （TestMain 的 timezone.Init("UTC") + DSN 的 TimeZone=UTC），所以这里算出的
	// 日界与慢路径 `date_trunc('day', created_at)` 同源。
	start := service.GroupUsageTodayStart(edge)
	end := service.GroupUsageTodayStart(edge.Add(24 * time.Hour))

	// 原查询口径的合计直接由 usage_logs 现算（按数据库会话日历聚合，与慢路径同源）。
	rawTotals := func(t *testing.T) service.UsageKeyDailyPoint {
		t.Helper()
		var p service.UsageKeyDailyPoint
		require.NoError(t, integrationDB.QueryRowContext(ctx, `
			SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
			       COALESCE(SUM(total_cost),0), COALESCE(SUM(actual_cost),0)
			FROM usage_logs
			WHERE api_key_id = $1 AND created_at >= $2 AND created_at < $3`,
			fx.f.apiKeyID, start, end).Scan(
			&p.Requests, &p.InputTokens, &p.OutputTokens,
			&p.CacheCreationTokens, &p.CacheReadTokens, &p.TotalCost, &p.ActualCost))
		return p
	}
	want := rawTotals(t)
	require.EqualValues(t, 1, want.Requests, "这个 UTC 日窗口必须正好覆盖边界行，否则用例没有前提")

	g := &reviewQueryGate{integrationDB, keyDailyTotalsSQL, make(chan struct{}), make(chan struct{})}
	repo := newUsageKeyDailyRollupRepositoryWithSQL(g)
	done := make(chan map[int64]service.UsageKeyDailyPoint, 1)
	errCh := make(chan error, 1)
	go func() {
		got, err := repo.TotalsForKeys(ctx, []int64{fx.f.apiKeyID}, start, end, time.Now(), "Asia/Shanghai")
		if err != nil {
			errCh <- err
			return
		}
		done <- got
	}()
	waitGate(t, ctx, g)
	runCrossZoneWriter(t, ctx)
	close(g.release)

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case got := <-done:
		row := got[fx.f.apiKeyID]
		t.Logf("totals fast=%+v raw=%+v", row, want)
		require.Equal(t, want.Requests, row.Requests, "在途合计必须与原查询一致")
		require.InDelta(t, want.TotalCost, row.TotalCost, 1e-9, "在途费用必须与原查询一致")
		require.InDelta(t, want.ActualCost, row.ActualCost, 1e-9)
		require.Equal(t, want.InputTokens, row.InputTokens)
		require.Equal(t, want.OutputTokens, row.OutputTokens)
	}
}

// TestUsageRollupThreeWayTimezoneEqualityReadsBuckets 是正控。
//
// state 时区 = 读节点分日时区 = 请求时区（三者都是 UTC）时，桶必须仍然参与。
// 用「把昨天的日桶标成 71 次」来证明来源：读到 71 说明走的是桶，读到 1 说明
// 快路径被静默关闭 —— 后者会让所有「快慢相等」的断言都变成假绿。
func TestUsageRollupThreeWayTimezoneEqualityReadsBuckets(t *testing.T) {
	fx, a := matrixFixture(t)
	require.Equal(t, "UTC", a.tz, "本用例以 UTC 作为读节点与桶时区")
	yesterdayDay := localDayString(t, a.yesterday)

	res, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_daily SET requests = 71 WHERE api_key_id = $1 AND day = $2::date`,
		fx.f.apiKeyID, yesterdayDay)
	require.NoError(t, err)
	affected, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected, "必须命中一个日桶，否则测不到来源")

	var stateZone string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT timezone_name FROM usage_key_daily_state WHERE id = 1`).Scan(&stateZone))
	require.Equal(t, a.tz, stateZone, "state 时区必须与读节点一致")

	fx.toggle(true)
	days, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7")
	require.Equal(t, float64(71), days[yesterdayDay],
		"三者时区相同时必须读到桶（71），读不到说明快路径被静默关闭")
}
