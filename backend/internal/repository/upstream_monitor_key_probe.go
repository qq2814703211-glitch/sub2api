package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Match the configured HTTPS site authority. The root and its /v1 API base
// describe the same site. Keep this in step with service.UpMonProbeSiteMatches.
const upmonProbeSitePattern = `'^[Hh][Tt][Tt][Pp][Ss]://([A-Za-z0-9.-]+(?::[0-9]+)?|\[[A-Fa-f0-9:.]+\](?::[0-9]+)?)(?:/v1)?/?$'`

const upmonProbeTargetColumns = `
	a.id AS account_id, b.id AS binding_id, c.id AS channel_id, g.id AS group_id, k.id AS key_id,
	c.site_url, k.source_key, g.name AS group_name, c.timezone, g.effective_base_ratio, c.revision AS channel_revision`

// The group name on the local key comes from the API-key billing response.
// Matching the fingerprint verifies the account credential against that key.
const upmonProbeTargetJoin = `
	FROM upmon_bindings b
	JOIN upmon_channels c ON c.id = b.channel_id
	JOIN upmon_groups g ON g.id = b.group_id AND g.channel_id = c.id
	JOIN upmon_remote_keys k ON k.id = b.remote_key_id AND k.channel_id = c.id
	JOIN accounts a ON a.id = b.account_id
	WHERE b.ended_at IS NULL AND b.started_at <= $2
		AND c.type = 'sub2api' AND c.monitor_enabled
		AND g.status = 'active' AND g.pinned AND g.remote_group_id IS NULL
		AND btrim(g.name) <> '' AND g.stable_key = 'name:' || g.name
		AND g.rate_source = $1 AND b.base_rate_source = $1
		AND a.rate_multiplier > 0 AND a.rate_multiplier = round(g.effective_base_ratio, 4)
		AND k.status = 'active' AND k.remote_key_id = '' AND k.name = g.name
		AND a.status = 'active' AND a.deleted_at IS NULL AND a.type = 'apikey'
		AND a.extra @> '{"upstream_billing_probe_enabled": true}'::jsonb
		AND jsonb_typeof(a.credentials -> 'api_key') = 'string'
		AND btrim(a.credentials ->> 'api_key') <> ''
		AND a.credentials ->> 'api_key' = btrim(a.credentials ->> 'api_key')
		AND k.source_key = $1 || ':' || encode(sha256(convert_to(a.credentials ->> 'api_key', 'UTF8')), 'hex')
		AND lower(substring(c.site_url from ` + upmonProbeSitePattern + `)) =
			lower(substring(a.credentials ->> 'base_url' from ` + upmonProbeSitePattern + `))
		AND (a.credentials ->> 'api_protocol' IS DISTINCT FROM 'adaptive'
			OR NULLIF(btrim(a.credentials #>> '{api_base_urls,chat_completions}'), '') IS NULL
			OR lower(substring(c.site_url from ` + upmonProbeSitePattern + `)) =
				lower(substring(btrim(a.credentials #>> '{api_base_urls,chat_completions}') from ` + upmonProbeSitePattern + `)))`

var (
	errUpmonKeyProbeChanged = errors.New("upmon: key probe target changed")
	errUpmonKeyProbeStale   = errors.New("upmon: key probe observation is stale")
	errUpmonKeyProbeDays    = errors.New("upmon: key probe requires a valid USD amount for today and accepts a confirmed amount for yesterday")
)

func upmonProbeTargetScanFields(target *service.UpMonProbeTarget) []any {
	return []any{
		&target.AccountID, &target.BindingID, &target.ChannelID, &target.GroupID, &target.KeyID,
		&target.SiteURL, &target.KeySource, &target.GroupName, &target.Timezone, &target.Rate, &target.ChannelRevision,
	}
}

func (r *accountRepository) ListDueUpMonKeyProbes(ctx context.Context, now time.Time, limit int) ([]service.UpMonProbeTarget, error) {
	if limit <= 0 {
		return nil, nil
	}
	if r.sql == nil {
		return nil, errors.New("upmon: account repository SQL executor not configured")
	}

	// Rotate a contiguous page of due keys each leader tick. An upstream
	// failure leaves last_seen_at intact and cannot pin that key at the front.
	rows, err := r.sql.QueryContext(ctx, `
		WITH due_keys AS (
			SELECT DISTINCT ON (k.id) `+upmonProbeTargetColumns+upmonProbeTargetJoin+`
				AND (k.last_seen_at IS NULL OR k.last_seen_at +
					COALESCE(NULLIF(GREATEST(c.refresh_interval_seconds, 0), 0), $3) * INTERVAL '1 second' <= $2)
			ORDER BY k.id, a.id
		), ranked AS (
			SELECT *, row_number() OVER (ORDER BY key_id) - 1 AS position, count(*) OVER () AS total
			FROM due_keys
		)
		SELECT account_id, binding_id, channel_id, group_id, key_id, site_url, source_key,
			group_name, timezone, effective_base_ratio, channel_revision
		FROM ranked
		ORDER BY (position + total - (floor(extract(epoch FROM $2::timestamptz) / 60)::bigint * $4::bigint) % total) % total
		LIMIT $4`, service.UpMonProbeSource, now.UTC(), service.UpMonDefaultRefreshIntervalSeconds, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var targets []service.UpMonProbeTarget
	for rows.Next() {
		var target service.UpMonProbeTarget
		if err := rows.Scan(upmonProbeTargetScanFields(&target)...); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

func (r *accountRepository) RecordUpMonKeyProbe(ctx context.Context, target service.UpMonProbeTarget, at time.Time, days map[string]decimal.Decimal) error {
	if at.IsZero() || target.Timezone == "" || target.Timezone == "Local" {
		return errUpmonKeyProbeDays
	}
	loc, err := time.LoadLocation(target.Timezone)
	if err != nil {
		return errUpmonKeyProbeDays
	}
	today := at.In(loc)
	todayDay := today.Format(upmonDayLayout)
	yesterdayDay := today.AddDate(0, 0, -1).Format(upmonDayLayout)
	todayAmount, hasToday := days[todayDay]
	yesterdayAmount, hasYesterday := days[yesterdayDay]
	if !hasToday || todayAmount.IsNegative() || yesterdayAmount.IsNegative() {
		return errUpmonKeyProbeDays
	}
	businessDays := []string{todayDay}
	if hasYesterday {
		businessDays = []string{yesterdayDay, todayDay}
	}
	if len(days) != len(businessDays) {
		return errUpmonKeyProbeDays
	}

	db, ok := r.sql.(upmonDBTX)
	if !ok {
		return errors.New("upmon: account repository database does not support transactions")
	}
	observedAt := at.UTC().Truncate(time.Microsecond)
	return (&UpstreamMonitorRepository{db: db}).channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		var current service.UpMonProbeTarget
		var multiplier decimal.NullDecimal
		var mode string
		var lastSeen sql.NullTime
		var account service.Account
		var credentials, extra []byte
		fields := append(upmonProbeTargetScanFields(&current), &multiplier, &mode, &lastSeen,
			&account.Platform, &account.Type, &account.Status, &credentials, &extra)
		// Account edits and panel refreshes lock these rows in different
		// orders. Retry on a later tick if either writer already holds a lock.
		err := repo.db.QueryRowContext(ctx, `SELECT `+upmonProbeTargetColumns+`,
			c.recharge_multiplier, c.recharge_multiplier_mode, k.last_seen_at, a.platform, a.type, a.status, a.credentials, a.extra `+upmonProbeTargetJoin+`
			AND a.id = $3 AND b.id = $4 AND c.id = $5 AND g.id = $6 AND k.id = $7 AND c.revision = $8
			FOR NO KEY UPDATE OF k NOWAIT
			FOR SHARE OF a, b, c, g NOWAIT`, service.UpMonProbeSource, observedAt,
			target.AccountID, target.BindingID, target.ChannelID, target.GroupID, target.KeyID, target.ChannelRevision).Scan(fields...)
		if errors.Is(err, sql.ErrNoRows) {
			return errUpmonKeyProbeChanged
		}
		if err != nil {
			return err
		}
		if current.SiteURL != target.SiteURL || current.KeySource != target.KeySource || current.Timezone != target.Timezone ||
			current.GroupName != target.GroupName || !current.Rate.Equal(target.Rate) ||
			json.Unmarshal(credentials, &account.Credentials) != nil || json.Unmarshal(extra, &account.Extra) != nil ||
			!service.UpMonProbeAccountMatches(&account, current.SiteURL, current.KeySource) {
			return errUpmonKeyProbeChanged
		}
		if lastSeen.Valid && !observedAt.After(lastSeen.Time) {
			return errUpmonKeyProbeStale
		}

		var configuredMultiplier *decimal.Decimal
		if multiplier.Valid && multiplier.Decimal.IsPositive() {
			configuredMultiplier = &multiplier.Decimal
		}
		appliesMultiplier := configuredMultiplier != nil && !configuredMultiplier.Equal(decimal.NewFromInt(1))
		for _, day := range businessDays {
			amount := days[day]
			normalized := service.UpMonNormalizeSub2Cost(&amount, configuredMultiplier, mode)
			source := service.UpMonProbeSource
			// The channel configuration gives us the observation's multiplier only.
			if day == yesterdayDay && appliesMultiplier && !normalized.IsZero() {
				source = service.UpMonProbeHistoricalRate
			}
			if err := repo.recordKeyProbeDay(ctx, current, day, observedAt, *normalized, source); err != nil {
				return err
			}
		}
		_, err = repo.db.ExecContext(ctx, `UPDATE upmon_remote_keys SET last_seen_at = $2 WHERE id = $1`, target.KeyID, observedAt)
		return err
	})
}

func (r *UpstreamMonitorRepository) recordKeyProbeDay(ctx context.Context, target service.UpMonProbeTarget, day string, at time.Time, amount decimal.Decimal, source string) error {
	var protected bool
	var observed sql.NullTime
	err := r.db.QueryRowContext(ctx, `
		SELECT completeness = 'complete' OR final_value IS NOT NULL OR finalized_at IS NOT NULL, observed_through
		FROM upmon_daily
		WHERE channel_id = $1 AND scope = 'remote_key' AND remote_key_id = $2
			AND timezone = $3 AND business_day = $4::date
		FOR UPDATE`, target.ChannelID, target.KeyID, target.Timezone, day).Scan(&protected, &observed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if protected {
		return nil
	}
	if observed.Valid && !at.After(observed.Time) {
		return errUpmonKeyProbeStale
	}
	_, err = r.recordDaily(ctx, UpmonDailyInput{
		ChannelID: target.ChannelID, RemoteKeyID: &target.KeyID, BusinessDay: day, Timezone: target.Timezone,
		Currency: "USD", LatestValue: &amount, Completeness: UpmonDailyCompletenessPartial,
		ObservedThrough: &at, Source: source,
	})
	return err
}
