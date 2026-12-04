//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 本文件把「一个日桶什么时候可以参与」写成判据矩阵。
//
// 背景：前五轮整改都是逐个反例打补丁，于是同一类边界缺陷分五轮才出全。这一轮
// 先把规则写死，再用矩阵一次性覆盖：
//
//	一个日桶要参与，必须同时满足四条：
//	  1. 请求时区 == 桶时区（usage_key_daily_state.timezone_name）
//	  2. 该本地日被窗口**完整覆盖**（day >= ceil(起点本地日) 且 day < floor(终点本地日)）
//	  3. day < closed_before（已发布）
//	  4. day >= retained_from 的本地日（那些天的 raw 还在）
//
// 任何一条不满足，那一天必须按**原始时间戳**从 usage_logs 读。头尾的零散区间就是
// 这么来的，不是「有交集就用桶」。累计段（LifetimeTotals）另有一条：上界封顶在
// 「今天」，raw 段没有时间上界（与原查询 totalStatsQuery 的全历史谓词一致）。
//
// 矩阵维度：
//
//	窗口形状：整日对齐 / 起点半日 / 终点半日 / 跨多日且两端半日 / 五分钟窗口
//	请求时区：桶时区 / 不同时区
//	closed_before：昨天（落后） / 今天（正常） / 明天（超前）
//	retained_from：早于全部 / 落在窗口内
//
// 每格断言「快路径（桶参与） == 慢路径（全 raw）」逐字段相同。

// rollupMatrixCase 是一格矩阵。
type rollupMatrixCase struct {
	name string
	// start/end 由 fixture 的相对锚点算出来，避免写死日期。
	start, end func(anchor matrixAnchor) time.Time
	// timezone 覆盖请求时区；空串表示桶时区。
	timezone string
	// watermarkAhead / watermarkBehind 调整 closed_before。
	watermarkAhead  int
	watermarkBehind int
	// retainWithin 把 retained_from 推进到窗口中间那一天。
	retainWithin bool
	// skipDaily / skipTotals 跳过不适用的部分（五分钟窗口没有日分组）。
	skipDaily, skipTotals, skipModels bool
}

type matrixAnchor struct {
	today, yesterday, oldest time.Time
	tz                       string
}

// matrixFixture 造一份三天数据并回填两张汇总表。
func matrixFixture(t *testing.T) (*usageHTTPFixture, matrixAnchor) {
	t.Helper()
	fx := newUsageHTTPFixture(t)
	today, yesterday, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)
	return fx, matrixAnchor{today: today, yesterday: yesterday, oldest: oldest, tz: tzNameForTests()}
}

// applyMatrixState 按格设置水位 / 保留期，返回恢复函数。
//
// 用相对日期而不是字面量：测试时区由 TestMain 决定，写死会让用例在别的时区下
// 退化成空操作而假绿。
func applyMatrixState(t *testing.T, a matrixAnchor, c rollupMatrixCase) {
	t.Helper()
	if c.watermarkAhead != 0 || c.watermarkBehind != 0 {
		day := a.today.AddDate(0, 0, c.watermarkAhead-c.watermarkBehind)
		require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
			UPDATE usage_key_daily_state SET closed_before = $1::date WHERE id = 1
			RETURNING closed_before::text`, localDayString(t, day)).Scan(new(string)))
		_, err := integrationDB.ExecContext(context.Background(),
			`UPDATE usage_key_model_daily_state SET closed_before = $1::date WHERE id = 1`,
			localDayString(t, day))
		require.NoError(t, err)
	}
	if c.retainWithin {
		// 保留期推进到「昨天」：昨天的 raw 已被清理，桶必须让位给 raw。
		_, err := integrationDB.ExecContext(context.Background(), `
			UPDATE usage_key_daily_state SET retained_from = $1 WHERE id = 1`, a.yesterday)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(), `
			UPDATE usage_key_model_daily_state SET retained_from = $1 WHERE id = 1`, a.yesterday)
		require.NoError(t, err)
	}
}

func resetMatrixState(t *testing.T, a matrixAnchor) {
	t.Helper()
	_, err := integrationDB.ExecContext(context.Background(), `
		UPDATE usage_key_daily_state
		SET closed_before = $1::date, retained_from = TIMESTAMPTZ '1970-01-01 00:00:00+00'
		WHERE id = 1`, localDayString(t, a.today))
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(context.Background(), `
		UPDATE usage_key_model_daily_state
		SET closed_before = $1::date, retained_from = TIMESTAMPTZ '1970-01-01 00:00:00+00'
		WHERE id = 1`, localDayString(t, a.today))
	require.NoError(t, err)
}

// fetchWindow 取一次 /v1/usage，用显式 start/end 与 timezone 覆盖默认窗口。
//
// handler 的 /v1/usage 只认 days + timezone（daily_usage 窗口）与 start_date /
// end_date（model_stats 窗口）。为了让「起点半日 / 终点半日」这类窗口能端到端
// 验证，这里直接调服务层方法 —— 它才是桶参与判据的落点，而 handler 只是把
// 窗口算成日界。
func fetchWindow(t *testing.T, fx *usageHTTPFixture, window func(now time.Time) (time.Time, time.Time), enabled bool) windowResult {
	t.Helper()
	fx.toggle(enabled)
	ctx := context.Background()
	now := time.Now()
	start, end := window(now)
	out := windowResult{}
	var err error
	out.Points, err = fx.svc.GetAPIKeyDailyUsage(ctx, fx.f.userID, fx.f.apiKeyID, start, end)
	require.NoError(t, err, "DailyPoints")
	out.Totals, err = NewUsageKeyDailyRollupRepository(integrationDB).
		TotalsForKeys(ctx, []int64{fx.f.apiKeyID}, start, end, now)
	require.NoError(t, err, "TotalsForKeys")
	out.Models, err = fx.svc.GetAPIKeyModelStats(ctx, fx.f.apiKeyID, start, end)
	require.NoError(t, err, "ModelPoints")
	return out
}

type windowResult struct {
	Points any
	Totals map[int64]service.UsageKeyDailyPoint
	Models any
}

// snapshot 把结果序列化成可比的文本。
func (r windowResult) snapshot(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(struct {
		Points any                                  `json:"points"`
		Totals map[int64]service.UsageKeyDailyPoint `json:"totals"`
		Models any                                  `json:"models"`
	}{r.Points, r.Totals, r.Models})
	require.NoError(t, err)
	return string(b)
}

// dayStart 返回某时刻所在本地日的零点（UTC 表示）。
func dayStart(at time.Time, tz string) time.Time {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	y, m, d := at.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// TestUsageRollupBucketEligibilityMatrix 是判据矩阵的主体。
func TestUsageRollupBucketEligibilityMatrix(t *testing.T) {
	cases := []rollupMatrixCase{
		{
			name:  "整日对齐窗口",
			start: func(a matrixAnchor) time.Time { return a.oldest },
			end:   func(a matrixAnchor) time.Time { return a.today },
		},
		{
			name:  "起点半日",
			start: func(a matrixAnchor) time.Time { return a.oldest.Add(13*time.Hour + 47*time.Minute) },
			end:   func(a matrixAnchor) time.Time { return a.today },
		},
		{
			name:  "终点半日",
			start: func(a matrixAnchor) time.Time { return a.oldest },
			end:   func(a matrixAnchor) time.Time { return a.yesterday.Add(30 * time.Minute) },
		},
		{
			name:  "两端半日",
			start: func(a matrixAnchor) time.Time { return a.oldest.Add(13 * time.Hour) },
			end:   func(a matrixAnchor) time.Time { return a.yesterday.Add(30 * time.Minute) },
		},
		{
			name:  "五分钟窗口",
			start: func(a matrixAnchor) time.Time { return a.today.Add(2 * time.Hour) },
			end:   func(a matrixAnchor) time.Time { return a.today.Add(2*time.Hour + 5*time.Minute) },
		},
		{
			name:            "水位落后一天",
			start:           func(a matrixAnchor) time.Time { return a.oldest },
			end:             func(a matrixAnchor) time.Time { return a.today },
			watermarkBehind: 1,
		},
		{
			name:           "水位超前一天",
			start:          func(a matrixAnchor) time.Time { return a.oldest },
			end:            func(a matrixAnchor) time.Time { return a.today },
			watermarkAhead: 1,
		},
		{
			name:         "保留期落在窗口内",
			start:        func(a matrixAnchor) time.Time { return a.oldest },
			end:          func(a matrixAnchor) time.Time { return a.today },
			retainWithin: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			fx, a := matrixFixture(t)
			applyMatrixState(t, a, c)
			t.Cleanup(func() { resetMatrixState(t, a) })

			window := func(now time.Time) (time.Time, time.Time) { return c.start(a), c.end(a) }
			fast := fetchWindow(t, fx, window, true)
			raw := fetchWindow(t, fx, window, false)
			fx.toggle(true)

			require.JSONEq(t, raw.snapshot(t), fast.snapshot(t),
				"判据不满足的日子必须按原始时间戳读，快/慢两侧逐字段相同")
		})
	}
}

// TestUsageRollupRequestTimezoneDiffersFromBucket 锁死判据 1。
//
// 请求 timezone 与桶时区不同：窗口边界按请求时区算，桶按桶时区存，两边对不上。
// 整段不得用桶 —— 必须与请求时区下的 raw 完全一致（复审反例：首日 2 次 / 2.5）。
func TestUsageRollupRequestTimezoneDiffersFromBucket(t *testing.T) {
	fx, a := matrixFixture(t)
	loc, err := time.LoadLocation("Etc/GMT+8")
	require.NoError(t, err)
	y, m, d := time.Now().In(loc).Date()
	windowStart := time.Date(y, m, d, 0, 0, 0, 0, loc).AddDate(0, 0, -2)
	// 窗口起点前后各一分钟各一条：只有按原始时间戳才能只算窗口内那条。
	for _, at := range []time.Time{windowStart.Add(-time.Minute), windowStart.Add(time.Minute)} {
		seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID, at,
			"boundary", "boundary", i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(200))
	}
	x, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	require.Positive(t, x)
	x, err = NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	require.Positive(t, x)

	window := func(time.Time) (time.Time, time.Time) {
		return windowStart, a.today.AddDate(0, 0, 1)
	}
	fast := fetchWindow(t, fx, window, true)
	raw := fetchWindow(t, fx, window, false)
	fx.toggle(true)

	// 窗口起点那一分钟之内只有一条；若桶参与，会把窗口外那条也算进首日。
	require.JSONEq(t, raw.snapshot(t), fast.snapshot(t),
		"请求时区与桶时区不同时整段必须回落 raw")
}

// TestUsageRollupLifetimeTotalsCoversCommittedRows 锁死累计段的两个口径。
//
//   - 上界封顶在「今天」：水位超前时今天仍然由 raw 回答，不能出现空洞；
//   - raw 段没有时间上界：created_at 比应用时间快几十秒的已提交行也要计入。
func TestUsageRollupLifetimeTotalsCoversCommittedRows(t *testing.T) {
	fx, a := matrixFixture(t)

	// 一条已提交、但 created_at 比应用时间快 20 秒的用量。
	seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID,
		time.Now().Add(20*time.Second), "clock", "clock",
		i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(200))

	for _, ahead := range []bool{false, true} {
		ahead := ahead
		t.Run(map[bool]string{false: "正常水位", true: "水位超前"}[ahead], func(t *testing.T) {
			resetMatrixState(t, a)
			if ahead {
				require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
					UPDATE usage_key_daily_state SET closed_before = (closed_before + 1)::text::date
					WHERE id = 1 RETURNING closed_before::text`).Scan(new(string)))
			}
			t.Cleanup(func() { resetMatrixState(t, a) })

			fast, ok := readDashboardStats(t, fx, true)
			require.True(t, ok, "快路径必须能回答")
			raw, ok := readDashboardStats(t, fx, false)
			require.True(t, ok)

			require.Equal(t, raw, fast, "累计段必须与原查询逐字段相同：上界封顶今天、raw 段无时间上界")
		})
	}
}

// readDashboardStats 取一次累计算法路径的完整结构并转成可比的 map。
func readDashboardStats(t *testing.T, fx *usageHTTPFixture, rollup bool) (map[string]any, bool) {
	t.Helper()
	fx.toggle(rollup)
	stats, err := fx.svc.GetAPIKeyDashboardStats(context.Background(), fx.f.apiKeyID)
	if err != nil || stats == nil {
		return nil, false
	}
	b, err := json.Marshal(stats)
	require.NoError(t, err, "结构必须能序列化成 JSON")
	var out map[string]any
	require.NoError(t, json.Unmarshal(b, &out))
	return out, true
}

// TestUsageRollupHalfDayWindowExactCoverage 是「完整覆盖」判据的二值化断言。
//
// 闭合日 [00:00, 00:30) 里唯一一条用量在 01:00：桶按整日存，取桶就会把 01:00
// 那条算进来；只有按原始时间戳读才返回空数组。
func TestUsageRollupHalfDayWindowExactCoverage(t *testing.T) {
	fx, a := matrixFixture(t)
	// seedRows 把昨天的样本放在昨天 00:00 之后一小时，正好落在 [00:00,00:30) 之外。
	window := func(time.Time) (time.Time, time.Time) {
		return a.yesterday, a.yesterday.Add(30 * time.Minute)
	}
	fast := fetchWindow(t, fx, window, true)
	raw := fetchWindow(t, fx, window, false)
	fx.toggle(true)
	require.JSONEq(t, raw.snapshot(t), fast.snapshot(t))
	require.Empty(t, fast.Points, "[00:00,00:30) 里没有用量，必须返回空数组")
}

// TestUsageRollupStaleTodayBucketNeverServed 锁死判据 3 的封顶部分。
//
// 今天的桶永远不是终值：Sync 只发布 day < closed_before，而 closed_before 自己
// 也被夹在今天。但运维/回填/历史缺陷都可能留下一个**今天的桶**，且它的内容一定
// 落后于仍在写入的 usage_logs。上界若不封顶在今天，这个陈旧桶就会被当成终值读
// 出来，而今天真正的新增行既不在桶里（桶是旧快照）也不在 raw 段里（raw 段从桶
// 结束处开始）—— 表现为今天的用量凭空消失。
//
// 断言：故意写一个「只含 1 次请求」的今天桶，两侧仍必须逐字段相同（今天的 5 条
// 全部由 raw 回答）。
func TestUsageRollupStaleTodayBucketNeverServed(t *testing.T) {
	fx, a := matrixFixture(t)
	t.Cleanup(func() { resetMatrixState(t, a) })

	// 水位推到明天，并塞一个陈旧的今天桶（模拟回填把水位写过头的历史状态）。
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		UPDATE usage_key_daily_state SET closed_before = ($1::date + 1)
		WHERE id = 1 RETURNING closed_before::text`, localDayString(t, a.today)).Scan(new(string)))
	_, err := integrationDB.ExecContext(context.Background(), `
		UPDATE usage_key_model_daily_state SET closed_before = ($1::date + 1) WHERE id = 1`,
		localDayString(t, a.today))
	require.NoError(t, err)

	for _, table := range []string{"usage_key_daily", "usage_key_model_daily"} {
		var stmt string
		if table == "usage_key_daily" {
			stmt = `INSERT INTO usage_key_daily (api_key_id, day, requests, duration_counts_computed)
			        VALUES ($1, $2::date, 1, TRUE)
			        ON CONFLICT (api_key_id, day) DO UPDATE SET requests = 1`
		} else {
			stmt = `INSERT INTO usage_key_model_daily (api_key_id, day, model, requests)
			        VALUES ($1, $2::date, 'stale', 1)
			        ON CONFLICT (api_key_id, day, model) DO UPDATE SET requests = 1`
		}
		_, err := integrationDB.ExecContext(context.Background(), stmt,
			fx.f.apiKeyID, localDayString(t, a.today))
		require.NoError(t, err)
	}

	window := func(time.Time) (time.Time, time.Time) { return a.oldest, a.today.AddDate(0, 0, 1) }
	fast := fetchWindow(t, fx, window, true)
	raw := fetchWindow(t, fx, window, false)
	fx.toggle(true)

	require.JSONEq(t, raw.snapshot(t), fast.snapshot(t),
		"今天的桶不是终值，上界封顶在今天之后必须整段由 raw 回答")
}

// TestUsageRollupHandlerWindowMatchesRaw 是端到端的整请求断言：handler 自己算
// 窗口（days + timezone），两侧完整响应体逐字节相同。
func TestUsageRollupHandlerWindowMatchesRaw(t *testing.T) {
	fx, a := matrixFixture(t)
	t.Cleanup(func() { resetMatrixState(t, a) })
	for _, tz := range []string{"UTC", "Etc%2FGMT%2B8", "Asia%2FShanghai"} {
		tz := tz
		t.Run(tz, func(t *testing.T) {
			fetch := func(enabled bool) []byte {
				fx.toggle(enabled)
				res, err := http.Get(fx.server.URL + "/v1/usage?days=3&timezone=" + tz)
				require.NoError(t, err)
				defer func() { _ = res.Body.Close() }()
				require.Equal(t, http.StatusOK, res.StatusCode)
				var v map[string]any
				require.NoError(t, json.NewDecoder(res.Body).Decode(&v))
				b, err := json.Marshal(v)
				require.NoError(t, err)
				return b
			}
			fast := fetch(true)
			raw := fetch(false)
			fx.toggle(true)
			require.JSONEq(t, string(raw), string(fast),
				"时区 %s：完整响应必须逐字段相同（窗口结束在今天零点之后也算含今天）", tz)
		})
	}
}
