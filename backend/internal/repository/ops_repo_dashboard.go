package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const (
	opsRawLatencyQueryTimeout = 2 * time.Second
	opsRawPeakQueryTimeout    = 1500 * time.Millisecond
)

func (r *opsRepository) GetDashboardOverview(ctx context.Context, filter *service.OpsDashboardFilter) (*service.OpsDashboardOverview, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("nil ops repository")
	}
	if filter == nil {
		return nil, fmt.Errorf("nil filter")
	}
	if filter.StartTime.IsZero() || filter.EndTime.IsZero() {
		return nil, fmt.Errorf("start_time/end_time required")
	}

	mode := filter.QueryMode
	if !mode.IsValid() {
		mode = service.OpsQueryModeRaw
	}

	var overview *service.OpsDashboardOverview
	var err error
	switch mode {
	case service.OpsQueryModePreagg:
		overview, err = r.getDashboardOverviewPreaggregated(ctx, filter)
	case service.OpsQueryModeAuto:
		overview, err = r.getDashboardOverviewPreaggregated(ctx, filter)
		if errors.Is(err, service.ErrOpsPreaggregatedNotPopulated) {
			overview, err = r.getDashboardOverviewRaw(ctx, filter)
		}
	default:
		overview, err = r.getDashboardOverviewRaw(ctx, filter)
	}
	if err != nil {
		return nil, err
	}
	// Percentiles must use individual rates over the entire window, even in
	// preagg mode: hourly percentiles cannot be averaged into window percentiles.
	rateCtx, cancelRate := context.WithTimeout(ctx, opsRawLatencyQueryTimeout)
	defer cancelRate()
	overview.OutputTPS, err = r.queryOutputTPS(rateCtx, filter)
	if err != nil && !isQueryTimeoutErr(err) {
		return nil, err
	}
	return overview, nil
}

func (r *opsRepository) queryOutputTPS(ctx context.Context, filter *service.OpsDashboardFilter) (*service.OpsOutputTPS, error) {
	join, where, args, _ := buildUsageWhere(filter, filter.StartTime.UTC(), filter.EndTime.UTC(), 1)
	query := `
SELECT
 percentile_cont(0.05) WITHIN GROUP (ORDER BY output_tps),
 percentile_cont(0.10) WITHIN GROUP (ORDER BY output_tps),
 percentile_cont(0.50) WITHIN GROUP (ORDER BY output_tps),
 AVG(output_tps),
 COUNT(*)
FROM (
 SELECT ul.output_tokens * 1000.0 / NULLIF(ul.duration_ms, 0) AS output_tps
 FROM usage_logs ul
 ` + join + `
 ` + where + `
 AND ul.output_tokens > 0 AND ul.duration_ms > 0
 AND ul.image_count = 0 AND ul.image_output_tokens = 0
 AND COALESCE(ul.billing_mode, '') <> 'image'
 ` + fmt.Sprintf("AND ul.request_type IN (%d, %d, %d, %d)",
		service.RequestTypeSync, service.RequestTypeStream, service.RequestTypeWSV2, service.RequestTypeCyberBlocked) + `
) rates`
	var stats service.OpsOutputTPS
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&stats.P5, &stats.P10, &stats.P50, &stats.Avg, &stats.SampleCount); err != nil {
		// lib/pq reports query cancellation without wrapping the context error.
		// Preserve deadline vs caller cancellation for the overview's timeout policy.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return &stats, nil
}

func (r *opsRepository) getDashboardOverviewRaw(ctx context.Context, filter *service.OpsDashboardFilter) (*service.OpsDashboardOverview, error) {
	start := filter.StartTime.UTC()
	end := filter.EndTime.UTC()
	degraded := false

	successCount, tokenConsumed, err := r.queryUsageCounts(ctx, filter, start, end)
	if err != nil {
		return nil, err
	}

	latencyCtx, cancelLatency := context.WithTimeout(ctx, opsRawLatencyQueryTimeout)
	duration, ttft, _, err := r.queryUsageLatency(latencyCtx, filter, start, end)
	cancelLatency()
	if err != nil {
		if isQueryTimeoutErr(err) {
			degraded = true
			duration = service.OpsPercentiles{}
			ttft = service.OpsPercentiles{}
		} else {
			return nil, err
		}
	}

	errorTotal, businessLimited, errorCountSLA, slaUnknown, upstreamExcl, upstream429, upstream529, attemptFailures, err := r.queryErrorCounts(ctx, filter, start, end)
	if err != nil {
		return nil, err
	}

	windowSeconds := end.Sub(start).Seconds()
	if windowSeconds <= 0 {
		windowSeconds = 1
	}

	requestCountTotal := successCount + errorTotal
	requestCountSLA := successCount + errorCountSLA

	sla := safeDivideFloat64(float64(successCount), float64(requestCountSLA))
	errorRate := safeDivideFloat64(float64(errorCountSLA), float64(requestCountSLA))
	// 上游错误率沿用基线独立口径：分子为原始行上游失败（排除 429/529），分母为
	// 尝试级 request 数「成功 + 原始行非业务失败尝试」，不混用逻辑终态分母。
	upstreamRequestCount := successCount + attemptFailures
	upstreamErrorRate := safeDivideFloat64(float64(upstreamExcl), float64(upstreamRequestCount))

	qpsCurrent, tpsCurrent, err := r.queryCurrentRates(ctx, filter, end)
	if err != nil {
		if isQueryTimeoutErr(err) {
			degraded = true
		} else {
			return nil, err
		}
	}

	peakCtx, cancelPeak := context.WithTimeout(ctx, opsRawPeakQueryTimeout)
	qpsPeak, tpsPeak, err := r.queryPeakRates(peakCtx, filter, start, end)
	cancelPeak()
	if err != nil {
		if isQueryTimeoutErr(err) {
			degraded = true
		} else {
			return nil, err
		}
	}

	qpsAvg := roundTo1DP(float64(requestCountTotal) / windowSeconds)
	tpsAvg := roundTo1DP(float64(tokenConsumed) / windowSeconds)
	if degraded {
		if qpsCurrent <= 0 {
			qpsCurrent = qpsAvg
		}
		if tpsCurrent <= 0 {
			tpsCurrent = tpsAvg
		}
		if qpsPeak <= 0 {
			qpsPeak = roundTo1DP(math.Max(qpsCurrent, qpsAvg))
		}
		if tpsPeak <= 0 {
			tpsPeak = roundTo1DP(math.Max(tpsCurrent, tpsAvg))
		}
	}

	return &service.OpsDashboardOverview{
		StartTime: start,
		EndTime:   end,
		Platform:  strings.TrimSpace(filter.Platform),
		GroupID:   filter.GroupID,

		SuccessCount:         successCount,
		ErrorCountTotal:      errorTotal,
		BusinessLimitedCount: businessLimited,
		ErrorCountSLA:        errorCountSLA,
		SLAUnknownCount:      slaUnknown,
		SLAOutcomeVersion:    opsSLAOutcomeVersion(),
		RequestCountTotal:    requestCountTotal,
		RequestCountSLA:      requestCountSLA,
		TokenConsumed:        tokenConsumed,

		SLA:                          roundTo4DP(sla),
		ErrorRate:                    roundTo4DP(errorRate),
		UpstreamErrorRate:            roundTo4DP(upstreamErrorRate),
		UpstreamErrorCountExcl429529: upstreamExcl,
		Upstream429Count:             upstream429,
		Upstream529Count:             upstream529,

		QPS: service.OpsRateSummary{
			Current: qpsCurrent,
			Peak:    qpsPeak,
			Avg:     qpsAvg,
		},
		TPS: service.OpsRateSummary{
			Current: tpsCurrent,
			Peak:    tpsPeak,
			Avg:     tpsAvg,
		},

		Duration: duration,
		TTFT:     ttft,
	}, nil
}

type opsDashboardPartial struct {
	successCount         int64
	ttftSampleCount      int64
	errorCountTotal      int64
	businessLimitedCount int64
	errorCountSLA        int64
	slaUnknownCount      int64

	// 口径版本与重算取证：预聚合桶按构建时的规则版本落库，读取时必须区分
	// 「当前版本桶」「可从原始明细证重建的旧桶」「明细已过期、只能保留旧值的桶」。
	// 把三者混成同一份数字，就是让历史值冒充新口径重算结果。
	slaOutcomeVersionSet  bool
	slaOutcomeVersionMin  int
	slaLegacyBucketCount  int64 // 旧版桶且明细已不可证，保留旧值并显式标示
	slaRebuiltBucketCount int64 // 旧版桶且明细可证，已按当前规则从原始明细重建

	// slaAttemptFailureCount 是「尝试级」非业务失败原始行数（status_code>=400 AND
	// NOT is_business_limited），只作为上游错误率（排除 429/529）的分母成分，
	// 与基线 66879ea 独立口径一致；不参与 SLA 的逻辑请求终态。
	slaAttemptFailureCount int64

	upstreamErrorCountExcl429529 int64
	upstream429Count             int64
	upstream529Count             int64

	tokenConsumed int64

	duration service.OpsPercentiles
	ttft     service.OpsPercentiles
}

func (r *opsRepository) getDashboardOverviewPreaggregated(ctx context.Context, filter *service.OpsDashboardFilter) (*service.OpsDashboardOverview, error) {
	if filter == nil {
		return nil, fmt.Errorf("nil filter")
	}

	start := filter.StartTime.UTC()
	end := filter.EndTime.UTC()

	// Stable full-hour range covered by pre-aggregation.
	aggSafeEnd := preaggSafeEnd(end)
	aggFullStart := utcCeilToHour(start)
	aggFullEnd := utcFloorToHour(aggSafeEnd)

	// If there are no stable full-hour buckets, use raw directly (short windows).
	if !aggFullStart.Before(aggFullEnd) {
		return r.getDashboardOverviewRaw(ctx, filter)
	}

	// 1) Pre-aggregated stable segment.
	preaggRows, err := r.listHourlyMetricsRows(ctx, filter, aggFullStart, aggFullEnd)
	if err != nil {
		return nil, err
	}
	if len(preaggRows) == 0 {
		// Distinguish "no data" vs "preagg not populated yet".
		if exists, err := r.rawOpsDataExists(ctx, filter, aggFullStart, aggFullEnd); err == nil && exists {
			return nil, service.ErrOpsPreaggregatedNotPopulated
		}
	}
	preagg, err := r.resolvePreaggSLAVersions(ctx, filter, preaggRows, aggFullStart, aggFullEnd)
	if err != nil {
		return nil, err
	}

	// 2) Raw head/tail fragments (at most ~1 hour each).
	head := opsDashboardPartial{}
	tail := opsDashboardPartial{}

	if start.Before(aggFullStart) {
		part, err := r.queryRawPartial(ctx, filter, start, minTime(end, aggFullStart))
		if err != nil {
			return nil, err
		}
		head = *part
	}
	if aggFullEnd.Before(end) {
		part, err := r.queryRawPartial(ctx, filter, maxTime(start, aggFullEnd), end)
		if err != nil {
			return nil, err
		}
		tail = *part
	}

	// Merge counts.
	successCount := preagg.successCount + head.successCount + tail.successCount
	errorTotal := preagg.errorCountTotal + head.errorCountTotal + tail.errorCountTotal
	businessLimited := preagg.businessLimitedCount + head.businessLimitedCount + tail.businessLimitedCount
	errorCountSLA := preagg.errorCountSLA + head.errorCountSLA + tail.errorCountSLA
	slaUnknown := preagg.slaUnknownCount + head.slaUnknownCount + tail.slaUnknownCount

	upstreamExcl := preagg.upstreamErrorCountExcl429529 + head.upstreamErrorCountExcl429529 + tail.upstreamErrorCountExcl429529
	upstream429 := preagg.upstream429Count + head.upstream429Count + tail.upstream429Count
	upstream529 := preagg.upstream529Count + head.upstream529Count + tail.upstream529Count
	// 上游错误率分母：尝试级（成功 + 原始行非业务失败尝试），与基线 66879ea 一致。
	attemptFailures := preagg.slaAttemptFailureCount + head.slaAttemptFailureCount + tail.slaAttemptFailureCount

	// 口径版本与取证标记：三段的版本取最小值（任一段是旧版都如实暴露），
	// 重建/保留计数只来自预聚合稳定段（首尾半小时始终直接读原始明细）。
	slaOutcomeVersion := opsSLAOutcomeVersion()
	for _, part := range []opsDashboardPartial{preagg, head, tail} {
		if part.slaOutcomeVersionSet && part.slaOutcomeVersionMin < slaOutcomeVersion {
			slaOutcomeVersion = part.slaOutcomeVersionMin
		}
	}
	slaLegacyBuckets := preagg.slaLegacyBucketCount
	slaRebuiltBuckets := preagg.slaRebuiltBucketCount

	tokenConsumed := preagg.tokenConsumed + head.tokenConsumed + tail.tokenConsumed

	// Approximate percentiles across segments:
	// - p50/p90/avg: weighted average by success_count
	// - p95/p99/max: max (conservative tail)
	duration := combineApproxPercentiles([]opsPercentileSegment{
		{weight: preagg.successCount, p: preagg.duration},
		{weight: head.successCount, p: head.duration},
		{weight: tail.successCount, p: tail.duration},
	})
	// TTFT segments are weighted by the streaming sample count (rows that
	// actually recorded first_token_ms), not the total success count.
	ttft := combineApproxPercentiles([]opsPercentileSegment{
		{weight: preagg.ttftSampleCount, p: preagg.ttft},
		{weight: head.ttftSampleCount, p: head.ttft},
		{weight: tail.ttftSampleCount, p: tail.ttft},
	})

	windowSeconds := end.Sub(start).Seconds()
	if windowSeconds <= 0 {
		windowSeconds = 1
	}

	requestCountTotal := successCount + errorTotal
	requestCountSLA := successCount + errorCountSLA

	sla := safeDivideFloat64(float64(successCount), float64(requestCountSLA))
	errorRate := safeDivideFloat64(float64(errorCountSLA), float64(requestCountSLA))
	// 上游错误率分母同样是尝试级（成功 + 原始行非业务失败尝试），不混用逻辑终态。
	upstreamErrorRate := safeDivideFloat64(float64(upstreamExcl), float64(successCount+attemptFailures))
	degraded := false

	// Keep "current" rates as raw, to preserve realtime semantics.
	qpsCurrent, tpsCurrent, err := r.queryCurrentRates(ctx, filter, end)
	if err != nil {
		if isQueryTimeoutErr(err) {
			degraded = true
		} else {
			return nil, err
		}
	}

	peakCtx, cancelPeak := context.WithTimeout(ctx, opsRawPeakQueryTimeout)
	qpsPeak, tpsPeak, err := r.queryPeakRates(peakCtx, filter, start, end)
	cancelPeak()
	if err != nil {
		if isQueryTimeoutErr(err) {
			degraded = true
		} else {
			return nil, err
		}
	}

	qpsAvg := roundTo1DP(float64(requestCountTotal) / windowSeconds)
	tpsAvg := roundTo1DP(float64(tokenConsumed) / windowSeconds)
	if degraded {
		if qpsCurrent <= 0 {
			qpsCurrent = qpsAvg
		}
		if tpsCurrent <= 0 {
			tpsCurrent = tpsAvg
		}
		if qpsPeak <= 0 {
			qpsPeak = roundTo1DP(math.Max(qpsCurrent, qpsAvg))
		}
		if tpsPeak <= 0 {
			tpsPeak = roundTo1DP(math.Max(tpsCurrent, tpsAvg))
		}
	}

	return &service.OpsDashboardOverview{
		StartTime: start,
		EndTime:   end,
		Platform:  strings.TrimSpace(filter.Platform),
		GroupID:   filter.GroupID,

		SuccessCount:          successCount,
		ErrorCountTotal:       errorTotal,
		BusinessLimitedCount:  businessLimited,
		ErrorCountSLA:         errorCountSLA,
		SLAUnknownCount:       slaUnknown,
		SLAOutcomeVersion:     slaOutcomeVersion,
		SLALegacyBucketCount:  slaLegacyBuckets,
		SLARebuiltBucketCount: slaRebuiltBuckets,
		RequestCountTotal:     requestCountTotal,
		RequestCountSLA:       requestCountSLA,
		TokenConsumed:         tokenConsumed,

		SLA:                          roundTo4DP(sla),
		ErrorRate:                    roundTo4DP(errorRate),
		UpstreamErrorRate:            roundTo4DP(upstreamErrorRate),
		UpstreamErrorCountExcl429529: upstreamExcl,
		Upstream429Count:             upstream429,
		Upstream529Count:             upstream529,

		QPS: service.OpsRateSummary{
			Current: qpsCurrent,
			Peak:    qpsPeak,
			Avg:     qpsAvg,
		},
		TPS: service.OpsRateSummary{
			Current: tpsCurrent,
			Peak:    tpsPeak,
			Avg:     tpsAvg,
		},

		Duration: duration,
		TTFT:     ttft,
	}, nil
}

type opsHourlyMetricsRow struct {
	bucketStart time.Time

	successCount         int64
	ttftSampleCount      int64
	errorCountTotal      int64
	businessLimitedCount int64
	errorCountSLA        int64
	slaUnknownCount      int64
	slaOutcomeVersion    int

	// 尝试级非业务失败原始行数（原始表口径），仅用于上游错误率分母。
	slaAttemptFailureCount int64

	upstreamErrorCountExcl429529 int64
	upstream429Count             int64
	upstream529Count             int64

	tokenConsumed int64

	durationP50 sql.NullInt64
	durationP90 sql.NullInt64
	durationP95 sql.NullInt64
	durationP99 sql.NullInt64
	durationAvg sql.NullFloat64
	durationMax sql.NullInt64

	ttftP50 sql.NullInt64
	ttftP90 sql.NullInt64
	ttftP95 sql.NullInt64
	ttftP99 sql.NullInt64
	ttftAvg sql.NullFloat64
	ttftMax sql.NullInt64
}

func (r *opsRepository) listHourlyMetricsRows(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) ([]opsHourlyMetricsRow, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("nil ops repository")
	}
	if start.IsZero() || end.IsZero() || !start.Before(end) {
		return []opsHourlyMetricsRow{}, nil
	}

	where := "bucket_start >= $1 AND bucket_start < $2"
	args := []any{start.UTC(), end.UTC()}
	idx := 3

	platform := ""
	groupID := (*int64)(nil)
	if filter != nil {
		platform = strings.TrimSpace(strings.ToLower(filter.Platform))
		groupID = filter.GroupID
	}

	switch {
	case groupID != nil && *groupID > 0:
		where += fmt.Sprintf(" AND group_id = $%d", idx)
		args = append(args, *groupID)
		idx++
		if platform != "" {
			where += fmt.Sprintf(" AND platform = $%d", idx)
			args = append(args, platform)
			// idx++ removed - not used after this
		}
	case platform != "":
		where += fmt.Sprintf(" AND platform = $%d AND group_id IS NULL", idx)
		args = append(args, platform)
		// idx++ removed - not used after this
	default:
		where += " AND platform IS NULL AND group_id IS NULL"
	}

	q := `
SELECT
  bucket_start,
  success_count,
  error_count_total,
  business_limited_count,
  error_count_sla,
  sla_unknown_count,
  sla_attempt_failure_count,
  sla_outcome_version,
  upstream_error_count_excl_429_529,
  upstream_429_count,
  upstream_529_count,
  token_consumed,
  duration_p50_ms,
  duration_p90_ms,
  duration_p95_ms,
  duration_p99_ms,
  duration_avg_ms,
  duration_max_ms,
  ttft_p50_ms,
  ttft_p90_ms,
  ttft_p95_ms,
  ttft_p99_ms,
  ttft_avg_ms,
  ttft_max_ms,
  ttft_sample_count
FROM ops_metrics_hourly
WHERE ` + where + `
ORDER BY bucket_start ASC`

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]opsHourlyMetricsRow, 0, 64)
	for rows.Next() {
		var row opsHourlyMetricsRow
		if err := rows.Scan(
			&row.bucketStart,
			&row.successCount,
			&row.errorCountTotal,
			&row.businessLimitedCount,
			&row.errorCountSLA,
			&row.slaUnknownCount,
			&row.slaAttemptFailureCount,
			&row.slaOutcomeVersion,
			&row.upstreamErrorCountExcl429529,
			&row.upstream429Count,
			&row.upstream529Count,
			&row.tokenConsumed,
			&row.durationP50,
			&row.durationP90,
			&row.durationP95,
			&row.durationP99,
			&row.durationAvg,
			&row.durationMax,
			&row.ttftP50,
			&row.ttftP90,
			&row.ttftP95,
			&row.ttftP99,
			&row.ttftAvg,
			&row.ttftMax,
			&row.ttftSampleCount,
		); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// resolvePreaggSLAVersions 读取预聚合稳定段时按口径版本区分三类桶，并把结果
// 汇成 partial：
//
//	当前版本桶（sla_outcome_version == 当前）  → 原样使用；
//	旧版/缺桶且原始明细仍覆盖该小时             → 按当前规则从原始明细逐桶重建；
//	旧版桶且原始明细已不覆盖（保留期已过/被删） → 保留旧值，计入 legacy 并显式标示。
//
// 绝不把「明细已过期」的旧桶冒充成已按新版重算的结果：那种桶的数值仍来自旧口径，
// 只能通过 sla_legacy_bucket_count 暴露，并把响应的口径版本降到旧版号。
func (r *opsRepository) resolvePreaggSLAVersions(ctx context.Context, filter *service.OpsDashboardFilter, rows []opsHourlyMetricsRow, start, end time.Time) (opsDashboardPartial, error) {
	current := opsSLAOutcomeVersion()
	if len(rows) == 0 {
		// 预聚合在整段稳定窗口都没有任何桶：先判原始明细是否整体存在，避免对空窗
		// 逐小时发查询；有原始数据再逐小时重建。
		hasAny, err := r.rawErrorOrUsageExists(ctx, filter, start, end)
		if err != nil {
			return opsDashboardPartial{}, err
		}
		if !hasAny {
			out := aggregateHourlyRows(nil)
			out.slaOutcomeVersionSet = true
			out.slaOutcomeVersionMin = current
			return out, nil
		}
	}
	byBucket := make(map[int64]int, len(rows))
	for i := range rows {
		byBucket[rows[i].bucketStart.UTC().Unix()] = i
	}

	adjusted := make([]opsHourlyMetricsRow, 0, len(rows)+4)
	var rebuilt, legacy int64
	minVersion := current

	hourStart := start.UTC().Truncate(time.Hour)
	hourEnd := end.UTC().Truncate(time.Hour)
	for bucket := hourStart; bucket.Before(hourEnd); bucket = bucket.Add(time.Hour) {
		bucket = bucket.UTC()
		next := bucket.Add(time.Hour)

		idx, ok := byBucket[bucket.Unix()]
		if !ok {
			// 缺桶：只在原始明细确实有该小时数据时按当前口径重建；否则维持空桶。
			row, covered, err := r.rebuildHourRowFromRaw(ctx, filter, bucket, next)
			if err != nil {
				return opsDashboardPartial{}, err
			}
			if covered {
				adjusted = append(adjusted, row)
				rebuilt++
			}
			continue
		}

		row := rows[idx]
		if row.slaOutcomeVersion >= current {
			adjusted = append(adjusted, row)
			continue
		}
		// Only a pre-versioned writer left the attempt column stale. The
		// v1 column already counts raw attempts, independently of SLA.
		if row.slaOutcomeVersion == 0 {
			row.slaAttemptFailureCount = row.errorCountSLA
		}
		covered, err := r.hourlyEvidenceCovers(ctx, filter, bucket, next, row)
		if err != nil {
			return opsDashboardPartial{}, err
		}
		if covered {
			// A v1 refusal affected successes and latency as well as the
			// terminal error, so rebuild both sides from the same scope.
			fresh, ok, err := r.rebuildHourRowFromRaw(ctx, filter, bucket, next)
			if err != nil {
				return opsDashboardPartial{}, err
			}
			if ok {
				adjusted = append(adjusted, fresh)
				rebuilt++
				continue
			}
		}
		adjusted = append(adjusted, row)
		legacy++
		if row.slaOutcomeVersion < minVersion {
			minVersion = row.slaOutcomeVersion
		}
	}

	out := aggregateHourlyRows(adjusted)
	out.slaOutcomeVersionSet = true
	out.slaOutcomeVersionMin = minVersion
	out.slaLegacyBucketCount = legacy
	out.slaRebuiltBucketCount = rebuilt
	return out, nil
}

// rebuildHourRowFromRaw 在缺桶时按原始明细重建整个小时桶（含成功数、token 与
// 延迟/首字延迟分位）；该小时无任何原始数据时返回 covered=false。
func (r *opsRepository) rebuildHourRowFromRaw(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (opsHourlyMetricsRow, bool, error) {
	exists, err := r.rawErrorOrUsageExists(ctx, filter, start, end)
	if err != nil {
		return opsHourlyMetricsRow{}, false, err
	}
	if !exists {
		return opsHourlyMetricsRow{}, false, nil
	}

	successCount, tokenConsumed, err := r.queryUsageCounts(ctx, filter, start, end)
	if err != nil {
		return opsHourlyMetricsRow{}, false, err
	}
	duration, ttft, ttftSample, err := r.queryUsageLatency(ctx, filter, start, end)
	if err != nil {
		if !isQueryTimeoutErr(err) {
			return opsHourlyMetricsRow{}, false, err
		}
	}
	errTotal, bizLimited, errSLA, unknown, upstreamExcl, upstream429, upstream529, attemptFailures, err :=
		r.queryErrorCounts(ctx, filter, start, end)
	if err != nil {
		return opsHourlyMetricsRow{}, false, err
	}

	row := opsHourlyMetricsRow{
		bucketStart:                  start.UTC(),
		successCount:                 successCount,
		ttftSampleCount:              ttftSample,
		errorCountTotal:              errTotal,
		businessLimitedCount:         bizLimited,
		errorCountSLA:                errSLA,
		slaUnknownCount:              unknown,
		slaAttemptFailureCount:       attemptFailures,
		slaOutcomeVersion:            opsSLAOutcomeVersion(),
		upstreamErrorCountExcl429529: upstreamExcl,
		upstream429Count:             upstream429,
		upstream529Count:             upstream529,
		tokenConsumed:                tokenConsumed,
	}
	fillHourlyLatencyColumns(&row, duration, ttft)
	return row, true, nil
}

// Detail retention can expire each side independently. Compare the old usage
// count before excluding refusals. Pre-versioned writers used a different error
// count, so only the presence of their error detail can be checked.
func (r *opsRepository) hourlyEvidenceCovers(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time, row opsHourlyMetricsRow) (bool, error) {
	if row.errorCountTotal > 0 {
		where, args, _ := buildErrorWhere(filter, start, end, 1)
		var n int64
		q := `SELECT COUNT(*) FROM ops_error_logs ` + where + ` AND COALESCE(status_code, 0) >= 400`
		if err := r.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 || (row.slaOutcomeVersion > 0 && n < row.errorCountTotal) {
			return false, nil
		}
	}
	if row.successCount == 0 {
		return true, nil
	}
	join, where, args, _ := buildUsageScope(filter, start, end, 1)
	var n int64
	q := `SELECT COUNT(*) FROM usage_logs ul ` + join + ` ` + where
	if err := r.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return false, err
	}
	return n >= row.successCount, nil
}

// rawErrorOrUsageExists 报告该小时窗口是否存在原始错误或成功日志。
func (r *opsRepository) rawErrorOrUsageExists(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (bool, error) {
	join, where, args, _ := buildUsageWhere(filter, start, end, 1)
	var usageExists bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_logs ul `+join+` `+where+` LIMIT 1)`, args...).Scan(&usageExists); err != nil {
		return false, err
	}
	if usageExists {
		return true, nil
	}
	where, args, _ = buildErrorWhere(filter, start, end, 1)
	var errExists bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ops_error_logs `+where+` LIMIT 1)`, args...).Scan(&errExists); err != nil {
		return false, err
	}
	return errExists, nil
}

// fillHourlyLatencyColumns 把原始分位写进小时桶行，供近似延迟合并使用。
func fillHourlyLatencyColumns(row *opsHourlyMetricsRow, duration, ttft service.OpsPercentiles) {
	setInt := func(dst *sql.NullInt64, v *int) {
		if v != nil {
			*dst = sql.NullInt64{Int64: int64(*v), Valid: true}
		}
	}
	setInt(&row.durationP50, duration.P50)
	setInt(&row.durationP90, duration.P90)
	setInt(&row.durationP95, duration.P95)
	setInt(&row.durationP99, duration.P99)
	if duration.Avg != nil {
		row.durationAvg = sql.NullFloat64{Float64: float64(*duration.Avg), Valid: true}
	}
	setInt(&row.durationMax, duration.Max)
	setInt(&row.ttftP50, ttft.P50)
	setInt(&row.ttftP90, ttft.P90)
	setInt(&row.ttftP95, ttft.P95)
	setInt(&row.ttftP99, ttft.P99)
	if ttft.Avg != nil {
		row.ttftAvg = sql.NullFloat64{Float64: float64(*ttft.Avg), Valid: true}
	}
	setInt(&row.ttftMax, ttft.Max)
}

func aggregateHourlyRows(rows []opsHourlyMetricsRow) opsDashboardPartial {
	out := opsDashboardPartial{}
	if len(rows) == 0 {
		return out
	}

	var (
		p50Sum float64
		p50W   int64
		p90Sum float64
		p90W   int64
		avgSum float64
		avgW   int64
	)
	var (
		ttftP50Sum float64
		ttftP50W   int64
		ttftP90Sum float64
		ttftP90W   int64
		ttftAvgSum float64
		ttftAvgW   int64
	)

	var (
		p95Max *int
		p99Max *int
		maxMax *int

		ttftP95Max *int
		ttftP99Max *int
		ttftMaxMax *int
	)

	for _, row := range rows {
		out.successCount += row.successCount
		out.ttftSampleCount += row.ttftSampleCount
		out.errorCountTotal += row.errorCountTotal
		out.businessLimitedCount += row.businessLimitedCount
		out.errorCountSLA += row.errorCountSLA
		out.slaUnknownCount += row.slaUnknownCount
		out.slaAttemptFailureCount += row.slaAttemptFailureCount

		out.upstreamErrorCountExcl429529 += row.upstreamErrorCountExcl429529
		out.upstream429Count += row.upstream429Count
		out.upstream529Count += row.upstream529Count

		out.tokenConsumed += row.tokenConsumed

		if row.successCount > 0 {
			if row.durationP50.Valid {
				p50Sum += float64(row.durationP50.Int64) * float64(row.successCount)
				p50W += row.successCount
			}
			if row.durationP90.Valid {
				p90Sum += float64(row.durationP90.Int64) * float64(row.successCount)
				p90W += row.successCount
			}
			if row.durationAvg.Valid {
				avgSum += row.durationAvg.Float64 * float64(row.successCount)
				avgW += row.successCount
			}
		}

		// TTFT is weighted by ttftSampleCount (streaming rows only), NOT
		// successCount: first_token_ms is recorded only for streaming requests,
		// so weighting by total successes dilutes the merged TTFT figures.
		if row.ttftSampleCount > 0 {
			if row.ttftP50.Valid {
				ttftP50Sum += float64(row.ttftP50.Int64) * float64(row.ttftSampleCount)
				ttftP50W += row.ttftSampleCount
			}
			if row.ttftP90.Valid {
				ttftP90Sum += float64(row.ttftP90.Int64) * float64(row.ttftSampleCount)
				ttftP90W += row.ttftSampleCount
			}
			if row.ttftAvg.Valid {
				ttftAvgSum += row.ttftAvg.Float64 * float64(row.ttftSampleCount)
				ttftAvgW += row.ttftSampleCount
			}
		}

		if row.durationP95.Valid {
			v := int(row.durationP95.Int64)
			if p95Max == nil || v > *p95Max {
				p95Max = &v
			}
		}
		if row.durationP99.Valid {
			v := int(row.durationP99.Int64)
			if p99Max == nil || v > *p99Max {
				p99Max = &v
			}
		}
		if row.durationMax.Valid {
			v := int(row.durationMax.Int64)
			if maxMax == nil || v > *maxMax {
				maxMax = &v
			}
		}

		if row.ttftP95.Valid {
			v := int(row.ttftP95.Int64)
			if ttftP95Max == nil || v > *ttftP95Max {
				ttftP95Max = &v
			}
		}
		if row.ttftP99.Valid {
			v := int(row.ttftP99.Int64)
			if ttftP99Max == nil || v > *ttftP99Max {
				ttftP99Max = &v
			}
		}
		if row.ttftMax.Valid {
			v := int(row.ttftMax.Int64)
			if ttftMaxMax == nil || v > *ttftMaxMax {
				ttftMaxMax = &v
			}
		}
	}

	// duration
	if p50W > 0 {
		v := int(math.Round(p50Sum / float64(p50W)))
		out.duration.P50 = &v
	}
	if p90W > 0 {
		v := int(math.Round(p90Sum / float64(p90W)))
		out.duration.P90 = &v
	}
	out.duration.P95 = p95Max
	out.duration.P99 = p99Max
	if avgW > 0 {
		v := int(math.Round(avgSum / float64(avgW)))
		out.duration.Avg = &v
	}
	out.duration.Max = maxMax

	// ttft
	if ttftP50W > 0 {
		v := int(math.Round(ttftP50Sum / float64(ttftP50W)))
		out.ttft.P50 = &v
	}
	if ttftP90W > 0 {
		v := int(math.Round(ttftP90Sum / float64(ttftP90W)))
		out.ttft.P90 = &v
	}
	out.ttft.P95 = ttftP95Max
	out.ttft.P99 = ttftP99Max
	if ttftAvgW > 0 {
		v := int(math.Round(ttftAvgSum / float64(ttftAvgW)))
		out.ttft.Avg = &v
	}
	out.ttft.Max = ttftMaxMax

	return out
}

func (r *opsRepository) queryRawPartial(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (*opsDashboardPartial, error) {
	successCount, tokenConsumed, err := r.queryUsageCounts(ctx, filter, start, end)
	if err != nil {
		return nil, err
	}

	latencyCtx, cancelLatency := context.WithTimeout(ctx, opsRawLatencyQueryTimeout)
	duration, ttft, ttftSampleCount, err := r.queryUsageLatency(latencyCtx, filter, start, end)
	cancelLatency()
	if err != nil {
		if isQueryTimeoutErr(err) {
			duration = service.OpsPercentiles{}
			ttft = service.OpsPercentiles{}
			ttftSampleCount = 0
		} else {
			return nil, err
		}
	}

	errorTotal, businessLimited, errorCountSLA, slaUnknown, upstreamExcl, upstream429, upstream529, attemptFailures, err := r.queryErrorCounts(ctx, filter, start, end)
	if err != nil {
		return nil, err
	}

	return &opsDashboardPartial{
		successCount:                 successCount,
		ttftSampleCount:              ttftSampleCount,
		errorCountTotal:              errorTotal,
		businessLimitedCount:         businessLimited,
		errorCountSLA:                errorCountSLA,
		slaUnknownCount:              slaUnknown,
		slaAttemptFailureCount:       attemptFailures,
		upstreamErrorCountExcl429529: upstreamExcl,
		upstream429Count:             upstream429,
		upstream529Count:             upstream529,
		tokenConsumed:                tokenConsumed,
		duration:                     duration,
		ttft:                         ttft,
	}, nil
}

func (r *opsRepository) rawOpsDataExists(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (bool, error) {
	{
		join, where, args, _ := buildUsageWhere(filter, start, end, 1)
		q := `SELECT EXISTS(SELECT 1 FROM usage_logs ul ` + join + ` ` + where + ` LIMIT 1)`
		var exists bool
		if err := r.db.QueryRowContext(ctx, q, args...).Scan(&exists); err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}

	{
		where, args, _ := buildErrorWhere(filter, start, end, 1)
		q := `SELECT EXISTS(SELECT 1 FROM ops_error_logs ` + where + ` LIMIT 1)`
		var exists bool
		if err := r.db.QueryRowContext(ctx, q, args...).Scan(&exists); err != nil {
			return false, err
		}
		return exists, nil
	}
}

type opsPercentileSegment struct {
	weight int64
	p      service.OpsPercentiles
}

func combineApproxPercentiles(segments []opsPercentileSegment) service.OpsPercentiles {
	weightedInt := func(get func(service.OpsPercentiles) *int) *int {
		var sum float64
		var w int64
		for _, seg := range segments {
			if seg.weight <= 0 {
				continue
			}
			v := get(seg.p)
			if v == nil {
				continue
			}
			sum += float64(*v) * float64(seg.weight)
			w += seg.weight
		}
		if w <= 0 {
			return nil
		}
		out := int(math.Round(sum / float64(w)))
		return &out
	}

	maxInt := func(get func(service.OpsPercentiles) *int) *int {
		var max *int
		for _, seg := range segments {
			v := get(seg.p)
			if v == nil {
				continue
			}
			if max == nil || *v > *max {
				c := *v
				max = &c
			}
		}
		return max
	}

	return service.OpsPercentiles{
		P50: weightedInt(func(p service.OpsPercentiles) *int { return p.P50 }),
		P90: weightedInt(func(p service.OpsPercentiles) *int { return p.P90 }),
		P95: maxInt(func(p service.OpsPercentiles) *int { return p.P95 }),
		P99: maxInt(func(p service.OpsPercentiles) *int { return p.P99 }),
		Avg: weightedInt(func(p service.OpsPercentiles) *int { return p.Avg }),
		Max: maxInt(func(p service.OpsPercentiles) *int { return p.Max }),
	}
}

func preaggSafeEnd(endTime time.Time) time.Time {
	now := time.Now().UTC()
	cutoff := now.Add(-5 * time.Minute)
	if endTime.After(cutoff) {
		return cutoff
	}
	return endTime
}

func utcCeilToHour(t time.Time) time.Time {
	u := t.UTC()
	f := u.Truncate(time.Hour)
	if f.Equal(u) {
		return f
	}
	return f.Add(time.Hour)
}

func utcFloorToHour(t time.Time) time.Time {
	return t.UTC().Truncate(time.Hour)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (r *opsRepository) queryUsageCounts(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (successCount int64, tokenConsumed int64, err error) {
	join, where, args, _ := buildUsageWhere(filter, start, end, 1)

	q := `
SELECT
  COALESCE(COUNT(*), 0) AS success_count,
  COALESCE(SUM(input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens), 0) AS token_consumed
FROM usage_logs ul
` + join + `
` + where

	var tokens sql.NullInt64
	if err := r.db.QueryRowContext(ctx, q, args...).Scan(&successCount, &tokens); err != nil {
		return 0, 0, err
	}
	if tokens.Valid {
		tokenConsumed = tokens.Int64
	}
	return successCount, tokenConsumed, nil
}

func (r *opsRepository) queryUsageLatency(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (duration service.OpsPercentiles, ttft service.OpsPercentiles, ttftSampleCount int64, err error) {
	join, where, args, _ := buildUsageWhere(filter, start, end, 1)
	q := `
SELECT
  percentile_cont(0.50) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL) AS duration_p50,
  percentile_cont(0.90) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL) AS duration_p90,
  percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL) AS duration_p95,
  percentile_cont(0.99) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL) AS duration_p99,
  AVG(duration_ms) FILTER (WHERE duration_ms IS NOT NULL) AS duration_avg,
  MAX(duration_ms) AS duration_max,
  percentile_cont(0.50) WITHIN GROUP (ORDER BY first_token_ms) FILTER (WHERE first_token_ms IS NOT NULL) AS ttft_p50,
  percentile_cont(0.90) WITHIN GROUP (ORDER BY first_token_ms) FILTER (WHERE first_token_ms IS NOT NULL) AS ttft_p90,
  percentile_cont(0.95) WITHIN GROUP (ORDER BY first_token_ms) FILTER (WHERE first_token_ms IS NOT NULL) AS ttft_p95,
  percentile_cont(0.99) WITHIN GROUP (ORDER BY first_token_ms) FILTER (WHERE first_token_ms IS NOT NULL) AS ttft_p99,
  AVG(first_token_ms) FILTER (WHERE first_token_ms IS NOT NULL) AS ttft_avg,
  MAX(first_token_ms) AS ttft_max,
  COUNT(first_token_ms) AS ttft_sample_count
FROM usage_logs ul
` + join + `
` + where

	var dP50, dP90, dP95, dP99 sql.NullFloat64
	var dAvg sql.NullFloat64
	var dMax sql.NullInt64
	var tP50, tP90, tP95, tP99 sql.NullFloat64
	var tAvg sql.NullFloat64
	var tMax sql.NullInt64
	var tCount int64
	if err := r.db.QueryRowContext(ctx, q, args...).Scan(
		&dP50, &dP90, &dP95, &dP99, &dAvg, &dMax,
		&tP50, &tP90, &tP95, &tP99, &tAvg, &tMax, &tCount,
	); err != nil {
		return service.OpsPercentiles{}, service.OpsPercentiles{}, 0, err
	}

	duration.P50 = floatToIntPtr(dP50)
	duration.P90 = floatToIntPtr(dP90)
	duration.P95 = floatToIntPtr(dP95)
	duration.P99 = floatToIntPtr(dP99)
	duration.Avg = floatToIntPtr(dAvg)
	if dMax.Valid {
		v := int(dMax.Int64)
		duration.Max = &v
	}

	ttft.P50 = floatToIntPtr(tP50)
	ttft.P90 = floatToIntPtr(tP90)
	ttft.P95 = floatToIntPtr(tP95)
	ttft.P99 = floatToIntPtr(tP99)
	ttft.Avg = floatToIntPtr(tAvg)
	if tMax.Valid {
		v := int(tMax.Int64)
		ttft.Max = &v
	}

	return duration, ttft, tCount, nil
}

func (r *opsRepository) queryErrorCounts(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (
	errorTotal int64,
	businessLimited int64,
	errorCountSLA int64,
	slaUnknown int64,
	upstreamExcl429529 int64,
	upstream429 int64,
	upstream529 int64,
	attemptFailures int64,
	err error,
) {
	where, args, _ := buildErrorWhere(filter, start, end, 1)

	// 终态计数（SLA 失败 / 未知）按「逻辑请求终态」去重：同一租户同一非空请求标识
	// 在同小时内多条终态只计一次，同小时已有成功 usage 的请求以成功为准（见
	// service.OpsSLAErrorTerminalCTEsSQL）。
	// 「全部错误总数 / 业务限制」保持原始行口径（H02/H03：与 ListErrorLogs 的 total
	// 对齐，不随 SLA 终态去重收窄）。
	// 上游错误率（排除 429/529）沿用独立定义，仍按原始行统计；其分母用「尝试级」
	// 口径（成功 + 原始行 status_code>=400 AND NOT is_business_limited），与基线
	// 66879ea 一致，不混用逻辑终态分母。
	q := `
WITH sla_scoped_errors AS (
  SELECT * FROM ops_error_logs
  ` + where + `
)` + service.OpsSLAErrorTerminalCTEsSQL() + `
SELECT
  a.error_total,
  a.business_limited,
  t.error_sla,
  t.sla_unknown,
  u.upstream_excl,
  u.upstream_429,
  u.upstream_529,
  s.attempt_failures
FROM (
  SELECT
    COALESCE(COUNT(*) FILTER (WHERE ` + opsSLAErrorFailurePredicate() + `), 0) AS error_sla,
    COALESCE(COUNT(*) FILTER (WHERE ` + opsSLAErrorUnknownPredicate() + `), 0) AS sla_unknown
  FROM sla_terminal_errors
) t
CROSS JOIN (
  SELECT
    COALESCE(COUNT(*) FILTER (WHERE COALESCE(status_code, 0) >= 400), 0) AS error_total,
    COALESCE(COUNT(*) FILTER (WHERE COALESCE(status_code, 0) >= 400 AND is_business_limited), 0) AS business_limited
  FROM sla_scoped_errors
) a
CROSS JOIN (
  SELECT
    COALESCE(COUNT(*) FILTER (WHERE error_owner = 'provider' AND NOT is_business_limited AND COALESCE(upstream_status_code, status_code, 0) NOT IN (429, 529)), 0) AS upstream_excl,
    COALESCE(COUNT(*) FILTER (WHERE error_owner = 'provider' AND COALESCE(upstream_status_code, status_code, 0) = 429), 0) AS upstream_429,
    COALESCE(COUNT(*) FILTER (WHERE error_owner = 'provider' AND COALESCE(upstream_status_code, status_code, 0) = 529), 0) AS upstream_529
  FROM sla_scoped_errors
) u
CROSS JOIN (
  -- 基线 66879ea 原 error_sla 谓词（原始行口径），只给上游错误率做分母。
  SELECT COALESCE(COUNT(*) FILTER (WHERE COALESCE(status_code, 0) >= 400 AND NOT is_business_limited), 0) AS attempt_failures
  FROM sla_scoped_errors
) s`

	if err := r.db.QueryRowContext(ctx, q, args...).Scan(
		&errorTotal,
		&businessLimited,
		&errorCountSLA,
		&slaUnknown,
		&upstreamExcl429529,
		&upstream429,
		&upstream529,
		&attemptFailures,
	); err != nil {
		return 0, 0, 0, 0, 0, 0, 0, 0, err
	}
	return errorTotal, businessLimited, errorCountSLA, slaUnknown, upstreamExcl429529, upstream429, upstream529, attemptFailures, nil
}

func (r *opsRepository) queryCurrentRates(ctx context.Context, filter *service.OpsDashboardFilter, end time.Time) (qpsCurrent float64, tpsCurrent float64, err error) {
	windowStart := end.Add(-1 * time.Minute)

	successCount1m, token1m, err := r.queryUsageCounts(ctx, filter, windowStart, end)
	if err != nil {
		return 0, 0, err
	}
	errorCount1m, _, _, _, _, _, _, _, err := r.queryErrorCounts(ctx, filter, windowStart, end)
	if err != nil {
		return 0, 0, err
	}

	qpsCurrent = roundTo1DP(float64(successCount1m+errorCount1m) / 60.0)
	tpsCurrent = roundTo1DP(float64(token1m) / 60.0)
	return qpsCurrent, tpsCurrent, nil
}

func (r *opsRepository) queryPeakRates(ctx context.Context, filter *service.OpsDashboardFilter, start, end time.Time) (qpsPeak float64, tpsPeak float64, err error) {
	usageJoin, usageWhere, usageArgs, next := buildUsageWhere(filter, start, end, 1)
	errorWhere, errorArgs, _ := buildErrorWhere(filter, start, end, next)

	q := `
WITH usage_buckets AS (
  SELECT
    date_trunc('minute', ul.created_at) AS bucket,
    COUNT(*) AS req_cnt,
    COALESCE(SUM(input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens), 0) AS token_cnt
  FROM usage_logs ul
  ` + usageJoin + `
  ` + usageWhere + `
  GROUP BY 1
),
error_buckets AS (
  SELECT date_trunc('minute', created_at) AS bucket, COUNT(*) AS err_cnt
  FROM ops_error_logs
  ` + errorWhere + `
    AND COALESCE(status_code, 0) >= 400
  GROUP BY 1
),
combined AS (
  SELECT COALESCE(u.bucket, e.bucket) AS bucket,
         COALESCE(u.req_cnt, 0) + COALESCE(e.err_cnt, 0) AS total_req,
         COALESCE(u.token_cnt, 0) AS total_tokens
  FROM usage_buckets u
  FULL OUTER JOIN error_buckets e ON u.bucket = e.bucket
)
SELECT
  COALESCE(MAX(total_req), 0) AS max_req_per_min,
  COALESCE(MAX(total_tokens), 0) AS max_tokens_per_min
FROM combined`

	args := append(usageArgs, errorArgs...)

	var maxReqPerMinute, maxTokensPerMinute sql.NullInt64
	if err := r.db.QueryRowContext(ctx, q, args...).Scan(&maxReqPerMinute, &maxTokensPerMinute); err != nil {
		return 0, 0, err
	}
	if maxReqPerMinute.Valid && maxReqPerMinute.Int64 > 0 {
		qpsPeak = roundTo1DP(float64(maxReqPerMinute.Int64) / 60.0)
	}
	if maxTokensPerMinute.Valid && maxTokensPerMinute.Int64 > 0 {
		tpsPeak = roundTo1DP(float64(maxTokensPerMinute.Int64) / 60.0)
	}
	return qpsPeak, tpsPeak, nil
}

func isQueryTimeoutErr(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

func buildUsageWhere(filter *service.OpsDashboardFilter, start, end time.Time, startIndex int) (join string, where string, args []any, nextIndex int) {
	join, where, args, nextIndex = buildUsageScope(filter, start, end, startIndex)
	return join, where + " AND " + service.OpsUsageSuccessSQL, args, nextIndex
}

func buildUsageScope(filter *service.OpsDashboardFilter, start, end time.Time, startIndex int) (join string, where string, args []any, nextIndex int) {
	platform := ""
	groupID := (*int64)(nil)
	if filter != nil {
		platform = strings.TrimSpace(strings.ToLower(filter.Platform))
		groupID = filter.GroupID
	}

	idx := startIndex
	clauses := make([]string, 0, 4)
	args = make([]any, 0, 4)

	args = append(args, start)
	clauses = append(clauses, fmt.Sprintf("ul.created_at >= $%d", idx))
	idx++
	args = append(args, end)
	clauses = append(clauses, fmt.Sprintf("ul.created_at < $%d", idx))
	idx++

	if groupID != nil && *groupID > 0 {
		args = append(args, *groupID)
		clauses = append(clauses, fmt.Sprintf("ul.group_id = $%d", idx))
		idx++
	}
	if platform != "" {
		// Prefer group.platform when available; fall back to account.platform so we don't
		// drop rows where group_id is NULL.
		join = "LEFT JOIN groups g ON g.id = ul.group_id LEFT JOIN accounts a ON a.id = ul.account_id"
		args = append(args, platform)
		clauses = append(clauses, fmt.Sprintf("COALESCE(NULLIF(g.platform,''), a.platform) = $%d", idx))
		idx++
	}

	where = "WHERE " + strings.Join(clauses, " AND ")
	return join, where, args, idx
}

func buildErrorWhere(filter *service.OpsDashboardFilter, start, end time.Time, startIndex int) (where string, args []any, nextIndex int) {
	platform := ""
	groupID := (*int64)(nil)
	if filter != nil {
		platform = strings.TrimSpace(strings.ToLower(filter.Platform))
		groupID = filter.GroupID
	}

	idx := startIndex
	clauses := make([]string, 0, 5)
	args = make([]any, 0, 5)

	args = append(args, start)
	clauses = append(clauses, fmt.Sprintf("created_at >= $%d", idx))
	idx++
	args = append(args, end)
	clauses = append(clauses, fmt.Sprintf("created_at < $%d", idx))
	idx++

	clauses = append(clauses, "is_count_tokens = FALSE")

	if groupID != nil && *groupID > 0 {
		args = append(args, *groupID)
		clauses = append(clauses, fmt.Sprintf("group_id = $%d", idx))
		idx++
	}
	if platform != "" {
		args = append(args, platform)
		clauses = append(clauses, fmt.Sprintf("platform = $%d", idx))
		idx++
	}

	where = "WHERE " + strings.Join(clauses, " AND ")
	return where, args, idx
}

func floatToIntPtr(v sql.NullFloat64) *int {
	if !v.Valid {
		return nil
	}
	n := int(math.Round(v.Float64))
	return &n
}

func safeDivideFloat64(numerator float64, denominator float64) float64 {
	if denominator == 0 {
		return 0
	}
	return numerator / denominator
}

func roundTo1DP(v float64) float64 {
	return math.Round(v*10) / 10
}

func roundTo4DP(v float64) float64 {
	return math.Round(v*10000) / 10000
}
