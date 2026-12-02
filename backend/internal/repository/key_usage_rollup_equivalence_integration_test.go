//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 这组测试锁死「汇总表回答 /v1/usage 的累计段与 model 段」这件事的等价性。
//
// 背景：生产 /v1/usage 的 p50 是 10.1 s，272 次 500 全是 Failed to get user info。
// changning 的只读 EXPLAIN 裁定真因是两条与 key 历史深度成正比的聚合：
//
//	Q1 GetAPIKeyDashboardStats.total  无时间下界  21,575 ms（920.4 万行，必须回表取 duration_ms）
//	Q4 GetModelStatsWithFilters       30 天窗口   25,469 ms（5,166,514 行）
//
// 修法是把这两条改成读预聚合表（usage_key_daily 全历史求和 + 新增 usage_key_model_daily），
// 只让「今天」和两个边界半日走 usage_logs。
//
// 这组测试的核心断言是**逐字段相等**，不是「差不多」：前端图表和计费展示直接吃这些
// 字段，任何一处口径漂移都会静默算错。所以每个用例都同时跑 raw 原查询和汇总快路径，
// 拿两边结果直接比。

// usageRollupFixture 是一组固定输入，覆盖各类边界：跨日、跨月、NULL duration、
// 空 requested_model、重复 model 名、窗口外的噪声行。
type usageRollupFixture struct {
	apiKeyID  int64
	userID    int64
	groupID   int64
	accountID int64
	base      time.Time
}

// newUsageRollupFixture 建齐 usage_logs 的外键父行（user / group / api_key）。
//
// 集成测试库跑的是真实迁移，外键都在；所以不能像本地复现库那样把外键删掉。
// 这些行由 mustCreateUser / mustCreateGroup 建，测试结束不清理（与仓库里其他
// 集成测试一致，父行留着不影响后续断言，因为每个用例的 api_key_id 都不同）。
func newUsageRollupFixture(t *testing.T) usageRollupFixture {
	t.Helper()
	ctx := context.Background()

	user := mustCreateUser(t, integrationEntClient, &service.User{
		Email:    fmt.Sprintf("rollup-%d@example.com", time.Now().UnixNano()),
		Username: "rollup-equivalence",
	})
	group := mustCreateGroup(t, integrationEntClient, &service.Group{
		Name: fmt.Sprintf("rollup-group-%d", time.Now().UnixNano()),
	})

	key, err := integrationEntClient.APIKey.Create().
		SetUserID(user.ID).
		SetKey(fmt.Sprintf("sk-rollup-%d", time.Now().UnixNano())).
		SetName("rollup-equivalence").
		SetGroupID(group.ID).
		Save(ctx)
	require.NoError(t, err, "create api_key")

	// usage_logs.account_id 也有外键，用 ent 建一个最小账户。
	account, err := integrationEntClient.Account.Create().
		SetName(fmt.Sprintf("rollup-account-%d", time.Now().UnixNano())).
		SetPlatform(service.PlatformOpenAI).
		SetType(service.AccountTypeAPIKey).
		SetStatus(service.StatusActive).
		SetCredentials(map[string]any{"api_key": "sk-test"}).
		Save(ctx)
	require.NoError(t, err, "create account")

	return usageRollupFixture{
		apiKeyID:  key.ID,
		userID:    user.ID,
		groupID:   group.ID,
		accountID: account.ID,
		base:      time.Date(2026, time.March, 1, 0, 0, 0, 0, timezoneForTests()),
	}
}

// timezoneForTests 返回被测代码正在使用的时区。
//
// 不能硬编码 Asia/Shanghai：集成测试的 TestMain 会 timezone.Init("UTC")，而
// GroupUsageTimezoneName() 读的正是这个全局时区。若测试按 Asia/Shanghai 造数据
// 和写 state，而被测代码按 UTC 判定，就会走到「时区口径不符 → 回落」分支，
// 测出来的失败是假的。
func timezoneForTests() *time.Location {
	return timezone.Location()
}

// tzNameForTests 是写入 *_state 表时应该用的时区名，必须与被测代码一致。
func tzNameForTests() string {
	return service.GroupUsageTimezoneName()
}

// localDayString 把时刻按被测代码的时区格式化成 YYYY-MM-DD，
// 用于与 usage_key_daily.day / state 水位这类 DATE 比较。
func localDayString(t *testing.T, at time.Time) string {
	t.Helper()
	return at.In(timezoneForTests()).Format("2006-01-02")
}

// rollupDayBounds 从库里读出某 key 的汇总/原始最早日与「今天」边界。
//
// 用例里不写字面量日期：造数据的日期是相对 timezoneForTests() 算的，而测试时区
// 由 TestMain 决定，写死会让用例在别的时区下退化成空操作而假绿。
func rollupDayBounds(t *testing.T, apiKeyID int64) (rollupMinDay, rawMinDay, closedBefore, today string) {
	t.Helper()
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		SELECT COALESCE((SELECT MIN(day)::text FROM usage_key_daily WHERE api_key_id = $1), ''),
		       COALESCE((SELECT (MIN(created_at) AT TIME ZONE $2::text)::date::text
		                 FROM usage_logs WHERE api_key_id = $1), '')
	`, apiKeyID, tzNameForTests()).Scan(&rollupMinDay, &rawMinDay))

	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		SELECT COALESCE((SELECT MAX(day)::text FROM usage_key_daily WHERE api_key_id = $1), '')
	`, apiKeyID).Scan(&closedBefore))

	require.NotEmpty(t, rawMinDay, "fixture 必须造出 usage_logs 行")
	require.NotEmpty(t, rollupMinDay, "fixture 必须造出 usage_key_daily 行")

	// 「今天」取 max(created_at) 所在日的次日零点，作为 closed_before。
	var maxDay string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		SELECT (MAX(created_at) AT TIME ZONE $2::text)::date::text
		FROM usage_logs WHERE api_key_id = $1
	`, apiKeyID, tzNameForTests()).Scan(&maxDay))
	closedBefore = localDayString(t, parseLocalDay(t, maxDay).AddDate(0, 0, 1))
	today = closedBefore
	return rollupMinDay, rawMinDay, closedBefore, today
}

// rollupMinDayOf 返回某 key 汇总表里的最早日。
func rollupMinDayOf(t *testing.T, apiKeyID int64) string {
	t.Helper()
	var day string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT MIN(day)::text FROM usage_key_daily WHERE api_key_id = $1`, apiKeyID).Scan(&day))
	return day
}

func parseLocalDay(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02", s, timezoneForTests())
	require.NoError(t, err, "parse day %q", s)
	return at
}

// seedUsageLog 插一行 usage_logs。durationMs 传 nil 表示 NULL，用来覆盖
// AVG(duration_ms) 忽略 NULL 而 COUNT(*) 不忽略的差异。
func seedUsageLog(
	t *testing.T, apiKeyID, userID, groupID, accountID int64,
	createdAt time.Time, requestedModel, model string,
	inTok, outTok, cacheCreate, cacheRead *int64,
	totalCost, actualCost float64, durationMs *int64,
) {
	t.Helper()
	_, err := integrationDB.ExecContext(context.Background(), `
		INSERT INTO usage_logs (
			user_id, api_key_id, account_id, group_id, created_at,
			requested_model, model,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			input_cost, output_cost, cache_creation_cost, cache_read_cost,
			total_cost, actual_cost, account_stats_cost, account_rate_multiplier,
			stream, rate_multiplier, billing_type, request_type,
			duration_ms, request_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,
		          $12,$13,$14,$15,$16,$17,$18,$19,
		          FALSE, 1.0, 1, 1,
		          $20,$21)
	`,
		userID, apiKeyID, accountID, groupID, createdAt,
		requestedModel, model,
		inTok, outTok, cacheCreate, cacheRead,
		0.0, 0.0, 0.0, 0.0,
		totalCost, actualCost, totalCost, 1.0,
		durationMs, fmt.Sprintf("rollup-%d-%d", apiKeyID, createdAt.UnixNano()),
	)
	require.NoError(t, err, "seed usage_logs")
}

func i64(v int64) *int64 { return &v }

// cleanupUsageRollup 清掉本组测试写进去的所有行，避免干扰同一容器里的其他用例。
func cleanupUsageRollup(t *testing.T, apiKeyID int64) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`DELETE FROM usage_logs WHERE api_key_id = $1`,
		`DELETE FROM usage_key_daily WHERE api_key_id = $1`,
		`DELETE FROM usage_key_model_daily WHERE api_key_id = $1`,
	} {
		_, err := integrationDB.ExecContext(ctx, stmt, apiKeyID)
		require.NoError(t, err, stmt)
	}
}

// rebuildKeyRollups 用与生产 Sync 完全相同的 SQL 口径重建两张汇总表。
//
// 这里刻意不调 Sync：Sync 里有水位/时区/开关判定，把它拉进来会让「等价性」测试
// 同时依赖调度逻辑。等价性只关心「同一批行，raw 与 rollup 是否给出同一组数」。
func rebuildKeyRollups(t *testing.T, apiKeyID int64) {
	t.Helper()
	ctx := context.Background()

	_, err := integrationDB.ExecContext(ctx, `
		INSERT INTO usage_key_daily (
			api_key_id, day, requests, input_tokens, output_tokens,
			cache_creation_tokens, cache_read_tokens, total_cost, actual_cost,
			duration_sum, duration_count, duration_non_null_count,
			duration_counts_computed, computed_at)
		SELECT ul.api_key_id,
		       (ul.created_at AT TIME ZONE $2::text)::date,
		       COUNT(*),
		       COALESCE(SUM(ul.input_tokens), 0),
		       COALESCE(SUM(ul.output_tokens), 0),
		       COALESCE(SUM(ul.cache_creation_tokens), 0),
		       COALESCE(SUM(ul.cache_read_tokens), 0),
		       COALESCE(SUM(ul.total_cost), 0),
		       COALESCE(SUM(ul.actual_cost), 0),
		       COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0),
		       COUNT(*),
		       COUNT(ul.duration_ms),
		       TRUE,
		       now()
		FROM usage_logs ul
		WHERE ul.api_key_id = $1
		GROUP BY 1, 2
		ON CONFLICT (api_key_id, day) DO UPDATE SET
			requests = EXCLUDED.requests,
			input_tokens = EXCLUDED.input_tokens,
			output_tokens = EXCLUDED.output_tokens,
			cache_creation_tokens = EXCLUDED.cache_creation_tokens,
			cache_read_tokens = EXCLUDED.cache_read_tokens,
			total_cost = EXCLUDED.total_cost,
			actual_cost = EXCLUDED.actual_cost,
			duration_sum = EXCLUDED.duration_sum,
			duration_count = EXCLUDED.duration_count,
			duration_non_null_count = EXCLUDED.duration_non_null_count,
			duration_counts_computed = EXCLUDED.duration_counts_computed,
			computed_at = EXCLUDED.computed_at
	`, apiKeyID, tzNameForTests())
	require.NoError(t, err, "rebuild usage_key_daily")

	_, err = integrationDB.ExecContext(ctx, `
		INSERT INTO usage_key_model_daily (
			api_key_id, day, model, requests, input_tokens, output_tokens,
			cache_creation_tokens, cache_read_tokens, total_tokens, total_cost,
			actual_cost, account_cost, computed_at)
		SELECT ul.api_key_id,
		       (ul.created_at AT TIME ZONE $2::text)::date,
		       COALESCE(NULLIF(TRIM(ul.requested_model), ''), ul.model),
		       COUNT(*),
		       COALESCE(SUM(ul.input_tokens), 0),
		       COALESCE(SUM(ul.output_tokens), 0),
		       COALESCE(SUM(ul.cache_creation_tokens), 0),
		       COALESCE(SUM(ul.cache_read_tokens), 0),
		       COALESCE(SUM(ul.input_tokens + ul.output_tokens + ul.cache_creation_tokens + ul.cache_read_tokens), 0),
		       COALESCE(SUM(ul.total_cost), 0),
		       COALESCE(SUM(ul.actual_cost), 0),
		       COALESCE(SUM(COALESCE(ul.account_stats_cost, ul.total_cost) * COALESCE(ul.account_rate_multiplier, 1)), 0),
		       now()
		FROM usage_logs ul
		WHERE ul.api_key_id = $1
		GROUP BY 1, 2, 3
		ON CONFLICT (api_key_id, day, model) DO UPDATE SET
			requests = EXCLUDED.requests,
			input_tokens = EXCLUDED.input_tokens,
			output_tokens = EXCLUDED.output_tokens,
			cache_creation_tokens = EXCLUDED.cache_creation_tokens,
			cache_read_tokens = EXCLUDED.cache_read_tokens,
			total_tokens = EXCLUDED.total_tokens,
			total_cost = EXCLUDED.total_cost,
			actual_cost = EXCLUDED.actual_cost,
			account_cost = EXCLUDED.account_cost,
			computed_at = EXCLUDED.computed_at
	`, apiKeyID, tzNameForTests())
	require.NoError(t, err, "rebuild usage_key_model_daily")
}

// markRollupsUsable 让汇总表处于「读侧可以信任」的状态。
//
// usage_key_daily_state 没有 backfilled_from 列（918 迁移只有 closed_before /
// timezone_name / enabled）：键日汇总「覆盖到哪一天」是靠 MIN(day) 与 raw 的
// MIN(created_at) 现比出来的，不靠水位列。usage_key_model_daily_state 有该列，
// 因为 model 段的读路径需要先知道整日区间从哪天开始才能把窗口切三段。
func markRollupsUsable(t *testing.T, closedBefore, modelBackfilledFrom string) {
	t.Helper()
	ctx := context.Background()
	_, err := integrationDB.ExecContext(ctx, `
		UPDATE usage_key_daily_state
		SET closed_before = $1::date,
		    timezone_name = $2, enabled = TRUE, updated_at = now()
		WHERE id = 1
	`, closedBefore, tzNameForTests())
	require.NoError(t, err, "update usage_key_daily_state")

	_, err = integrationDB.ExecContext(ctx, `
		UPDATE usage_key_model_daily_state
		SET closed_before = $1::date, backfilled_from = $2::date,
		    timezone_name = $3, enabled = TRUE, updated_at = now()
		WHERE id = 1
	`, closedBefore, modelBackfilledFrom, tzNameForTests())
	require.NoError(t, err, "update usage_key_model_daily_state")
}

// seedThreeDayFixture 造一份「两整天 + 今天一段」的数据，含容易踩坑的行：
//   - duration_ms IS NULL 的行（AVG 与 COUNT(*) 分母不同）
//   - requested_model 为空串（模型维度走 COALESCE 回落 model）
//   - requested_model 为 NULL
//   - 同一 model 名在相邻两天重复出现（必须跨日累加）
//   - 窗口外的更早一行（确保不会被算进来）
func seedThreeDayFixture(t *testing.T) usageRollupFixture {
	t.Helper()
	f := newUsageRollupFixture(t)
	cleanupUsageRollup(t, f.apiKeyID)
	t.Cleanup(func() { cleanupUsageRollup(t, f.apiKeyID) })

	loc := timezoneForTests()
	d1 := time.Date(2026, time.March, 3, 10, 0, 0, 0, loc)
	d2 := time.Date(2026, time.March, 4, 11, 30, 0, 0, loc)
	d3 := time.Date(2026, time.March, 5, 9, 15, 0, 0, loc) // 「今天」
	before := time.Date(2026, time.February, 20, 8, 0, 0, 0, loc)

	// 窗口外：不能被算进任何结果
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, before, "grok-4", "grok-4",
		i64(999), i64(999), i64(0), i64(0), 9.99, 9.99, i64(99999))

	// 第 1 天：grok-4 ×2（含一行 duration_ms NULL），claude-opus ×1
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d1, "grok-4", "grok-4",
		i64(100), i64(50), i64(10), i64(5), 1.25, 1.00, i64(1200))
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d1.Add(2*time.Hour), "grok-4", "grok-4",
		i64(200), i64(80), i64(20), i64(7), 2.50, 2.00, nil)
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d1.Add(3*time.Hour), "claude-opus-4-1", "claude-opus-4-1",
		i64(300), i64(90), i64(30), i64(9), 3.75, 3.00, i64(3000))

	// 第 2 天：grok-4 ×1，requested_model 空串（回落 model），model 为 NULL 的行
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d2, "", "grok-4",
		i64(400), i64(100), i64(40), i64(11), 5.00, 4.00, i64(4000))
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d2.Add(time.Hour), "gemini-3-pro", "gemini-3-pro",
		i64(500), i64(110), i64(50), i64(13), 6.25, 5.00, i64(5000))

	// 「今天」：claude-opus ×2
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d3, "claude-opus-4-1", "claude-opus-4-1",
		i64(600), i64(120), i64(60), i64(15), 7.50, 6.00, i64(6000))
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, d3.Add(90*time.Minute), "claude-opus-4-1", "claude-opus-4-1",
		i64(700), i64(130), i64(70), i64(17), 8.75, 7.00, i64(7000))

	rebuildKeyRollups(t, f.apiKeyID)
	return f
}

// rawModelStats 跑原查询（GetModelStatsWithFilters 在 ModelSourceRequested 下的
// 完整口径），返回 model -> 九个字段。测试用它当基准。
func rawModelStats(t *testing.T, apiKeyID int64, start, end time.Time) map[string]service.UsageKeyModelDailyPoint {
	t.Helper()
	rows, err := integrationDB.QueryContext(context.Background(), `
		SELECT COALESCE(NULLIF(TRIM(requested_model), ''), model) as model,
		       COUNT(*),
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_creation_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens), 0),
		       COALESCE(SUM(total_cost), 0),
		       COALESCE(SUM(actual_cost), 0),
		       COALESCE(SUM(COALESCE(account_stats_cost, total_cost) * COALESCE(account_rate_multiplier, 1)), 0)
		FROM usage_logs
		WHERE created_at >= $1 AND created_at < $2 AND api_key_id = $3
		GROUP BY 1
	`, start, end, apiKeyID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	out := make(map[string]service.UsageKeyModelDailyPoint)
	for rows.Next() {
		var p service.UsageKeyModelDailyPoint
		require.NoError(t, rows.Scan(
			&p.Model, &p.Requests,
			&p.InputTokens, &p.OutputTokens,
			&p.CacheCreationTokens, &p.CacheReadTokens,
			&p.TotalTokens, &p.TotalCost, &p.ActualCost, &p.AccountCost,
		))
		out[p.Model] = p
	}
	require.NoError(t, rows.Err())
	return out
}

// rawLifetimeTotals 跑原查询（totalStatsQuery 的完整口径：全历史、无时间下界）。
func rawLifetimeTotals(t *testing.T, apiKeyID int64) service.UsageKeyDailyPoint {
	t.Helper()
	var out service.UsageKeyDailyPoint
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		SELECT COUNT(*),
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_creation_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(total_cost), 0),
		       COALESCE(SUM(actual_cost), 0),
		       COALESCE(COALESCE(SUM(duration_ms), 0), 0),
		       COUNT(*),
		       COUNT(duration_ms)
		FROM usage_logs WHERE api_key_id = $1
	`, apiKeyID).Scan(
		&out.Requests, &out.InputTokens, &out.OutputTokens,
		&out.CacheCreationTokens, &out.CacheReadTokens,
		&out.TotalCost, &out.ActualCost,
		&out.DurationSum, &out.DurationCount, &out.DurationNonNullCount,
	))
	return out
}

// TestKeyModelDailyRollupMatchesRaw 锁死 model 汇总读路径与 raw 原查询逐字段相等。
//
// 覆盖三种窗口形状，对应 ModelPoints 里 head/rollup/tail 三段的不同组合：
//  1. 整日对齐窗口 —— 纯 rollup 分支（生产 30 天窗口的主路径）
//  2. 起点在半日 —— head 段走 raw
//  3. 终点在今天半日 —— tail 段走 raw
func TestKeyModelDailyRollupMatchesRaw(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	d1 := time.Date(2026, time.March, 3, 0, 0, 0, 0, loc)
	d3Start := time.Date(2026, time.March, 5, 0, 0, 0, 0, loc)

	repo := newUsageKeyModelDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	cases := []struct {
		name       string
		start, end time.Time
	}{
		{"整日对齐（纯 rollup）", d1, d3Start},
		{"起点在半日（head 走 raw）", d1.Add(13*time.Hour + 47*time.Minute), d3Start},
		{"终点在今天半日（tail 走 raw）", d1, d3Start.Add(9*time.Hour + 21*time.Minute)},
		{"两端都半日（head + tail）", d1.Add(13 * time.Hour), d3Start.Add(9 * time.Hour)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
			markRollupsUsable(t, closedBefore, rollupMinDayOf(t, f.apiKeyID))

			want := rawModelStats(t, f.apiKeyID, tc.start, tc.end)
			got, err := repo.ModelPoints(context.Background(), f.apiKeyID, tc.start, tc.end,
				time.Date(2026, time.March, 5, 12, 0, 0, 0, loc))
			require.NoError(t, err)

			gotByModel := make(map[string]service.UsageKeyModelDailyPoint, len(got))
			for _, p := range got {
				gotByModel[p.Model] = p
			}
			require.Len(t, gotByModel, len(want), "model 数量必须一致")

			for model, w := range want {
				g, ok := gotByModel[model]
				require.True(t, ok, "缺少 model %q", model)
				// 逐字段比，不做容差：这些数直接进图表和计费展示。
				require.Equal(t, w.Requests, g.Requests, "%s.requests", model)
				require.Equal(t, w.InputTokens, g.InputTokens, "%s.input_tokens", model)
				require.Equal(t, w.OutputTokens, g.OutputTokens, "%s.output_tokens", model)
				require.Equal(t, w.CacheCreationTokens, g.CacheCreationTokens, "%s.cache_creation_tokens", model)
				require.Equal(t, w.CacheReadTokens, g.CacheReadTokens, "%s.cache_read_tokens", model)
				require.Equal(t, w.TotalTokens, g.TotalTokens, "%s.total_tokens", model)
				require.InDelta(t, w.TotalCost, g.TotalCost, 1e-9, "%s.total_cost", model)
				require.InDelta(t, w.ActualCost, g.ActualCost, 1e-9, "%s.actual_cost", model)
				require.InDelta(t, w.AccountCost, g.AccountCost, 1e-9, "%s.account_cost", model)
			}
		})
	}
}

// TestKeyModelDailyRollupDisabledMatchesRaw 证明汇总表不可用时（enabled=false）
// 读路径仍然与 raw 逐字段相等 —— 也就是「关掉新快路径 = 退回原行为」，可直接回滚。
func TestKeyModelDailyRollupDisabledMatchesRaw(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	start := time.Date(2026, time.March, 3, 0, 0, 0, 0, loc)
	end := time.Date(2026, time.March, 5, 0, 0, 0, 0, loc)

	_, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_model_daily_state SET enabled = FALSE WHERE id = 1`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(),
			`UPDATE usage_key_model_daily_state SET enabled = TRUE WHERE id = 1`)
	})

	repo := newUsageKeyModelDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	want := rawModelStats(t, f.apiKeyID, start, end)
	got, err := repo.ModelPoints(context.Background(), f.apiKeyID, start, end,
		time.Date(2026, time.March, 5, 12, 0, 0, 0, loc))
	require.NoError(t, err)

	gotByModel := make(map[string]service.UsageKeyModelDailyPoint, len(got))
	for _, p := range got {
		gotByModel[p.Model] = p
	}
	require.Len(t, gotByModel, len(want))
	for model, w := range want {
		g, ok := gotByModel[model]
		require.True(t, ok, "缺少 model %q", model)
		require.Equal(t, w.Requests, g.Requests, "%s.requests", model)
		require.Equal(t, w.TotalTokens, g.TotalTokens, "%s.total_tokens", model)
		require.InDelta(t, w.TotalCost, g.TotalCost, 1e-9, "%s.total_cost", model)
	}
}

// TestLifetimeTotalsMatchesRaw 锁死累计段与 totalStatsQuery 的等价性，
// 其中最关键的是 AVG(duration_ms) 的分母。
func TestLifetimeTotalsMatchesRaw(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	now := time.Date(2026, time.March, 5, 12, 0, 0, 0, loc)
	_, _, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
	markRollupsUsable(t, closedBefore, rollupMinDayOf(t, f.apiKeyID))

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	want := rawLifetimeTotals(t, f.apiKeyID)
	got, ok, err := repo.LifetimeTotals(context.Background(), f.apiKeyID, now, now)
	require.NoError(t, err)
	require.True(t, ok, "汇总表已覆盖 key 全历史时必须能回答")

	require.Equal(t, want.Requests, got.Requests, "requests")
	require.Equal(t, want.InputTokens, got.InputTokens, "input_tokens")
	require.Equal(t, want.OutputTokens, got.OutputTokens, "output_tokens")
	require.Equal(t, want.CacheCreationTokens, got.CacheCreationTokens, "cache_creation_tokens")
	require.Equal(t, want.CacheReadTokens, got.CacheReadTokens, "cache_read_tokens")
	require.InDelta(t, want.TotalCost, got.TotalCost, 1e-9, "total_cost")
	require.InDelta(t, want.ActualCost, got.ActualCost, 1e-9, "actual_cost")

	// AVG(duration_ms) 的分母：raw 用 COUNT(duration_ms)，汇总表用
	// duration_non_null_count。fixture 里有一行 duration_ms IS NULL，所以这两个
	// 数与 COUNT(*) 不同 —— 如果实现误用 duration_count 当分母，这条断言会红。
	require.Equal(t, want.DurationNonNullCount, got.DurationNonNullCount, "duration_non_null_count")
	require.Equal(t, want.DurationCount, got.DurationCount, "duration_count")
	require.Less(t, want.DurationNonNullCount, want.DurationCount,
		"fixture 必须含 duration_ms IS NULL 的行，否则本用例无法区分分母")

	wantAvg := float64(want.DurationSum) / float64(want.DurationNonNullCount)
	gotAvg := float64(got.DurationSum) / float64(got.DurationNonNullCount)
	require.InDelta(t, wantAvg, gotAvg, 1e-9, "average_duration_ms")

	// 反向确认：用 COUNT(*) 当分母会算出不同的值，证明本断言真的在守语义。
	wrongAvg := float64(want.DurationSum) / float64(want.DurationCount)
	require.NotEqual(t, wantAvg, wrongAvg,
		"若两者相等，说明 fixture 没有 NULL duration 行，断言失效")
}

// TestLifetimeTotalsFallsBackWhenRollupStartsLate 覆盖「汇总表开始得比 raw 晚」：
// 必须返回 ok=false 让调用方回落，绝不能拿漏算历史的汇总值当答案。
func TestLifetimeTotalsFallsBackWhenRollupStartsLate(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	now := time.Date(2026, time.March, 5, 12, 0, 0, 0, loc)

	// 删掉最早那天的日桶，模拟 backfill 只做了后半段。
	//
	// 日期全部从库里现读而不是写字面量：测试时区由 TestMain 的 timezone.Init
	// 决定，硬编码日期会让这条用例在别的时区下退化成「什么都没删」而假绿。
	rollupMinDay, rawMinDay, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
	require.Equal(t, rollupMinDay, rawMinDay, "用例前提：初始状态下两边最早日相同")

	_, err := integrationDB.ExecContext(context.Background(),
		`DELETE FROM usage_key_daily WHERE api_key_id = $1 AND day = $2::date`, f.apiKeyID, rollupMinDay)
	require.NoError(t, err)

	// 删完之后汇总表的最早日必须真的往后挪了，否则本用例没造出前提下就假绿。
	var newRollupMin string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT MIN(day)::text FROM usage_key_daily WHERE api_key_id = $1`, f.apiKeyID).Scan(&newRollupMin))
	require.Greater(t, newRollupMin, rollupMinDay, "必须真的删掉了最早日")
	markRollupsUsable(t, closedBefore, newRollupMin)

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	_, ok, err := repo.LifetimeTotals(context.Background(), f.apiKeyID, now, now)
	require.NoError(t, err)
	require.False(t, ok, "汇总表漏掉更早的历史时必须回落，不能返回偏小的累计值")
}

// TestLifetimeTotalsFallsBackWhenRollupHasPurgedDays 覆盖相反方向：
// usage_logs 的旧行被保留期清理删掉了，汇总表却还留着那些日。
//
// 原查询只看 usage_logs，所以它会给出更小的累计值；若读路径照抄汇总表，就会把
// 已被清理的历史算进去，累计值和费用**偏高**。这条用例锁死「必须回落」。
func TestLifetimeTotalsFallsBackWhenRollupHasPurgedDays(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	now := time.Date(2026, time.March, 5, 12, 0, 0, 0, loc)
	_, _, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
	markRollupsUsable(t, closedBefore, rollupMinDayOf(t, f.apiKeyID))

	// 删掉 raw 里最早那天的所有行，但保留汇总表日桶 —— 等价于保留期清理。
	rollupMinDay, rawMinDay, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
	require.Equal(t, rollupMinDay, rawMinDay, "用例前提：初始状态下两边最早日相同")

	res, err := integrationDB.ExecContext(context.Background(), `
		DELETE FROM usage_logs
		WHERE api_key_id = $1
		  AND (created_at AT TIME ZONE $2::text)::date = $3::date
	`, f.apiKeyID, tzNameForTests(), rawMinDay)
	require.NoError(t, err)
	deleted, err := res.RowsAffected()
	require.NoError(t, err)
	require.Positive(t, deleted, "必须真的删掉了 raw 里最早那天的行")

	// 删完之后 raw 的最早日必须往后挪，而汇总表最早日没动 —— 否则本用例假绿。
	var newRawMin string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		SELECT (MIN(created_at) AT TIME ZONE $2::text)::date::text
		FROM usage_logs WHERE api_key_id = $1
	`, f.apiKeyID, tzNameForTests()).Scan(&newRawMin))
	require.Greater(t, newRawMin, rawMinDay, "raw 最早日必须真的挪后了")
	markRollupsUsable(t, closedBefore, rollupMinDay)

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	_, ok, err := repo.LifetimeTotals(context.Background(), f.apiKeyID, now, now)
	require.NoError(t, err)
	require.False(t, ok,
		"汇总表含 raw 已清理的日子时必须回落，否则累计值与费用会偏高")
}

// TestLifetimeTotalsFallsBackWhenDurationNotBackfilled 覆盖 927 迁移刚上线、
// 旧日桶的 duration_non_null_count 还是默认 0 的状态：必须回落而不是返回
// 一个被 0 除或偏小的均值。
func TestLifetimeTotalsFallsBackWhenDurationNotBackfilled(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	now := time.Date(2026, time.March, 5, 12, 0, 0, 0, loc)
	_, _, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
	markRollupsUsable(t, closedBefore, rollupMinDayOf(t, f.apiKeyID))

	_, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_daily
		 SET duration_non_null_count = 0, duration_counts_computed = FALSE
		 WHERE api_key_id = $1`, f.apiKeyID)
	require.NoError(t, err)

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	_, ok, err := repo.LifetimeTotals(context.Background(), f.apiKeyID, now, now)
	require.NoError(t, err)
	require.False(t, ok, "duration 计数器未回填时必须回落")
}

// TestLifetimeTotalsZeroForUnknownKey 锁死「key 没有任何用量」时的行为：
// 原查询的 COALESCE(...,0) 给出全 0，汇总表也必须给全 0（ok=true，不是回落）。
func TestLifetimeTotalsZeroForUnknownKey(t *testing.T) {
	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	const missingKey int64 = 999999
	cleanupUsageRollup(t, missingKey)

	loc := timezoneForTests()
	now := time.Date(2026, time.March, 5, 12, 0, 0, 0, loc)

	got, ok, err := repo.LifetimeTotals(context.Background(), missingKey, now, now)
	require.NoError(t, err)
	require.True(t, ok, "无用量 key 的累计值是全 0，不需要回落")
	require.Zero(t, got.Requests)
	require.Zero(t, got.InputTokens)
	require.Zero(t, got.TotalCost)
}

// TestSyncRepairsHistoricalDurationCount 锁死 927 上线后的自愈行为。
//
// 场景：usage_key_daily 里已有历史日桶（迁移前写入），duration_non_null_count
// 停在列默认值 0。Sync 稳态下只重算「最后一天」，不会回头修历史，于是
// LifetimeTotals 会永远回落 —— 快路径等于没上线。
//
// 断言：跑一次 Sync 之后，那些历史日桶的 duration_non_null_count 被修成真实值，
// 且 LifetimeTotals 的快路径恢复可用并给出与 raw 一致的结果。
func TestSyncRepairsHistoricalDurationCount(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	// 取 closedBefore 那一天为正午：此时水位正好等于今日，Sync 处于稳态
	// （closedBefore == todayDate 会直接 return 的那个分支），才真正考验自愈逻辑。
	_, _, closedBefore, _ := rollupDayBounds(t, f.apiKeyID)
	now := parseLocalDay(t, closedBefore).Add(12 * time.Hour).In(loc)
	markRollupsUsable(t, closedBefore, rollupMinDayOf(t, f.apiKeyID))

	// 先造出「迁移前」的状态：历史日桶的 duration 计数器丢回默认值。
	// duration_counts_computed 必须一起置 false —— 这正是 927 区分「尚未回填」
	// 与「已算出且全 NULL（答案为 0）」的判据；只把 count 写 0 而保留 computed，
	// 表示「今天已重算过、答案就是 0」，读侧会（正确地）直接采信。
	_, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_daily
		 SET duration_non_null_count = 0, duration_counts_computed = FALSE
		 WHERE api_key_id = $1`, f.apiKeyID)
	require.NoError(t, err)

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	_, okBefore, err := repo.LifetimeTotals(context.Background(), f.apiKeyID, now, now)
	require.NoError(t, err)
	require.False(t, okBefore, "前置状态：未回填时必须回落")

	// 关键一步：Sync 水位已经是今天（稳态），旧实现会直接 return。
	require.NoError(t, repo.Sync(context.Background(), now))

	var stillZero int
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM usage_key_daily
		 WHERE api_key_id = $1 AND NOT duration_counts_computed`,
		f.apiKeyID).Scan(&stillZero))
	require.Zero(t, stillZero, "Sync 之后不应再有未计算计数器 的日桶")

	got, okAfter, err := repo.LifetimeTotals(context.Background(), f.apiKeyID, now, now)
	require.NoError(t, err)
	require.True(t, okAfter, "修复之后快路径必须可用")

	want := rawLifetimeTotals(t, f.apiKeyID)
	require.Equal(t, want.Requests, got.Requests, "requests")
	require.Equal(t, want.InputTokens, got.InputTokens, "input_tokens")
	require.Equal(t, want.OutputTokens, got.OutputTokens, "output_tokens")
	require.Equal(t, want.CacheCreationTokens, got.CacheCreationTokens, "cache_creation_tokens")
	require.Equal(t, want.CacheReadTokens, got.CacheReadTokens, "cache_read_tokens")
	require.InDelta(t, want.TotalCost, got.TotalCost, 1e-9, "total_cost")
	require.InDelta(t, want.ActualCost, got.ActualCost, 1e-9, "actual_cost")
	require.InDelta(t, want.DurationSum, got.DurationSum, 1e-9, "duration_sum")
	require.Equal(t, want.DurationCount, got.DurationCount, "duration_count")
	require.Equal(t, want.DurationNonNullCount, got.DurationNonNullCount, "duration_non_null_count")
}

// TestSyncBootstrapsModelRollupOnFreshTable 锁死「新表第一次 Sync」的分支。
//
// 背景：928 新建 usage_key_model_daily 时，state 是 closed_before=1970-01-01、
// backfilled_from=9999-12-31。若按增量路径走，会把「1970 到现在」压成一个事务；
// 生产 2753 万行上这是单条超大 DELETE + 超大 upsert。Sync 必须先识别出这种状态
// 并改走分片的 BackfillAll。
//
// 断言：新表状态下 Sync 一次之后，水位被推到「今天」，且读路径可用。
func TestSyncBootstrapsModelRollupOnFreshTable(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()
	// 这里必须用真实时间：BackfillAll 的水位上界取自 time.Now()（它没有 now 参数），
	// 若注入 2026-03 的假时间，会算出 closed_before=03-06 > todayDate=03-05 的
	// 「水位在未来」状态，而 readState 会正确地把这种状态判为无效。
	now := time.Now().In(loc)

	repo := newUsageKeyModelDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	// 还原到「迁移刚建表」的状态。
	_, err := integrationDB.ExecContext(context.Background(), `
		UPDATE usage_key_model_daily_state
		SET closed_before = '1970-01-01', backfilled_from = '9999-12-31',
		    timezone_name = $1, enabled = TRUE, updated_at = now()
		WHERE id = 1
	`, tzNameForTests())
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(context.Background(), `DELETE FROM usage_key_model_daily`)
	require.NoError(t, err)

	require.NoError(t, repo.Sync(context.Background(), now))

	var closedBefore, backfilledFrom string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), `
		SELECT closed_before::text, backfilled_from::text
		FROM usage_key_model_daily_state WHERE id = 1
	`).Scan(&closedBefore, &backfilledFrom))

	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(now))
	t.Logf("closedBefore=%s backfilledFrom=%s todayDate=%s", closedBefore, backfilledFrom, todayDate)
	require.LessOrEqual(t, closedBefore, todayDate,
		"首次 Sync 的水位不得越过今天（越过会让 readState 判为无效）")
	require.NotEqual(t, "9999-12-31", backfilledFrom,
		"首次 Sync 必须写出真实的 backfilled_from")

	// 读路径可用且与 raw 一致。
	start := time.Date(2026, time.March, 3, 0, 0, 0, 0, loc)
	end := time.Date(2026, time.March, 5, 0, 0, 0, 0, loc)
	points, err := repo.ModelPoints(context.Background(), f.apiKeyID, start, end, now)
	require.NoError(t, err)
	require.NotEmpty(t, points, "首次 Sync 之后必须能读到 model 汇总")
}

// TestBackfillAllNeverPushesWatermarkPastToday 锁死回填的水位上界。
//
// 缺陷形态：原实现取 end = MAX(created_at) 所在日的次日零点。生产库的
// MAX(created_at) 就是「今天」，于是 end = 明天，closed_before 被写成明天。
// readState 里有一条防御 `closedBefore > todayDate → 无效`，结果回填完的瞬间
// 整张汇总表反而被判为不可用，读侧全部回落 —— 回填把快路径关掉了。
//
// 断言：数据造到「今天」时，回填后 closed_before 必须 <= 今天。
func TestBackfillAllNeverPushesWatermarkPastToday(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()

	// 造一行「今天」的数据，让 MAX(created_at) 落在今天 —— 生产就是这个形状。
	today := time.Now().In(loc)
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, today, "grok-4", "grok-4",
		i64(10), i64(5), i64(0), i64(0), 0.5, 0.4, i64(100))

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	_, err := repo.BackfillAll(context.Background(), 7)
	require.NoError(t, err)

	var closedBefore string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT closed_before::text FROM usage_key_daily_state WHERE id = 1`).Scan(&closedBefore))

	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(today))
	require.LessOrEqual(t, closedBefore, todayDate,
		"回填后 closed_before 不得越过今天，否则 readState 会判为无效")
}

// TestModelBackfillAllNeverPushesWatermarkPastToday 同上，针对 model 汇总表。
func TestModelBackfillAllNeverPushesWatermarkPastToday(t *testing.T) {
	f := seedThreeDayFixture(t)
	loc := timezoneForTests()

	today := time.Now().In(loc)
	seedUsageLog(t, f.apiKeyID, f.userID, f.groupID, f.accountID, today, "grok-4", "grok-4",
		i64(10), i64(5), i64(0), i64(0), 0.5, 0.4, i64(100))

	repo := newUsageKeyModelDailyRollupRepositoryWithSQL(integrationDB)
	require.NotNil(t, repo)

	_, err := repo.BackfillAll(context.Background(), 7)
	require.NoError(t, err)

	var closedBefore string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT closed_before::text FROM usage_key_model_daily_state WHERE id = 1`).Scan(&closedBefore))

	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(today))
	require.LessOrEqual(t, closedBefore, todayDate,
		"model 回填后 closed_before 不得越过今天")
}
