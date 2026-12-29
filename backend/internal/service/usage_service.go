package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/keyusage"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
)

var (
	ErrUsageLogNotFound = infraerrors.NotFound("USAGE_LOG_NOT_FOUND", "usage log not found")
)

// CreateUsageLogRequest 创建使用日志请求
type CreateUsageLogRequest struct {
	UserID                int64   `json:"user_id"`
	APIKeyID              int64   `json:"api_key_id"`
	AccountID             int64   `json:"account_id"`
	RequestID             string  `json:"request_id"`
	Model                 string  `json:"model"`
	InputTokens           int     `json:"input_tokens"`
	OutputTokens          int     `json:"output_tokens"`
	CacheCreationTokens   int     `json:"cache_creation_tokens"`
	CacheReadTokens       int     `json:"cache_read_tokens"`
	CacheCreation5mTokens int     `json:"cache_creation_5m_tokens"`
	CacheCreation1hTokens int     `json:"cache_creation_1h_tokens"`
	InputCost             float64 `json:"input_cost"`
	OutputCost            float64 `json:"output_cost"`
	CacheCreationCost     float64 `json:"cache_creation_cost"`
	CacheReadCost         float64 `json:"cache_read_cost"`
	TotalCost             float64 `json:"total_cost"`
	ActualCost            float64 `json:"actual_cost"`
	RateMultiplier        float64 `json:"rate_multiplier"`
	Stream                bool    `json:"stream"`
	DurationMs            *int    `json:"duration_ms"`
}

// UsageStats 使用统计
type UsageStats struct {
	TotalRequests            int64   `json:"total_requests"`
	TotalInputTokens         int64   `json:"total_input_tokens"`
	TotalOutputTokens        int64   `json:"total_output_tokens"`
	TotalCacheTokens         int64   `json:"total_cache_tokens"`
	TotalCacheCreationTokens int64   `json:"total_cache_creation_tokens"`
	TotalCacheReadTokens     int64   `json:"total_cache_read_tokens"`
	TotalTokens              int64   `json:"total_tokens"`
	TotalCost                float64 `json:"total_cost"`
	TotalActualCost          float64 `json:"total_actual_cost"`
	AverageDurationMs        float64 `json:"average_duration_ms"`
}

// UsageService 使用统计服务
type UsageService struct {
	keyUsage             *keyusage.Runtime
	keyDaily             UsageKeyDailyReader
	keyModelDaily        UsageKeyModelDailyReader
	usageRepo            UsageLogRepository
	userRepo             UserRepository
	entClient            *dbent.Client
	authCacheInvalidator APIKeyAuthCacheInvalidator
}

// NewUsageService 创建使用统计服务实例
func NewUsageService(usageRepo UsageLogRepository, userRepo UserRepository, entClient *dbent.Client, authCacheInvalidator APIKeyAuthCacheInvalidator) *UsageService {
	return &UsageService{
		usageRepo:            usageRepo,
		userRepo:             userRepo,
		entClient:            entClient,
		authCacheInvalidator: authCacheInvalidator,
	}
}

// Create 创建使用日志
func (s *UsageService) Create(ctx context.Context, req CreateUsageLogRequest) (*UsageLog, error) {
	// 使用数据库事务保证「使用日志插入」与「扣费」的原子性，避免重复扣费或漏扣风险。
	tx, err := s.entClient.Tx(ctx)
	if err != nil && !errors.Is(err, dbent.ErrTxStarted) {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}

	txCtx := ctx
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		txCtx = dbent.NewTxContext(ctx, tx)
	}

	// 验证用户存在
	_, err = s.userRepo.GetByID(txCtx, req.UserID)
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}

	// 创建使用日志
	usageLog := &UsageLog{
		UserID:                req.UserID,
		APIKeyID:              req.APIKeyID,
		AccountID:             req.AccountID,
		RequestID:             req.RequestID,
		Model:                 req.Model,
		InputTokens:           req.InputTokens,
		OutputTokens:          req.OutputTokens,
		CacheCreationTokens:   req.CacheCreationTokens,
		CacheReadTokens:       req.CacheReadTokens,
		CacheCreation5mTokens: req.CacheCreation5mTokens,
		CacheCreation1hTokens: req.CacheCreation1hTokens,
		InputCost:             req.InputCost,
		OutputCost:            req.OutputCost,
		CacheCreationCost:     req.CacheCreationCost,
		CacheReadCost:         req.CacheReadCost,
		TotalCost:             req.TotalCost,
		ActualCost:            req.ActualCost,
		RateMultiplier:        req.RateMultiplier,
		Stream:                req.Stream,
		DurationMs:            req.DurationMs,
	}

	inserted, err := s.usageRepo.Create(txCtx, usageLog)
	if err != nil {
		return nil, fmt.Errorf("create usage log: %w", err)
	}

	// 扣除用户余额
	balanceUpdated := false
	if inserted && req.ActualCost > 0 {
		if err := s.userRepo.UpdateBalance(txCtx, req.UserID, -req.ActualCost); err != nil {
			return nil, fmt.Errorf("update user balance: %w", err)
		}
		balanceUpdated = true
	}

	if tx != nil {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit transaction: %w", err)
		}
	}

	s.invalidateUsageCaches(ctx, req.UserID, balanceUpdated)

	return usageLog, nil
}

func (s *UsageService) invalidateUsageCaches(ctx context.Context, userID int64, balanceUpdated bool) {
	if !balanceUpdated || s.authCacheInvalidator == nil {
		return
	}
	s.authCacheInvalidator.InvalidateAuthCacheByUserID(ctx, userID)
}

// GetByID 根据ID获取使用日志
func (s *UsageService) GetByID(ctx context.Context, id int64) (*UsageLog, error) {
	log, err := s.usageRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get usage log: %w", err)
	}
	return log, nil
}

func (s *UsageService) GetUserSuccessfulRequest(ctx context.Context, userID, id int64) (*UsageLog, error) {
	return s.usageRepo.GetSuccessfulByID(ctx, userID, id)
}

// ListByUser 获取用户的使用日志列表
func (s *UsageService) ListByUser(ctx context.Context, userID int64, params pagination.PaginationParams) ([]UsageLog, *pagination.PaginationResult, error) {
	logs, pagination, err := s.usageRepo.ListByUser(ctx, userID, params)
	if err != nil {
		return nil, nil, fmt.Errorf("list usage logs: %w", err)
	}
	return logs, pagination, nil
}

// ListByAPIKey 获取API Key的使用日志列表
func (s *UsageService) ListByAPIKey(ctx context.Context, apiKeyID int64, params pagination.PaginationParams) ([]UsageLog, *pagination.PaginationResult, error) {
	logs, pagination, err := s.usageRepo.ListByAPIKey(ctx, apiKeyID, params)
	if err != nil {
		return nil, nil, fmt.Errorf("list usage logs: %w", err)
	}
	return logs, pagination, nil
}

// ListByAccount 获取账号的使用日志列表
func (s *UsageService) ListByAccount(ctx context.Context, accountID int64, params pagination.PaginationParams) ([]UsageLog, *pagination.PaginationResult, error) {
	logs, pagination, err := s.usageRepo.ListByAccount(ctx, accountID, params)
	if err != nil {
		return nil, nil, fmt.Errorf("list usage logs: %w", err)
	}
	return logs, pagination, nil
}

// GetStatsByUser 获取用户的使用统计
func (s *UsageService) GetStatsByUser(ctx context.Context, userID int64, startTime, endTime time.Time) (*UsageStats, error) {
	stats, err := s.usageRepo.GetUserStatsAggregated(ctx, userID, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get user stats: %w", err)
	}

	return &UsageStats{
		TotalRequests:            stats.TotalRequests,
		TotalInputTokens:         stats.TotalInputTokens,
		TotalOutputTokens:        stats.TotalOutputTokens,
		TotalCacheTokens:         stats.TotalCacheTokens,
		TotalCacheCreationTokens: stats.TotalCacheCreationTokens,
		TotalCacheReadTokens:     stats.TotalCacheReadTokens,
		TotalTokens:              stats.TotalTokens,
		TotalCost:                stats.TotalCost,
		TotalActualCost:          stats.TotalActualCost,
		AverageDurationMs:        stats.AverageDurationMs,
	}, nil
}

// GetStatsByAPIKey 获取API Key的使用统计
func (s *UsageService) GetStatsByAPIKey(ctx context.Context, apiKeyID int64, startTime, endTime time.Time) (*UsageStats, error) {
	stats, err := s.usageRepo.GetAPIKeyStatsAggregated(ctx, apiKeyID, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get api key stats: %w", err)
	}

	return &UsageStats{
		TotalRequests:            stats.TotalRequests,
		TotalInputTokens:         stats.TotalInputTokens,
		TotalOutputTokens:        stats.TotalOutputTokens,
		TotalCacheTokens:         stats.TotalCacheTokens,
		TotalCacheCreationTokens: stats.TotalCacheCreationTokens,
		TotalCacheReadTokens:     stats.TotalCacheReadTokens,
		TotalTokens:              stats.TotalTokens,
		TotalCost:                stats.TotalCost,
		TotalActualCost:          stats.TotalActualCost,
		AverageDurationMs:        stats.AverageDurationMs,
	}, nil
}

// GetStatsByAccount 获取账号的使用统计
func (s *UsageService) GetStatsByAccount(ctx context.Context, accountID int64, startTime, endTime time.Time) (*UsageStats, error) {
	stats, err := s.usageRepo.GetAccountStatsAggregated(ctx, accountID, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get account stats: %w", err)
	}

	return &UsageStats{
		TotalRequests:            stats.TotalRequests,
		TotalInputTokens:         stats.TotalInputTokens,
		TotalOutputTokens:        stats.TotalOutputTokens,
		TotalCacheTokens:         stats.TotalCacheTokens,
		TotalCacheCreationTokens: stats.TotalCacheCreationTokens,
		TotalCacheReadTokens:     stats.TotalCacheReadTokens,
		TotalTokens:              stats.TotalTokens,
		TotalCost:                stats.TotalCost,
		TotalActualCost:          stats.TotalActualCost,
		AverageDurationMs:        stats.AverageDurationMs,
	}, nil
}

// GetStatsByModel 获取模型的使用统计
func (s *UsageService) GetStatsByModel(ctx context.Context, modelName string, startTime, endTime time.Time) (*UsageStats, error) {
	stats, err := s.usageRepo.GetModelStatsAggregated(ctx, modelName, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get model stats: %w", err)
	}

	return &UsageStats{
		TotalRequests:            stats.TotalRequests,
		TotalInputTokens:         stats.TotalInputTokens,
		TotalOutputTokens:        stats.TotalOutputTokens,
		TotalCacheTokens:         stats.TotalCacheTokens,
		TotalCacheCreationTokens: stats.TotalCacheCreationTokens,
		TotalCacheReadTokens:     stats.TotalCacheReadTokens,
		TotalTokens:              stats.TotalTokens,
		TotalCost:                stats.TotalCost,
		TotalActualCost:          stats.TotalActualCost,
		AverageDurationMs:        stats.AverageDurationMs,
	}, nil
}

// GetDailyStats 获取每日使用统计（最近N天）
func (s *UsageService) GetDailyStats(ctx context.Context, userID int64, days int) ([]map[string]any, error) {
	endTime := time.Now()
	startTime := endTime.AddDate(0, 0, -days)

	stats, err := s.usageRepo.GetDailyStatsAggregated(ctx, userID, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get daily stats: %w", err)
	}

	return stats, nil
}

// Delete 删除使用日志（管理员功能，谨慎使用）
func (s *UsageService) Delete(ctx context.Context, id int64) error {
	if err := s.usageRepo.Delete(ctx, id); err != nil {
		return fmt.Errorf("delete usage log: %w", err)
	}
	return nil
}

// GetUserDashboardStats returns per-user dashboard summary stats.
func (s *UsageService) GetUserDashboardStats(ctx context.Context, userID int64) (*usagestats.UserDashboardStats, error) {
	stats, err := s.usageRepo.GetUserDashboardStats(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user dashboard stats: %w", err)
	}
	return stats, nil
}

// GetAPIKeyDashboardStats returns dashboard summary stats filtered by API Key.
//
// Fast path: the累计 (total) segment is answered from usage_key_daily when the
// rollup covers this key's whole history, which collapses a full-history
// aggregate over the key's entire row count into a few thousand rollup rows.
// The original aggregate below scans every row the key ever wrote plus a heap
// fetch per row for AVG(duration_ms) — measured 9,438~21,575 ms on production
// for a 9.2M-row key, well past the client's 10 s budget.
//
// The rollup path is only taken when it can reproduce the raw query exactly:
// same eight columns, same AVG denominator (COUNT(duration_ms), not COUNT(*)),
// and only when its day buckets start at or before the key's first record.
// Any doubt returns false and the raw aggregate answers, so the response can
// never silently differ from what it was before.
func (s *UsageService) GetAPIKeyDashboardStats(ctx context.Context, apiKeyID int64) (*usagestats.UserDashboardStats, error) {
	if stats, ok := s.apiKeyDashboardStatsFromRollup(ctx, apiKeyID); ok {
		return stats, nil
	}
	stats, err := s.usageRepo.GetAPIKeyDashboardStats(ctx, apiKeyID)
	if err != nil {
		return nil, fmt.Errorf("get api key dashboard stats: %w", err)
	}
	return stats, nil
}

// apiKeyStatsTodayReader 是「只查今日与近五分钟」的窄能力。
//
// 汇总快路径要用它补今日段和 RPM/TPM：累计段能从 usage_key_daily 回答，但
// 今日还没发布、5 分钟窗口日桶也表达不了，这两段必须走原始查询。让它们走
// GetAPIKeyDashboardStats 会把那条没有时间下界的全历史累计聚合一起带上，
// 等于没优化。
type apiKeyStatsTodayReader interface {
	GetAPIKeyTodayStats(ctx context.Context, apiKeyID int64) (*usagestats.UserDashboardStats, error)
}

// apiKeyDashboardStatsFromRollup 用日汇总表回答 GetAPIKeyDashboardStats 的累计段。
//
// 只替换「累计」那一条 SQL；今日段与 RPM/TPM 仍然走原始查询——它们本来就只读
// 今天 / 最近 5 分钟，与本卡的慢查询无关，改动它们只会扩大回归面。
//
// 空 key（从未产生用量）必须返回与原始查询相同的完整结构：TotalAPIKeys=1、
// 各计数为 0、AverageDurationMs=0。少了今日段会让 handler 输出 0 字节响应
// （GateWay 里 usageData 的字段来自这个结构），前端解析报
// `unexpected end of JSON input`。
func (s *UsageService) apiKeyDashboardStatsFromRollup(ctx context.Context, apiKeyID int64) (*usagestats.UserDashboardStats, bool) {
	if apiKeyID <= 0 {
		return nil, false
	}
	reader := s.keyDailyReader(ctx)
	if reader == nil {
		return nil, false
	}
	now := timezone.Now()
	totals, ok, err := reader.LifetimeTotals(ctx, apiKeyID, now, now)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key lifetime rollup read failed, falling back to raw scan: %v", err)
		return nil, false
	}
	if !ok {
		return nil, false
	}
	todayReader, ok := s.usageRepo.(apiKeyStatsTodayReader)
	if !ok {
		// 仓储不支持窄查询：宁可回落到原路径，也不能返回缺今日段的结构。
		return nil, false
	}
	todayStats, err := todayReader.GetAPIKeyTodayStats(ctx, apiKeyID)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key today stats read failed, falling back to raw scan: %v", err)
		return nil, false
	}

	stats := &usagestats.UserDashboardStats{
		// API Key 维度不需要统计 key 数量，与原始实现一致。
		TotalAPIKeys:             1,
		ActiveAPIKeys:            1,
		TotalRequests:            totals.Requests,
		TotalInputTokens:         totals.InputTokens,
		TotalOutputTokens:        totals.OutputTokens,
		TotalCacheCreationTokens: totals.CacheCreationTokens,
		TotalCacheReadTokens:     totals.CacheReadTokens,
		TotalCost:                totals.TotalCost,
		TotalActualCost:          totals.ActualCost,
		TodayRequests:            todayStats.TodayRequests,
		TodayInputTokens:         todayStats.TodayInputTokens,
		TodayOutputTokens:        todayStats.TodayOutputTokens,
		TodayCacheCreationTokens: todayStats.TodayCacheCreationTokens,
		TodayCacheReadTokens:     todayStats.TodayCacheReadTokens,
		TodayCost:                todayStats.TodayCost,
		TodayActualCost:          todayStats.TodayActualCost,
		Rpm:                      todayStats.Rpm,
		Tpm:                      todayStats.Tpm,
	}
	stats.TotalTokens = stats.TotalInputTokens + stats.TotalOutputTokens +
		stats.TotalCacheCreationTokens + stats.TotalCacheReadTokens
	stats.TodayTokens = stats.TodayInputTokens + stats.TodayOutputTokens +
		stats.TodayCacheCreationTokens + stats.TodayCacheReadTokens
	// AVG 的分母是 COUNT(duration_ms)：一条 duration_ms 全是 NULL 的记录里
	// AVG 返回 NULL 被 COALESCE 折成 0，所以分母为 0 时答案就是 0，不是 NaN。
	// 直接做除法会让空 key 的 JSON 出现 NaN（encoding/json 直接报错）。
	if totals.DurationNonNullCount > 0 {
		stats.AverageDurationMs = float64(totals.DurationSum) / float64(totals.DurationNonNullCount)
	}
	return stats, true
}

// GetUserUsageTrendByUserID returns per-user usage trend.
func (s *UsageService) GetUserUsageTrendByUserID(ctx context.Context, userID int64, startTime, endTime time.Time, granularity string) ([]usagestats.TrendDataPoint, error) {
	trend, err := s.usageRepo.GetUserUsageTrendByUserID(ctx, userID, startTime, endTime, granularity)
	if err != nil {
		return nil, fmt.Errorf("get user usage trend: %w", err)
	}
	return trend, nil
}

// GetUsageTrendWithFilters returns trend data using the shared usage filter shape.
func (s *UsageService) GetUsageTrendWithFilters(ctx context.Context, startTime, endTime time.Time, granularity string, filters usagestats.UsageLogFilters) ([]usagestats.TrendDataPoint, error) {
	type usageTrendWithFiltersRepo interface {
		GetUsageTrendWithUsageFilters(ctx context.Context, startTime, endTime time.Time, granularity string, filters usagestats.UsageLogFilters) ([]usagestats.TrendDataPoint, error)
	}
	if filterRepo, ok := s.usageRepo.(usageTrendWithFiltersRepo); ok {
		trend, err := filterRepo.GetUsageTrendWithUsageFilters(ctx, startTime, endTime, granularity, filters)
		if err != nil {
			return nil, fmt.Errorf("get usage trend with filters: %w", err)
		}
		return trend, nil
	}
	trend, err := s.usageRepo.GetUsageTrendWithFilters(ctx, startTime, endTime, granularity, filters.UserID, filters.APIKeyID, filters.AccountID, filters.GroupID, filters.Model, filters.RequestType, filters.Stream, filters.BillingType)
	if err != nil {
		return nil, fmt.Errorf("get usage trend with filters: %w", err)
	}
	return trend, nil
}

// GetUserModelStats returns per-user model usage stats.
func (s *UsageService) GetUserModelStats(ctx context.Context, userID int64, startTime, endTime time.Time) ([]usagestats.ModelStat, error) {
	stats, err := s.usageRepo.GetUserModelStats(ctx, userID, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get user model stats: %w", err)
	}
	return stats, nil
}

// GetModelStatsWithFiltersBySource returns model stats using the shared usage filter shape.
func (s *UsageService) GetModelStatsWithFiltersBySource(ctx context.Context, startTime, endTime time.Time, filters usagestats.UsageLogFilters, modelSource string) ([]usagestats.ModelStat, error) {
	normalizedSource := usagestats.NormalizeModelSource(modelSource)
	type modelStatsWithUsageFiltersRepo interface {
		GetModelStatsWithUsageFiltersBySource(ctx context.Context, startTime, endTime time.Time, filters usagestats.UsageLogFilters, source string) ([]usagestats.ModelStat, error)
	}
	if filterRepo, ok := s.usageRepo.(modelStatsWithUsageFiltersRepo); ok {
		stats, err := filterRepo.GetModelStatsWithUsageFiltersBySource(ctx, startTime, endTime, filters, normalizedSource)
		if err != nil {
			return nil, fmt.Errorf("get model stats with filters by source: %w", err)
		}
		return stats, nil
	}
	type modelStatsBySourceRepo interface {
		GetModelStatsWithFiltersBySource(ctx context.Context, startTime, endTime time.Time, userID, apiKeyID, accountID, groupID int64, requestType *int16, stream *bool, billingType *int8, source string) ([]usagestats.ModelStat, error)
	}
	if sourceRepo, ok := s.usageRepo.(modelStatsBySourceRepo); ok {
		stats, err := sourceRepo.GetModelStatsWithFiltersBySource(ctx, startTime, endTime, filters.UserID, filters.APIKeyID, filters.AccountID, filters.GroupID, filters.RequestType, filters.Stream, filters.BillingType, normalizedSource)
		if err != nil {
			return nil, fmt.Errorf("get model stats with filters by source: %w", err)
		}
		return stats, nil
	}
	stats, err := s.usageRepo.GetModelStatsWithFilters(ctx, startTime, endTime, filters.UserID, filters.APIKeyID, filters.AccountID, filters.GroupID, filters.RequestType, filters.Stream, filters.BillingType)
	if err != nil {
		return nil, fmt.Errorf("get model stats with filters: %w", err)
	}
	return stats, nil
}

// GetGroupStatsWithFilters returns group stats using the shared usage filter shape.
func (s *UsageService) GetGroupStatsWithFilters(ctx context.Context, startTime, endTime time.Time, filters usagestats.UsageLogFilters) ([]usagestats.GroupStat, error) {
	type groupStatsWithUsageFiltersRepo interface {
		GetGroupStatsWithUsageFilters(ctx context.Context, startTime, endTime time.Time, filters usagestats.UsageLogFilters) ([]usagestats.GroupStat, error)
	}
	if filterRepo, ok := s.usageRepo.(groupStatsWithUsageFiltersRepo); ok {
		stats, err := filterRepo.GetGroupStatsWithUsageFilters(ctx, startTime, endTime, filters)
		if err != nil {
			return nil, fmt.Errorf("get group stats with filters: %w", err)
		}
		return stats, nil
	}
	stats, err := s.usageRepo.GetGroupStatsWithFilters(ctx, startTime, endTime, filters.UserID, filters.APIKeyID, filters.AccountID, filters.GroupID, filters.RequestType, filters.Stream, filters.BillingType)
	if err != nil {
		return nil, fmt.Errorf("get group stats with filters: %w", err)
	}
	return stats, nil
}

// GetAPIKeyModelStats returns per-model usage stats for a specific API Key.
//
// Fast path: whole days already published into usage_key_model_daily answer the
// middle of the window without touching usage_logs; only the two partial
// boundary days (and today) are read from usage_logs. The raw query this
// replaces re-aggregates every row in the window — measured 25,469 ms over
// 5,166,514 rows on production for a 9.2M-row key.
//
// The rollup path is only taken when it can reproduce the raw grouping exactly:
// same requested-model expression, same nine columns, same account_cost
// formula. Any gap (rollup disabled, not backfilled far enough back, unusual
// window) leaves the boundary days to the raw scan, which is what it always did.
func (s *UsageService) GetAPIKeyModelStats(ctx context.Context, apiKeyID int64, startTime, endTime time.Time, requestTimezone ...string) ([]usagestats.ModelStat, error) {
	if stats, ok := s.apiKeyModelStatsFromRollup(ctx, apiKeyID, startTime, endTime, firstTimezone(requestTimezone)); ok {
		return stats, nil
	}
	stats, err := s.usageRepo.GetModelStatsWithFilters(ctx, startTime, endTime, 0, apiKeyID, 0, 0, nil, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("get api key model stats: %w", err)
	}
	return stats, nil
}

// apiKeyModelStatsFromRollup 用 model 日汇总表回答 GetAPIKeyModelStats。
func (s *UsageService) apiKeyModelStatsFromRollup(ctx context.Context, apiKeyID int64, startTime, endTime time.Time, timezoneName string) ([]usagestats.ModelStat, bool) {
	if apiKeyID <= 0 || startTime.IsZero() || endTime.IsZero() || !endTime.After(startTime) {
		return nil, false
	}
	reader := s.keyModelDaily
	if reader == nil {
		return nil, false
	}
	usable, err := reader.RollupUsable(ctx)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key model daily rollup usability check failed, falling back to raw scan: %v", err)
		return nil, false
	}
	if !usable {
		return nil, false
	}
	points, err := reader.ModelPoints(ctx, apiKeyID, startTime, endTime, timezone.Now(), timezoneName)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key model daily rollup read failed, falling back to raw scan: %v", err)
		return nil, false
	}
	stats := make([]usagestats.ModelStat, 0, len(points))
	for _, p := range points {
		stats = append(stats, usagestats.ModelStat{
			Model:               p.Model,
			Requests:            p.Requests,
			InputTokens:         p.InputTokens,
			OutputTokens:        p.OutputTokens,
			CacheCreationTokens: p.CacheCreationTokens,
			CacheReadTokens:     p.CacheReadTokens,
			TotalTokens:         p.TotalTokens,
			Cost:                p.TotalCost,
			ActualCost:          p.ActualCost,
			AccountCost:         p.AccountCost,
		})
	}
	return stats, true
}

// GetAPIKeyDailyUsage returns daily usage stats for a user's API key.
//
// userID is validated by the caller (the handler proves the key belongs to the
// requesting user) but is deliberately NOT passed into the trend query. Adding
// it as a second predicate gives the planner a competing single-column index
// (idx_usage_logs_user_id) and it picks that one, which on a large key means
// reading the whole user's history instead of one key's — measured 8.9s vs 4.9s
// for the same 5.7M-row key. api_key_id alone is both sufficient and selective.
//
// Fast path: the pre-aggregated usage_key_daily rollup answers this in one index
// scan when the whole window is covered. On production the hottest keys hold
// 2.4M–5.7M rows, and grouping them into ~30 daily points cost 4769 ms with a
// 139 MB external merge; the rollup returns the same numbers in well under a
// millisecond. Any window the rollup cannot express (unusual bounds, rollup
// disabled or not yet backfilled) falls through to the original query below, so
// the response is never allowed to differ from the raw aggregation.
//
// timezoneName 是本次请求的分日口径（`timezone` 参数解析出的 location 名）。
// 日桶按桶时区存自然日，「名字相等」才允许读桶，否则整窗按请求时区读
// usage_logs —— 这一条必须由调用方传进来，仓储不能自己读全局配置，否则带
// timezone 参数的请求会既错分日口径又错来源（复审反例：71 次 vs 1 次）。
func (s *UsageService) GetAPIKeyDailyUsage(ctx context.Context, userID, apiKeyID int64, startTime, endTime time.Time, requestTimezone ...string) ([]usagestats.APIKeyDailyUsagePoint, error) {
	if points, ok := s.apiKeyDailyUsageFromRollup(ctx, apiKeyID, startTime, endTime, firstTimezone(requestTimezone)); ok {
		return points, nil
	}
	trend, err := s.usageRepo.GetUsageTrendWithFilters(ctx, startTime, endTime, "day", 0, apiKeyID, 0, 0, "", nil, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("get api key daily usage: %w", err)
	}

	points := make([]usagestats.APIKeyDailyUsagePoint, 0, len(trend))
	for _, row := range trend {
		points = append(points, usagestats.APIKeyDailyUsagePoint{
			Date:             row.Date,
			Requests:         row.Requests,
			InputTokens:      row.InputTokens,
			OutputTokens:     row.OutputTokens,
			CacheReadTokens:  row.CacheReadTokens,
			CacheWriteTokens: row.CacheCreationTokens,
			TotalTokens:      row.TotalTokens,
			Cost:             row.Cost,
			ActualCost:       row.ActualCost,
		})
	}
	return points, nil
}

// apiKeyDailyUsageFromRollup 用日汇总表构造按日趋势点。
//
// 返回 ok=false 表示这条请求不该由汇总表答复，调用方走原路径。
//
// 与原查询的语义对齐（两处必须逐字段相同，否则前端图表会跳变）：
//   - 只输出有数据的日子，空日不补零（原查询是 GROUP BY，同样不补零）。
//   - Date 是 TO_CHAR(..., 'YYYY-MM-DD') 的字符串，取本地自然日。
//   - CacheWriteTokens 对应 cache_creation_tokens，CacheReadTokens 对应
//     cache_read_tokens，TotalTokens 是四项之和（含两个 cache 项）——与
//     trend 查询的 SUM(input+output+cache_creation+cache_read) 一致。
//   - Cost/ActualCost 分别取 total_cost / actual_cost。
func (s *UsageService) apiKeyDailyUsageFromRollup(ctx context.Context, apiKeyID int64, startTime, endTime time.Time, timezoneName string) ([]usagestats.APIKeyDailyUsagePoint, bool) {
	if apiKeyID <= 0 {
		return nil, false
	}
	reader := s.keyDailyReader(ctx)
	if reader == nil {
		return nil, false
	}
	now := timezone.Now()
	rows, err := reader.DailyPoints(ctx, apiKeyID, startTime, endTime, now, timezoneName)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key daily rollup trend read failed, falling back to raw scan: %v", err)
		return nil, false
	}
	loc := timezone.Location()
	points := make([]usagestats.APIKeyDailyUsagePoint, 0, len(rows))
	for _, row := range rows {
		totalTokens := row.InputTokens + row.OutputTokens + row.CacheCreationTokens + row.CacheReadTokens
		points = append(points, usagestats.APIKeyDailyUsagePoint{
			Date:             row.Day.In(loc).Format("2006-01-02"),
			Requests:         row.Requests,
			InputTokens:      row.InputTokens,
			OutputTokens:     row.OutputTokens,
			CacheReadTokens:  row.CacheReadTokens,
			CacheWriteTokens: row.CacheCreationTokens,
			TotalTokens:      totalTokens,
			Cost:             row.TotalCost,
			ActualCost:       row.ActualCost,
		})
	}
	return points, true
}

// GetAPIKeyUsageSummary returns the sanitized aggregate counters for one API
// key inside [startTime, endTime).
//
// Callers must verify the API key belongs to the requesting user first; the
// repository query is keyed by api_key_id only (idx_usage_logs_api_key_created_at)
// and deliberately avoids the wider endpoint-breakdown aggregate.
//
// This is the fast path behind the key-usage dialog's totals. Both the totals and
// the daily trend now consult usage_key_daily when the requested window aligns to
// local day boundaries; the raw aggregate below stays as the fallback for any
// other window, so an odd range still returns exactly what it always did.
func (s *UsageService) GetAPIKeyUsageSummary(ctx context.Context, apiKeyID int64, startTime, endTime time.Time, requestTimezone ...string) (*usagestats.APIKeyUsageSummary, error) {
	if summary, ok := s.apiKeyUsageSummaryFromRollup(ctx, apiKeyID, startTime, endTime, firstTimezone(requestTimezone)); ok {
		return summary, nil
	}
	stats, err := s.usageRepo.GetAPIKeyStatsAggregated(ctx, apiKeyID, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get api key usage summary: %w", err)
	}
	return &usagestats.APIKeyUsageSummary{
		Requests:         stats.TotalRequests,
		InputTokens:      stats.TotalInputTokens,
		OutputTokens:     stats.TotalOutputTokens,
		CacheReadTokens:  stats.TotalCacheReadTokens,
		CacheWriteTokens: stats.TotalCacheCreationTokens,
		TotalTokens:      stats.TotalTokens,
		Cost:             stats.TotalCost,
		ActualCost:       stats.TotalActualCost,
	}, nil
}

// apiKeyUsageSummaryFromRollup 用日汇总表答复单 key 的区间汇总。
//
// 只有当窗口两端都落在本地日界上时才可用：日桶无法表达「从某个半天开始」，硬套
// 会少算或多算起止那半天。窗口不整日时回落到原始聚合查询。
//
// timezoneName 是本次请求的分日口径：日桶按桶时区存自然日，名字不等时整窗回落
// raw（仓储内部的 `snapshot.usable` 判据），所以这里必须把请求时区原样下传。
//
// AverageDurationMs 不在 APIKeyUsageSummary 里，所以这里不需要它；但写侧仍然
// 存了 duration_sum/duration_count，便于以后要加平均耗时而不必改表。
func (s *UsageService) apiKeyUsageSummaryFromRollup(ctx context.Context, apiKeyID int64, startTime, endTime time.Time, timezoneName string) (*usagestats.APIKeyUsageSummary, bool) {
	if apiKeyID <= 0 || startTime.IsZero() || endTime.IsZero() || !endTime.After(startTime) {
		return nil, false
	}
	if !onLocalDayBoundary(startTime) || !onLocalDayBoundary(endTime) {
		return nil, false
	}
	reader := s.keyDailyReader(ctx)
	if reader == nil {
		return nil, false
	}
	now := timezone.Now()
	totals, err := reader.TotalsForKeys(ctx, []int64{apiKeyID}, startTime, endTime, now, timezoneName)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key daily rollup summary read failed, falling back to raw scan: %v", err)
		return nil, false
	}
	row, ok := totals[apiKeyID]
	if !ok {
		// 窗口内没有任何用量：返回全零与原始查询的空聚合语义一致。
		return &usagestats.APIKeyUsageSummary{}, true
	}
	totalTokens := row.InputTokens + row.OutputTokens + row.CacheCreationTokens + row.CacheReadTokens
	return &usagestats.APIKeyUsageSummary{
		Requests:         row.Requests,
		InputTokens:      row.InputTokens,
		OutputTokens:     row.OutputTokens,
		CacheReadTokens:  row.CacheReadTokens,
		CacheWriteTokens: row.CacheCreationTokens,
		TotalTokens:      totalTokens,
		Cost:             row.TotalCost,
		ActualCost:       row.ActualCost,
	}, true
}

// firstTimezone 取出可选请求时区的第一个值；不传就是空串（= 服务端配置时区）。
//
// 空串由仓储侧的 resolveRequestTimezone 折成桶时区，所以服务端内部调用不必
// 关心这个参数，而 handler 一定要把真实请求时区传进来。
func firstTimezone(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// onLocalDayBoundary 报告该时刻是否恰好是服务端时区内的零点。
//
// 这是「日桶能表达这个窗口」的判据：起点不在零点，就需要用到半天数据。
func onLocalDayBoundary(t time.Time) bool {
	return t.Equal(timezone.StartOfDayInUserLocation(t, timezone.Name()))
}

// keyDailyReader 返回可用的日汇总读侧；nil 表示该能力未接线或当前不可信任。
//
// 「不可信任」包括：能力没接线、运维把开关关了、表里还没有数据（迁移刚跑完
// 没回填）、或写入时的时区口径与当前配置不一致。任何一种都必须回落到直接扫
// usage_logs 的原路径，绝不能返回可能错位的汇总值。
func (s *UsageService) keyDailyReader(ctx context.Context) UsageKeyDailyReader {
	if s.keyDaily == nil {
		return nil
	}
	usable, err := s.keyDaily.RollupUsable(ctx)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key daily rollup usability check failed: %v", err)
		return nil
	}
	if !usable {
		return nil
	}
	return s.keyDaily
}

// GetBatchAPIKeyUsageStats returns today/total actual_cost for given api keys.
func (s *UsageService) GetBatchAPIKeyUsageStats(ctx context.Context, apiKeyIDs []int64, startTime, endTime time.Time) (map[int64]*usagestats.BatchAPIKeyUsageStats, error) {
	if stats, ok, err := s.batchAPIKeyUsageFromRollup(ctx, apiKeyIDs, startTime, endTime); ok {
		return stats, err
	}
	if s.keyUsage != nil {
		stats, handled, err := s.keyUsage.TryRead(ctx, apiKeyIDs, startTime, endTime)
		if handled {
			return stats, err
		}
	}
	stats, err := s.usageRepo.GetBatchAPIKeyUsageStats(ctx, apiKeyIDs, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get batch api key usage stats: %w", err)
	}
	return stats, nil
}

// batchAPIKeyUsageFromRollup 用日汇总表答复「一批 key 的 today/total」。
//
// ok=false 表示这次请求不该由汇总表答复（能力未接线、汇总表不可信、或时间
// 窗口带了汇总表无法表达的参数），调用方回落到原路径。语义与
// usageLogRepository.GetBatchAPIKeyUsageStats 完全一致：
//   - startTime 为零 → 默认最近 30 天；endTime 为零 → 现在
//   - total  = [startTime, endTime) 内的 actual_cost 合计
//   - today  = [本地今日零点, +∞) 内的 actual_cost 合计（注意是开区间上界，
//     与原始 SQL 的 `created_at >= $4` 相同，因此未来时间戳的行也计入）
//
// 日汇总表按「本地自然日」分桶，所以只有当 startTime 恰好落在本地日界上时
// 才能用它表达 total；否则起点的半天会被多算。这种情况下回落到原路径，
// 宁可慢也不给错数。
func (s *UsageService) batchAPIKeyUsageFromRollup(ctx context.Context, apiKeyIDs []int64, startTime, endTime time.Time) (map[int64]*usagestats.BatchAPIKeyUsageStats, bool, error) {
	reader := s.keyDailyReader(ctx)
	if reader == nil {
		return nil, false, nil
	}
	ids := make([]int64, 0, len(apiKeyIDs))
	seen := make(map[int64]bool, len(apiKeyIDs))
	for _, id := range apiKeyIDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	result := make(map[int64]*usagestats.BatchAPIKeyUsageStats, len(ids))
	for _, id := range ids {
		result[id] = &usagestats.BatchAPIKeyUsageStats{APIKeyID: id}
	}
	if len(ids) == 0 {
		return result, true, nil
	}

	now := timezone.Now()
	start := startTime
	if start.IsZero() {
		start = now.AddDate(0, 0, -30)
	}
	end := endTime
	if end.IsZero() {
		end = now
	}
	// 日桶只能表达整个自然日。起点不在本地日界上的窗口交给原始 SQL。
	if !start.Equal(timezone.StartOfDayInUserLocation(start, timezone.Name())) {
		return nil, false, nil
	}
	today := timezone.Today()
	// 批量接口（管理台/用户 key 列表）没有请求级 timezone 参数，口径就是服务端
	// 配置时区；显式传进去，仓储才不会替调用方猜。
	tzName := timezone.Name()

	totals, err := reader.TotalsForKeys(ctx, ids, start, end, now, tzName)
	if err != nil {
		// 读汇总失败不能变成 500：回落到原始查询即可，但要把原因留痕。
		logger.LegacyPrintf("service.usage", "key daily rollup read failed, falling back to raw scan: %v", err)
		return nil, false, nil
	}
	todayTotals, err := reader.TotalsForKeys(ctx, ids, today, now.AddDate(0, 0, 1), now, tzName)
	if err != nil {
		logger.LegacyPrintf("service.usage", "key daily rollup today read failed, falling back to raw scan: %v", err)
		return nil, false, nil
	}

	for _, id := range ids {
		stats := result[id]
		if row, ok := totals[id]; ok {
			stats.TotalActualCost = row.ActualCost
		}
		// today 只取窗口内今天那一段；TotalsForKeys 已经按窗口裁剪。
		if row, ok := todayTotals[id]; ok {
			stats.TodayActualCost = row.ActualCost
		}
	}
	return result, true, nil
}

// ListWithFilters lists usage logs with admin filters.
func (s *UsageService) ListWithFilters(ctx context.Context, params pagination.PaginationParams, filters usagestats.UsageLogFilters) ([]UsageLog, *pagination.PaginationResult, error) {
	logs, result, err := s.usageRepo.ListWithFilters(ctx, params, filters)
	if err != nil {
		return nil, nil, fmt.Errorf("list usage logs with filters: %w", err)
	}
	return logs, result, nil
}

// GetGlobalStats returns global usage stats for a time range.
func (s *UsageService) GetGlobalStats(ctx context.Context, startTime, endTime time.Time) (*usagestats.UsageStats, error) {
	stats, err := s.usageRepo.GetGlobalStats(ctx, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("get global usage stats: %w", err)
	}
	return stats, nil
}

// GetStatsWithFilters returns usage stats with optional filters.
func (s *UsageService) GetStatsWithFilters(ctx context.Context, filters usagestats.UsageLogFilters) (*usagestats.UsageStats, error) {
	stats, err := s.usageRepo.GetStatsWithFilters(ctx, filters)
	if err != nil {
		return nil, fmt.Errorf("get usage stats with filters: %w", err)
	}
	return stats, nil
}

// AdminUsageStats describes the source of the account cost displayed in the usage summary.
type AdminUsageStats struct {
	usagestats.UsageStats
	CostSource string `json:"cost_source"`
}

func (s *UsageService) GetAdminStatsWithFilters(ctx context.Context, filters usagestats.UsageLogFilters) (*AdminUsageStats, error) {
	// These list-only filters prevent a Key debit from representing a request
	// subset but do not change how the stats endpoint aggregates the ledger.
	ledgerFilters := filters
	ledgerFilters.RequestID = ""
	ledgerFilters.SuccessfulOnly = false
	stats, err := s.GetStatsWithFilters(ctx, ledgerFilters)
	if err != nil || stats == nil {
		return nil, err
	}
	result := &AdminUsageStats{UsageStats: *stats, CostSource: usagestats.AccountCostSourceRequestSnapshot}
	if cost, ok := s.adminUsageAccountKeyCost(ctx, filters); ok {
		result.TotalAccountCost = &cost.Amount
		result.CostSource = cost.Source()
	}
	return result, nil
}

func (s *UsageService) adminUsageAccountKeyCost(ctx context.Context, filters usagestats.UsageLogFilters) (usagestats.AccountDayKeyCost, bool) {
	var cost usagestats.AccountDayKeyCost
	if filters.AccountID <= 0 || filters.UserID > 0 || filters.APIKeyID > 0 || filters.GroupID > 0 ||
		filters.RequestID != "" || filters.SuccessfulOnly || filters.Model != "" || filters.RequestType != nil ||
		filters.Stream != nil || filters.NativeCompactionV2 != nil || filters.BillingType != nil ||
		filters.BillingMode != "" || filters.UpstreamModelMismatch != nil || filters.StartTime == nil || filters.EndTime == nil {
		return cost, false
	}
	reader, ok := s.usageRepo.(accountDailyKeyCostReader)
	if !ok {
		return cost, false
	}
	start, end := *filters.StartTime, *filters.EndTime
	if !start.Before(end) || !start.Equal(GroupUsageTodayStart(start)) || !end.Equal(GroupUsageTodayStart(end)) {
		return cost, false
	}
	byAccount, err := reader.GetAccountDailyKeyCostsBatch(ctx, []int64{filters.AccountID}, start, end)
	if err != nil {
		slog.Warn("admin_usage_key_cost_query_failed", "account_id", filters.AccountID, "error", err)
		return cost, false
	}

	// An absent day leaves the whole summary on the per-request amount. A Key
	// debit can replace that amount only when it covers the entire selection.
	daily := byAccount[filters.AccountID]
	loc := timezone.Location()
	for dayStart := start; dayStart.Before(end); {
		debit, found := daily[GroupUsageDate(dayStart)]
		if !found {
			return cost, false
		}
		cost.Amount += debit.Amount
		cost.Estimated = cost.Estimated || debit.Estimated
		year, month, day := dayStart.In(loc).Date()
		nextDate := time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
		dayStart = UpMonBusinessDayStart(nextDate, loc)
	}
	return cost, !math.IsInf(cost.Amount, 0) && !math.IsNaN(cost.Amount)
}
