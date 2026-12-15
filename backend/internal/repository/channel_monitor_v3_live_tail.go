package repository

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const channelMonitorV3LiveBucket = 5 * time.Minute
const channelMonitorV3LiveWindow = 90 * time.Minute

// applyLiveTail runs on the scoped matrix before probe fallback. Use the
// matrix's watermark and reread the whole bucket that straddles it, so a
// partial rollup, a concurrent rollup, and an older probe cannot double count
// any of the raw events. The watermark and range totals describe the rollups.
func (f channelMonitorV3ProbeFallback) applyLiveTail(
	ctx context.Context,
	matrix *service.ChannelMonitorV2Matrix,
	filter service.ChannelMonitorV2Filter,
	bucketMinutes int,
	admin bool,
) error {
	if matrix == nil || time.Duration(bucketMinutes)*time.Minute != channelMonitorV3LiveBucket || f.scope.Empty() {
		return nil
	}
	start, end := channelMonitorV3LiveTailBounds(filter, matrix.Coverage.DataThrough, time.Now())
	if !start.Before(end) {
		return nil
	}
	cfg := v3BoardConfig(f.scope)
	groupIDs := configuredChannelMonitorV2GroupIDs(filter, cfg)
	platforms := channelMonitorV2EnabledPlatforms(cfg)
	if len(filter.Platforms) > 0 {
		platforms = intersectStrings(platforms, filter.Platforms)
	}
	if len(groupIDs) == 0 || len(platforms) == 0 {
		return nil
	}

	tx, err := f.repo.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return fmt.Errorf("begin channel monitor v3 live tail: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	args := []any{start, end, pq.Array(groupIDs), pq.Array(platforms)}
	buckets := make(channelMonitorV3LiveBuckets)
	if err := loadChannelMonitorV3LiveUsage(ctx, tx, args, buckets); err != nil {
		return fmt.Errorf("read channel monitor v3 live usage: %w", err)
	}
	if err := loadChannelMonitorV3LiveErrors(ctx, tx, args, cfg, buckets); err != nil {
		return fmt.Errorf("read channel monitor v3 live errors: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish channel monitor v3 live tail: %w", err)
	}
	applyChannelMonitorV3LiveBuckets(matrix, filter, cfg, buckets, admin)
	return nil
}

func channelMonitorV3LiveTailBounds(filter service.ChannelMonitorV2Filter, through, now time.Time) (time.Time, time.Time) {
	start := filter.Start.UTC()
	end := filter.End.UTC()
	if lower := end.Add(-channelMonitorV3LiveWindow); lower.After(start) {
		start = lower
	}
	if bucket := through.UTC().Truncate(channelMonitorV3LiveBucket); bucket.After(start) {
		start = bucket
	}
	if now.Before(end) {
		end = now.UTC()
	}
	return start, end
}

type channelMonitorV3LiveBucketKey struct {
	start    time.Time
	groupID  int64
	platform string
	model    string
}

type channelMonitorV3LiveBucketData struct {
	metrics   *metricAccumulator
	groupName string
	ignored   int64
}

type channelMonitorV3LiveBuckets map[channelMonitorV3LiveBucketKey]*channelMonitorV3LiveBucketData

func (b channelMonitorV3LiveBuckets) bucket(at time.Time, fact channelMonitorV2Fact) *channelMonitorV3LiveBucketData {
	key := channelMonitorV3LiveBucketKey{start: at.UTC().Truncate(channelMonitorV3LiveBucket), groupID: fact.GroupID, platform: fact.Platform, model: fact.Model}
	bucket := b[key]
	if bucket == nil {
		bucket = &channelMonitorV3LiveBucketData{metrics: newMetricAccumulator(), groupName: fact.GroupName}
		b[key] = bucket
	}
	return bucket
}

// Success counts are distinct within each minute and dimension, just like the
// V2 rollup. Histogram bounds and cache inputs use that same rollup's rules.
const channelMonitorV3LiveUsageSQL = `
WITH usage AS MATERIALIZED (
    SELECT date_trunc('minute', ul.created_at) AS minute,
           ` + channelMonitorV2PlatformSQL + ` AS platform, ul.group_id, g.name AS group_name,
           ` + channelMonitorV2ModelSQL + ` AS model,
           COALESCE(NULLIF(ul.request_id, ''), 'usage:' || ul.id::text) AS request_id,
           COALESCE(ul.request_type, 0) NOT IN (4, 6) AS count_request,
           ul.input_tokens, ul.output_tokens, ul.cache_creation_tokens, ul.cache_read_tokens,
           ul.first_token_ms, ul.duration_ms
    FROM usage_logs ul
    LEFT JOIN groups g ON g.id = ul.group_id
    LEFT JOIN accounts a ON a.id = ul.account_id
    WHERE ul.created_at >= $1 AND ul.created_at < $2 AND ul.group_id = ANY($3::bigint[])
      AND ` + usageLogSuccessFilterUL + ` AND ` + usageLogProbeExcludeUL + `
      AND ` + channelMonitorV2PlatformSQL + ` = ANY($4::text[])
)
SELECT minute, platform, group_id, group_name, model,
       COUNT(DISTINCT request_id) FILTER (WHERE count_request),
       SUM(input_tokens), SUM(output_tokens), SUM(cache_creation_tokens), SUM(cache_read_tokens),
       COALESCE(SUM(first_token_ms), 0), COUNT(first_token_ms), COALESCE(SUM(duration_ms), 0), COUNT(duration_ms),
       '' AS metric, 0 AS upper_bound, 0 AS sample_count
FROM usage
GROUP BY minute, platform, group_id, group_name, model
UNION ALL
SELECT minute, platform, group_id, group_name, model,
       0, 0, 0, 0, 0, 0, 0, 0, 0, latency.metric, %s AS upper_bound, COUNT(*)
FROM usage
CROSS JOIN LATERAL (VALUES ('ttft'::text, first_token_ms), ('duration'::text, duration_ms)) latency(metric, value_ms)
WHERE latency.value_ms >= 0
GROUP BY minute, platform, group_id, group_name, model, latency.metric, upper_bound`

func loadChannelMonitorV3LiveUsage(ctx context.Context, tx *sql.Tx, args []any, buckets channelMonitorV3LiveBuckets) error {
	query := fmt.Sprintf(channelMonitorV3LiveUsageSQL, channelMonitorV2HistogramBoundSQL("latency.value_ms"))
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var at time.Time
		var fact channelMonitorV2Fact
		var histogram channelMonitorV2Histogram
		if err := rows.Scan(&at, &fact.Platform, &fact.GroupID, &fact.GroupName, &fact.Model,
			&fact.Success, &fact.Input, &fact.Output, &fact.CacheCreation, &fact.CacheRead,
			&fact.TTFTSum, &fact.TTFTCount, &fact.DurationSum, &fact.DurationCount,
			&histogram.Metric, &histogram.UpperBound, &histogram.Count); err != nil {
			return err
		}
		bucket := buckets.bucket(at, fact)
		bucket.metrics.addFact(fact)
		if histogram.Count > 0 {
			bucket.metrics.addHistogram(histogram)
		}
	}
	return rows.Err()
}

// Pick the latest qualifying entry per request, with the row id breaking
// timestamp ties. Count-tokens requests and the probe agent do not contribute.
const channelMonitorV3LiveErrorsSQL = `
SELECT DISTINCT ON (COALESCE(NULLIF(current_error.request_id, ''), 'error:' || current_error.id::text))
       current_error.created_at, error_scope.platform, current_error.group_id, g.name,
       COALESCE(NULLIF(TRIM(current_error.requested_model), ''), NULLIF(TRIM(current_error.model), ''), 'unknown'),
       COALESCE(current_error.error_type, ''), COALESCE(current_error.error_owner, ''),
       COALESCE(current_error.status_code, 0), COALESCE(current_error.upstream_status_code, 0),
       CASE WHEN error_scope.platform = 'qwen' THEN COALESCE(` + channelMonitorV2DashScopeCodeSQL + `, '') ELSE '' END,
       concat_ws(' ', current_error.error_source, current_error.error_message, current_error.upstream_error_message,
                     current_error.upstream_error_detail, current_error.error_body),
       upstream.attempts,
       (upstream.attempts > 0 OR COALESCE(current_error.error_owner = 'provider', FALSE) OR current_error.upstream_status_code IS NOT NULL)
FROM ops_error_logs current_error ` + channelMonitorV2ErrorPlatformJoinsSQL + `
CROSS JOIN LATERAL (
    SELECT CASE WHEN jsonb_typeof(current_error.upstream_errors) = 'array' THEN jsonb_array_length(current_error.upstream_errors) ELSE 0 END AS attempts
) upstream
WHERE current_error.created_at >= $1 AND current_error.created_at < $2 AND current_error.group_id = ANY($3::bigint[])
  AND error_scope.platform = ANY($4::text[])
  AND NOT current_error.is_count_tokens
  AND (COALESCE(current_error.status_code, 0) >= 400 OR current_error.error_type = 'cyber_policy')
  AND COALESCE(current_error.user_agent, '') <> '` + service.ProbeUserAgent + `'
ORDER BY COALESCE(NULLIF(current_error.request_id, ''), 'error:' || current_error.id::text), current_error.created_at DESC, current_error.id DESC`

func loadChannelMonitorV3LiveErrors(ctx context.Context, tx *sql.Tx, args []any, cfg service.ChannelMonitorV2Config, buckets channelMonitorV3LiveBuckets) error {
	rows, err := tx.QueryContext(ctx, channelMonitorV3LiveErrorsSQL, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	ignored := service.ChannelMonitorV2EffectiveIgnoredErrorCategories(cfg)
	for rows.Next() {
		var at time.Time
		var fact channelMonitorV2Fact
		var input service.ChannelMonitorV2ErrorInput
		var affected bool
		if err := rows.Scan(&at, &fact.Platform, &fact.GroupID, &fact.GroupName, &fact.Model,
			&input.ErrorType, &input.ErrorOwner, &input.StatusCode, &input.UpstreamStatusCode, &input.VendorCode, &input.Message,
			&fact.UpstreamAttempts, &affected); err != nil {
			return err
		}
		fact.Errors = 1
		if affected {
			fact.UpstreamAffected = 1
		}
		bucket := buckets.bucket(at, fact)
		bucket.metrics.addFact(fact)
		input.Platform = fact.Platform
		if containsString(ignored, service.ClassifyChannelMonitorV2Error(input)) {
			bucket.ignored++
		}
	}
	return rows.Err()
}

func applyChannelMonitorV3LiveBuckets(matrix *service.ChannelMonitorV2Matrix, filter service.ChannelMonitorV2Filter, cfg service.ChannelMonitorV2Config, buckets channelMonitorV3LiveBuckets, admin bool) {
	byRow := map[channelMonitorV2MatrixKey]map[time.Time]*channelMonitorV3LiveBucketData{}
	for key, bucket := range buckets {
		if !channelMonitorV2ModelSelected(filter, cfg, key.platform, key.model) {
			continue
		}
		dim := channelMonitorV2MatrixDimensionKey(matrix.GroupBy, cfg, key.platform, key.groupID, key.model)
		if byRow[dim] == nil {
			byRow[dim] = map[time.Time]*channelMonitorV3LiveBucketData{}
		}
		merged := byRow[dim][key.start]
		if merged == nil {
			merged = &channelMonitorV3LiveBucketData{metrics: newMetricAccumulator(), groupName: bucket.groupName}
			byRow[dim][key.start] = merged
		}
		mergeChannelMonitorV3LiveMetrics(merged.metrics, bucket.metrics)
		merged.ignored += bucket.ignored
	}
	rowIndices := make(map[channelMonitorV2MatrixKey]int, len(matrix.Items))
	for i, row := range matrix.Items {
		key := channelMonitorV2MatrixKey{platform: row.Platform, model: row.Model}
		if row.GroupID != nil {
			key.groupID = *row.GroupID
		}
		rowIndices[key] = i
	}
	for key, timeline := range byRow {
		i, exists := rowIndices[key]
		for start, bucket := range timeline {
			metrics := bucket.metrics.metric(channelMonitorV3LiveBucket.Minutes(), admin)
			if metrics.RequestCount == 0 {
				continue
			}
			if !exists {
				i, exists = len(matrix.Items), true
				row := service.ChannelMonitorV2MatrixRow{Platform: key.platform, Model: key.model}
				if key.groupID > 0 {
					row.GroupID, row.GroupName = &key.groupID, bucket.groupName
				}
				row.Health = service.ChannelMonitorV2HealthForWithThresholds(row.Metrics, cfg.HealthThresholds)
				matrix.Items = append(matrix.Items, row)
			}
			applyIgnoredErrors(&metrics, bucket.ignored)
			point := service.ChannelMonitorV2TrendPoint{
				BucketStart: start, Metrics: metrics, Source: service.ChannelMonitorBucketSourceReal,
				Health: service.ChannelMonitorV2HealthForWithThresholds(metrics, cfg.HealthThresholds),
			}
			row := &matrix.Items[i]
			j := sort.Search(len(row.Buckets), func(j int) bool { return !row.Buckets[j].BucketStart.Before(start) })
			if j < len(row.Buckets) && row.Buckets[j].BucketStart.Equal(start) {
				row.Buckets[j] = point
			} else {
				row.Buckets = append(row.Buckets, point)
				copy(row.Buckets[j+1:], row.Buckets[j:])
				row.Buckets[j] = point
			}
		}
	}
	if len(matrix.Items) > len(rowIndices) {
		sort.Slice(matrix.Items, func(i, j int) bool {
			a, b := matrix.Items[i], matrix.Items[j]
			if a.Platform != b.Platform {
				return a.Platform < b.Platform
			}
			if a.GroupName != b.GroupName {
				return a.GroupName < b.GroupName
			}
			if a.GroupID != nil && b.GroupID != nil && *a.GroupID != *b.GroupID {
				return *a.GroupID < *b.GroupID
			}
			return a.Model < b.Model
		})
	}
}

func mergeChannelMonitorV3LiveMetrics(dst, src *metricAccumulator) {
	dst.addFact(channelMonitorV2Fact{
		Success: src.success, Errors: src.errors, UpstreamAffected: src.upstreamAffected, UpstreamAttempts: src.upstreamAttempts,
		Input: src.input, Output: src.output, CacheRead: src.cacheRead, CacheCreation: src.cacheCreation,
		TTFTSum: src.ttftSum, TTFTCount: src.ttftCount, DurationSum: src.durationSum, DurationCount: src.durationCount,
	})
	for metric, counts := range src.hist {
		for bound, count := range counts {
			dst.addHistogram(channelMonitorV2Histogram{Metric: metric, UpperBound: bound, Count: count})
		}
	}
}
