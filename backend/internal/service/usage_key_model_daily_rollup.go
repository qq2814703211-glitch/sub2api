package service

import (
	"context"
	"time"
)

// UsageKeyModelDailyRollupRepository 维护 usage_key_model_daily
// （按 key 按 model 按本地日的用量汇总）。
//
// 与 usage_key_daily 同一套语义：派生数据、整日重算、只发布已关闭的自然日。
// 差别只有维度：这张表多了 model，用来回答 /v1/usage 里按 model 的 30 天分布。
//
// 开关在 usage_key_model_daily_state.enabled，关掉后读侧完全回落到直接扫
// usage_logs 的原有路径。
type UsageKeyModelDailyRollupRepository interface {
	UsageKeyModelDailyReader
	// Sync 把「已关闭的自然日」增量发布进汇总表。
	Sync(ctx context.Context, now time.Time) error
	// BackfillAll 按本地日分片重建全部历史，返回处理的分片数。
	BackfillAll(ctx context.Context, chunkDays int) (int, error)
}

// UsageKeyModelDailyPoint 是某 key 某 model 某一天的汇总值。
type UsageKeyModelDailyPoint struct {
	APIKeyID            int64
	Day                 time.Time
	Model               string
	Requests            int64
	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	TotalCost           float64
	ActualCost          float64
	AccountCost         float64
	// TotalTokens 是四项之和，与 getModelStatsWithFiltersBySource 的
	// SUM(input+output+cache_creation+cache_read) 一致；原查询按它 DESC 排序。
	TotalTokens int64
}

// UsageKeyModelDailyReader 是读侧能力。
//
// 三个方法都显式接收 now，与 UsageKeyDailyReader 同理：日界线取决于
// 「今天是哪一天」，由调用方传进来才能让测试固定时钟。
type UsageKeyModelDailyReader interface {
	// RollupUsable 报告汇总表当前能否被信任（存在、已开启、时区口径一致、
	// 且有数据）。false 时调用方必须走原路径。
	RollupUsable(ctx context.Context) (bool, error)
	// ModelPoints 返回某 key 在 [start, end) 内按 model 的合计。
	//
	// 整天落在 [start, end) 内的日来自汇总表；两端的半日（以及今天）由
	// usage_logs 现算，因为它们无法被日桶表达。返回的每一项都等于直接扫
	// usage_logs 同一窗口同一 model 的聚合结果。
	//
	// requestTimezone 是本次请求的分日口径（handler 的 timezone 参数解析出的
	// location 名），可选：不传等价于「请求时区 == 服务端配置时区」。名字与桶
	// 时区不等时整窗按原始时间戳读 usage_logs —— 桶存的是桶时区的自然日，
	// 异时区请求硬读桶会既错来源又错分日。
	ModelPoints(ctx context.Context, apiKeyID int64, start, end, now time.Time, requestTimezone ...string) ([]UsageKeyModelDailyPoint, error)
}
