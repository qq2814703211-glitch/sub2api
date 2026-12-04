package service

import (
	"context"
	"time"
)

// UsageKeyDailyRollupRepository 维护 usage_key_daily（按 key 按本地日的用量汇总）。
//
// 这张表是 usage_logs 的派生数据：任何时刻都可以整表重建，删除它不会丢任何
// 计费事实。开关在 usage_key_daily_state.enabled，关掉后读侧完全回落到直接
// 扫 usage_logs 的原有路径。
type UsageKeyDailyRollupRepository interface {
	UsageKeyDailyReader
	// Sync 把「已关闭的自然日」增量发布进用法汇总表。
	Sync(ctx context.Context, now time.Time) error
	// BackfillAll 按本地日分片重建全部历史，返回处理的分片数。
	BackfillAll(ctx context.Context, chunkDays int) (int, error)
}

// UsageKeyDailyPoint 是某 key 某一天的汇总值。字段与 usage_key_daily 一一对应。
type UsageKeyDailyPoint struct {
	APIKeyID            int64
	Day                 time.Time
	Requests            int64
	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	TotalCost           float64
	ActualCost          float64
	DurationSum         int64
	DurationCount       int64
	// DurationNonNullCount 是该日 duration_ms IS NOT NULL 的行数。
	//
	// 与 DurationCount（COUNT(*)）分开存，是因为 usage_logs.duration_ms 可为
	// NULL，而 AVG(duration_ms) 会忽略 NULL 行；用 COUNT(*) 当分母会把那些行
	// 按 0 计入平均值，算出来的均值偏小。0 表示这一列还没有被重算过（927 之前
	// 写入的行），此时均值不可由汇总表回答，读侧必须回落原始查询。
	DurationNonNullCount int64
}

// UsageKeyDailyReader 是读侧能力。与写侧分开，读路径不依赖同步实现。
//
// 三个方法都显式接收 now：日界线取决于「今天是哪一天」，由调用方传进来才能让
// 测试固定时钟，也让读侧不必自己猜时钟。
//
// DailyPoints / TotalsForKeys 还显式接收 timezoneName：日桶是按「桶时区」存的
// 自然日，而请求可以带自己的 timezone 参数。把请求时区传进来而不是在仓储里读
// 全局配置，才能让「请求时区 == 桶时区」这条判据真正生效 —— 名字不同时整窗按
// 请求时区从 usage_logs 现算（分日口径也是请求时区），名字相等时才允许读桶。
type UsageKeyDailyReader interface {
	// RollupUsable 报告汇总表当前能否被信任（存在、已开启、时区口径一致、
	// 且有数据）。false 时调用方必须走原路径。
	RollupUsable(ctx context.Context) (bool, error)
	// DailyPoints 返回某 key 在 [start, end) 内的按日汇总。
	// 已关闭的日来自汇总表；今天由 usage_logs 现算。
	//
	// requestTimezone 是**本次请求**的分日口径（handler 的 timezone 参数解析出的
	// location 名），可选：不传等价于「请求时区 == 服务端配置时区」。名字不相等
	// 时整窗按原始时间戳从 usage_logs 读 —— 桶存的是桶时区（= 服务端配置时区）
	// 的自然日，异时区请求硬读桶会既错来源又错分日。
	//
	// 之所以做成变参而不是必选参数：服务端内部调用（批量统计、后台聚合）没有
	// 请求时区概念，强制传参只会诱使它们把全局配置再传一遍，等于没改。
	DailyPoints(ctx context.Context, apiKeyID int64, start, end, now time.Time, requestTimezone ...string) ([]UsageKeyDailyPoint, error)
	// TotalsForKeys 返回一批 key 在 [start, end) 内的合计。requestTimezone 同上。
	TotalsForKeys(ctx context.Context, apiKeyIDs []int64, start, end, now time.Time, requestTimezone ...string) (map[int64]UsageKeyDailyPoint, error)
	// LifetimeTotals 返回某 key 从最早一条记录起、截至 end 的累计值，语义与
	// GetAPIKeyDashboardStats 的 total 段逐字段一致（含 AVG(duration_ms)）。
	// 秒级失败（汇总表不可用 / 覆盖不到 / 均值不可回答）返回 ok=false，调用方
	// 必须回落原始全历史聚合。
	//
	// 这个方法没有 timezoneName 参数：累计段与原查询 totalStatsQuery 一样只按
	// api_key_id 过滤，不分日、也不按任何时区裁窗口，所以请求时区对它无意义。
	LifetimeTotals(ctx context.Context, apiKeyID int64, end, now time.Time) (UsageKeyDailyPoint, bool, error)
}
