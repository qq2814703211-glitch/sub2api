package repository

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const channelMonitorV3LiveBucketWidth = 5 * time.Minute
const channelMonitorV3LiveWindow = 90 * time.Minute

// applyLiveTail runs on the scoped matrix before loading or applying probes.
// The filter is the requested window. The matrix carries the watermark that
// bounded its rollup read. Replace the entire bucket that straddles that
// watermark so concurrent aggregation and partial rollups cannot double count
// raw events. The watermark and range totals still describe the rollup read.
func (f channelMonitorV3ProbeFallback) applyLiveTail(
	ctx context.Context,
	matrix *service.ChannelMonitorV2Matrix,
	filter service.ChannelMonitorV2Filter,
	bucketMinutes int,
	admin bool,
) error {
	if matrix == nil || bucketMinutes != int(channelMonitorV3LiveBucketWidth/time.Minute) || f.scope.Empty() {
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
	tail := channelMonitorV3LiveTail{
		filter: filter, cfg: cfg, groupBy: matrix.GroupBy,
		start: start.UTC().Truncate(channelMonitorV3LiveBucketWidth), end: end,
		rows: map[channelMonitorV2MatrixKey]map[time.Time]*channelMonitorV3LiveBucket{},
	}
	if err := tail.loadUsage(ctx, tx, args); err != nil {
		return fmt.Errorf("read channel monitor v3 live usage: %w", err)
	}
	if err := tail.loadErrors(ctx, tx, args); err != nil {
		return fmt.Errorf("read channel monitor v3 live errors: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish channel monitor v3 live tail: %w", err)
	}
	tail.apply(matrix, admin)
	return nil
}

func channelMonitorV3LiveTailBounds(filter service.ChannelMonitorV2Filter, through, now time.Time) (time.Time, time.Time) {
	start := filter.Start.UTC()
	end := filter.End.UTC()
	if lower := end.Add(-channelMonitorV3LiveWindow); lower.After(start) {
		start = lower
	}
	if bucket := through.UTC().Truncate(channelMonitorV3LiveBucketWidth); bucket.After(start) {
		start = bucket
	}
	if now.Before(end) {
		end = now.UTC()
	}
	return start, end
}

type channelMonitorV3LiveBucket struct {
	metrics   *metricAccumulator
	groupName string
	ignored   int64
}

type channelMonitorV3LiveTail struct {
	filter  service.ChannelMonitorV2Filter
	cfg     service.ChannelMonitorV2Config
	groupBy service.ChannelMonitorV2GroupBy
	start   time.Time
	end     time.Time
	rows    map[channelMonitorV2MatrixKey]map[time.Time]*channelMonitorV3LiveBucket
}

func (tail channelMonitorV3LiveTail) bucket(at time.Time, fact channelMonitorV2Fact) *channelMonitorV3LiveBucket {
	if !channelMonitorV2ModelSelected(tail.filter, tail.cfg, fact.Platform, fact.Model) {
		return nil
	}
	key := channelMonitorV2MatrixDimensionKey(tail.groupBy, tail.cfg, fact.Platform, fact.GroupID, fact.Model)
	if tail.rows[key] == nil {
		tail.rows[key] = map[time.Time]*channelMonitorV3LiveBucket{}
	}
	start := at.UTC().Truncate(channelMonitorV3LiveBucketWidth)
	bucket := tail.rows[key][start]
	if bucket == nil {
		bucket = &channelMonitorV3LiveBucket{metrics: newMetricAccumulator(), groupName: fact.GroupName}
		tail.rows[key][start] = bucket
	}
	return bucket
}

// Use the rollup's distinct count per minute and dimension. Stage the matching
// rows once to compute both usage totals and latency histogram counts.
const channelMonitorV3LiveUsageSQL = `
WITH usage AS MATERIALIZED (
    SELECT date_trunc('minute', ul.created_at) AS minute,
           ` + channelMonitorV2PlatformSQL + ` AS platform, ul.group_id, COALESCE(g.name, '') AS group_name,
           ` + channelMonitorV2ModelSQL + ` AS model,
           COALESCE(NULLIF(ul.request_id, ''), 'usage:' || ul.id::text) AS request_id,
           ` + channelMonitorV2UsageRequestTypeSQL + ` AS count_request,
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

func (tail channelMonitorV3LiveTail) loadUsage(ctx context.Context, tx *sql.Tx, args []any) error {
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
		bucket := tail.bucket(at, fact)
		if bucket == nil {
			continue
		}
		bucket.metrics.addFact(fact)
		if histogram.Count > 0 {
			bucket.metrics.addHistogram(histogram)
		}
	}
	return rows.Err()
}

// Pick the latest qualifying entry per request within the read window.
// Aggregate the same categories as the minute rollup in PostgreSQL.
const channelMonitorV3LiveErrorsSQL = `
WITH dedup AS (
    SELECT DISTINCT ON (` + channelMonitorV2ErrorRequestKeySQL + `)
           date_bin('5 minutes', current_error.created_at, ` + channelMonitorV2DateBinOrigin + `) AS bucket_start,
           error_scope.platform, current_error.group_id, COALESCE(g.name, '') AS group_name,
           ` + channelMonitorV2ErrorModelSQL + ` AS model, ` + channelMonitorV2ErrorClassificationFieldsSQL + `
    FROM ops_error_logs current_error ` + channelMonitorV2ErrorPlatformJoinsSQL + `
    WHERE current_error.created_at >= $1 AND current_error.created_at < $2 AND current_error.group_id = ANY($3::bigint[])
      AND error_scope.platform = ANY($4::text[])
      AND NOT current_error.is_count_tokens
      AND (COALESCE(current_error.status_code, 0) >= 400 OR current_error.error_type = 'cyber_policy')
      AND ` + channelMonitorV2ErrorProbeExcludeSQL + `
    ORDER BY ` + channelMonitorV2ErrorRequestKeySQL + `, current_error.created_at DESC, current_error.id DESC
), classified AS (
    SELECT *, ` + channelMonitorV2ErrorCategorySQL + ` AS category FROM dedup
)
SELECT bucket_start, platform, group_id, group_name, model,
       COUNT(*), COUNT(*) FILTER (WHERE upstream_affected), SUM(upstream_attempts),
       COUNT(*) FILTER (WHERE category = ANY($5::text[]))
FROM classified
GROUP BY bucket_start, platform, group_id, group_name, model`

func (tail channelMonitorV3LiveTail) loadErrors(ctx context.Context, tx *sql.Tx, args []any) error {
	ignoredCategories := service.ChannelMonitorV2EffectiveIgnoredErrorCategories(tail.cfg)
	rows, err := tx.QueryContext(ctx, channelMonitorV3LiveErrorsSQL, append(args, pq.Array(ignoredCategories))...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var at time.Time
		var fact channelMonitorV2Fact
		var ignored int64
		if err := rows.Scan(&at, &fact.Platform, &fact.GroupID, &fact.GroupName, &fact.Model,
			&fact.Errors, &fact.UpstreamAffected, &fact.UpstreamAttempts, &ignored); err != nil {
			return err
		}
		if bucket := tail.bucket(at, fact); bucket != nil {
			bucket.metrics.addFact(fact)
			bucket.ignored += ignored
		}
	}
	return rows.Err()
}

func (tail channelMonitorV3LiveTail) apply(matrix *service.ChannelMonitorV2Matrix, admin bool) {
	rowIndices := make(map[channelMonitorV2MatrixKey]int, len(matrix.Items))
	for i, row := range matrix.Items {
		key := channelMonitorV2MatrixKey{platform: row.Platform, model: row.Model}
		if row.GroupID != nil {
			key.groupID = *row.GroupID
		}
		rowIndices[key] = i
		// Deduplication can move the last real request out of a partial bucket.
		// Remove every recomputed point so an empty result can use probe fallback.
		matrix.Items[i].Buckets = slices.DeleteFunc(row.Buckets, func(point service.ChannelMonitorV2TrendPoint) bool {
			return !point.BucketStart.Before(tail.start) && point.BucketStart.Before(tail.end)
		})
	}
	for key, timeline := range tail.rows {
		i, exists := rowIndices[key]
		for start, bucket := range timeline {
			metrics := bucket.metrics.metric(channelMonitorV3LiveBucketWidth.Minutes(), admin)
			if metrics.RequestCount == 0 {
				continue
			}
			if !exists {
				i, exists = len(matrix.Items), true
				row := service.ChannelMonitorV2MatrixRow{Platform: key.platform, Model: key.model}
				if key.groupID > 0 {
					groupID := key.groupID
					row.GroupID, row.GroupName = &groupID, bucket.groupName
				}
				row.Health = service.ChannelMonitorV2HealthForWithThresholds(row.Metrics, tail.cfg.HealthThresholds)
				matrix.Items = append(matrix.Items, row)
			}
			applyIgnoredErrors(&metrics, bucket.ignored)
			point := service.ChannelMonitorV2TrendPoint{
				BucketStart: start, Metrics: metrics, Source: service.ChannelMonitorBucketSourceReal,
				Health: service.ChannelMonitorV2HealthForWithThresholds(metrics, tail.cfg.HealthThresholds),
			}
			row := &matrix.Items[i]
			j := sort.Search(len(row.Buckets), func(j int) bool { return !row.Buckets[j].BucketStart.Before(start) })
			if j < len(row.Buckets) && row.Buckets[j].BucketStart.Equal(start) {
				row.Buckets[j] = point
			} else {
				row.Buckets = slices.Insert(row.Buckets, j, point)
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
