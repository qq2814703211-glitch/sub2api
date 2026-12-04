//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 本文件固化复审第七轮的两条反例。两条都是「快路径与原查询不再逐字段相同」，
// 不是性能问题，所以断言一律写成「快侧 == 关汇总侧」，并额外断言能区分来源
// （桶里放一个可识别的大数，raw 只有一个 1）。
//
// 与 review_r6_edges_test.go 的关系：那份是复核者提供的原始复现，本文件是把它
// 变成分支自己的回归资产 —— 复核者的文件不进树（下轮会被换掉），这份进树。

// TestUsageRollupLifetimeCoversClockSkewCrossingMidnight 锁定「累计段 raw 上界」
// 这条反例。
//
// 缺陷形态：raw_to 取「今天本地日 + 1 天零点」。读时钟 23:59:50、一条已提交行的
// created_at 比读时钟快 20 秒落到次日 00:00:10，就越过这个上界。原查询
// （totalStatsQuery）只按 api_key_id 过滤、没有时间上界，所以那条行必须计入。
// 结果：累计 7 次 / 8.75 对原查询 8 次 / 10，且只要快时钟跨午夜就是整天漏一条。
//
// 修复：usable 时 raw_to 恒为 TIMESTAMPTZ 'infinity'。
func TestUsageRollupLifetimeCoversClockSkewCrossingMidnight(t *testing.T) {
	fx, a := matrixFixture(t)
	ctx := context.Background()
	midnight := a.today.AddDate(0, 0, 1)
	readerClock := midnight.Add(-10 * time.Second)
	repo := NewUsageKeyDailyRollupRepository(integrationDB)

	check := func(t *testing.T) {
		t.Helper()
		fx.toggle(true)
		p, ok, err := repo.LifetimeTotals(ctx, fx.f.apiKeyID, readerClock, readerClock)
		require.NoError(t, err)
		require.True(t, ok)

		var wantRequests int64
		var wantCost float64
		require.NoError(t, integrationDB.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(SUM(total_cost), 0) FROM usage_logs WHERE api_key_id = $1`,
			fx.f.apiKeyID).Scan(&wantRequests, &wantCost))
		t.Logf("readerClock=%s fast=%d/%.2f raw=%d/%.2f",
			readerClock, p.Requests, p.TotalCost, wantRequests, wantCost)
		require.Equal(t, wantRequests, p.Requests, "累计次数必须覆盖全部已提交行")
		require.InDelta(t, wantCost, p.TotalCost, 1e-9, "累计费用必须覆盖全部已提交行")
	}

	t.Run("before_skewed_row", func(t *testing.T) { check(t) })

	// 这一行在读时钟之后 20 秒，但 created_at 落在次日 00:00:10。
	seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID,
		readerClock.Add(20*time.Second), "skew", "skew",
		i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(200))

	t.Run("skewed_row_crosses_midnight", func(t *testing.T) { check(t) })

	// 同一已提交行经完整 HTTP 也必须一致：这条覆盖 /v1/usage 的 usage.total。
	t.Run("http_usage_total", func(t *testing.T) {
		fx.toggle(true)
		fast, _ := fx.fetch(t, "fast")
		fx.toggle(false)
		raw, _ := fx.fetch(t, "raw")
		fastTotal := fast["usage"].(map[string]any)["total"]
		rawTotal := raw["usage"].(map[string]any)["total"]
		t.Logf("HTTP fast=%v raw=%v", fastTotal, rawTotal)
		require.Equal(t, rawTotal, fastTotal)
		require.Positive(t, fastTotal.(map[string]any)["requests"], "累计不能为空")
	})
}

// TestUsageRollupRequestTimezoneSelectsBuckets 锁定「请求时区没传进仓储」这条反例。
//
// 缺陷形态：DailyPoints 把全局配置时区同时当「请求分日口径」和「usable 判据」，
// 于是带 timezone 参数的请求既没回落 raw，分日口径也按全局时区算。为观测来源，
// 这里把一个已闭合的 UTC 日桶改成 71 次，而该日原始只有 1 条。
//
// 期望：
//   - timezone=UTC（名字与桶时区相同）→ 能读到桶，71。
//   - timezone=Etc/GMT+8（名字不同，即使当前偏移相同）→ 整窗 raw，1。
//
// 另一个方向也要断言：不带 timezone 参数的普通请求必须仍能读到桶 —— 否则快路径
// 会静默关闭而表面无错。
func TestUsageRollupRequestTimezoneSelectsBuckets(t *testing.T) {
	fx, a := matrixFixture(t)
	require.Equal(t, "UTC", a.tz, "本用例以 UTC 作为桶时区")
	yesterdayBucketDay := localDayString(t, a.yesterday)

	res, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_daily SET requests = 71 WHERE api_key_id = $1 AND day = $2::date`,
		fx.f.apiKeyID, yesterdayBucketDay)
	require.NoError(t, err)
	affected, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected, "必须命中一个日桶，否则本用例测不到来源")

	dailyRequests := func(t *testing.T, query string, on bool) float64 {
		t.Helper()
		fx.toggle(on)
		resp, err := http.Get(fx.server.URL + "/v1/usage?days=7&" + query)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var obj struct {
			Points []struct {
				Date     string  `json:"date"`
				Requests float64 `json:"requests"`
			} `json:"daily_usage"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&obj))
		for _, p := range obj.Points {
			if p.Date == yesterdayBucketDay {
				return p.Requests
			}
		}
		t.Fatalf("昨日日点缺失：query=%q", query)
		return 0
	}

	for _, tc := range []struct {
		name  string
		query string
		want  float64
	}{
		// 名字与桶时区相同 → 允许读桶，看到被标记的 71。
		{"same_timezone_reads_bucket", "timezone=UTC", 71},
		// 名字不同 → 整窗 raw，看到真实 1。
		{"different_timezone_falls_back_to_raw", "timezone=Etc%2FGMT%2B8", 1},
		// 不带参数 → 解析结果就是服务端配置时区（UTC），必须仍能读桶。
		// 这一条是「快路径没有被静默关闭」的正控。
		{"absent_timezone_reads_bucket", "", 71},
	} {
		t.Run(tc.name, func(t *testing.T) {
			on := dailyRequests(t, tc.query, true)
			off := dailyRequests(t, tc.query, false)
			t.Logf("query=%q yesterday requests: on=%.0f off=%.0f", tc.query, on, off)
			require.EqualValues(t, 1, off, "关汇总侧必须是原始 1 次")
			require.Equal(t, tc.want, on, "快侧来源与时区判据")
		})
	}
}

// TestUsageRollupModelPointsHonoursRequestTimezone 证明 model 维度共用同一条判据。
//
// 缺陷形态与上面完全相同，只是读的是 usage_key_model_daily。若不一起改，异时区
// 请求的 model_stats 仍会读到桶（分日错、来源错），而 daily_usage 已经回落 raw，
// 同一份响应里两个字段来自不同来源。
func TestUsageRollupModelPointsHonoursRequestTimezone(t *testing.T) {
	fx, a := matrixFixture(t)
	require.Equal(t, "UTC", a.tz)
	yesterdayDay := localDayString(t, a.yesterday)

	// 标记昨日的 model 桶：只改这一 key 的一次性桶。
	res, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_model_daily SET requests = 71
		 WHERE api_key_id = $1 AND day = $2::date`, fx.f.apiKeyID, yesterdayDay)
	require.NoError(t, err)
	affected, err := res.RowsAffected()
	require.NoError(t, err)
	require.Positive(t, affected, "必须命中至少一个 model 日桶")

	repo := NewUsageKeyModelDailyRollupRepository(integrationDB)
	now := time.Now()
	start, end := a.oldest, a.today

	requestsFor := func(t *testing.T, tz string) float64 {
		t.Helper()
		fx.toggle(true)
		points, err := repo.ModelPoints(context.Background(), fx.f.apiKeyID, start, end, now, tz)
		require.NoError(t, err)
		fx.toggle(false)
		var total float64
		for _, p := range points {
			total += float64(p.Requests)
		}
		return total
	}

	sameZone := requestsFor(t, "UTC")
	otherZone := requestsFor(t, "Etc/GMT+8")
	t.Logf("model requests: same-zone=%.0f other-zone=%.0f", sameZone, otherZone)
	require.Greater(t, sameZone, otherZone, "同名时区应能读到被标记的桶，异时区必须回落 raw")
}
