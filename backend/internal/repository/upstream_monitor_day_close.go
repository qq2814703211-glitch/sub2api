package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func marshalUpmonDebitBasis(basis *service.UpMonDebitBasis) (*string, error) {
	if basis == nil {
		return nil, nil
	}
	raw, err := json.Marshal(basis)
	if err != nil {
		return nil, err
	}
	encoded := string(raw)
	return &encoded, nil
}

func supportsUpmonDayClose(configured, effective string) bool {
	return strings.TrimSpace(configured) == effective && effective != "Local"
}

func (s *UpMonRefreshStore) loadDayChecks(ctx context.Context, ch *UpmonChannel, timezone, day string, start, end, windowStart time.Time) ([]service.UpMonDayCheck, error) {
	if !start.Before(end) {
		return nil, nil
	}
	rows, err := s.repo.db.QueryContext(ctx, `SELECT d.id, d.revision, k.remote_key_id,
		COALESCE(d.final_value, d.latest_value), d.debit_basis
		FROM upmon_daily d
		LEFT JOIN upmon_remote_keys k ON k.id=d.remote_key_id AND k.channel_id=d.channel_id
		WHERE d.channel_id=$1 AND d.business_day=$2::date AND d.timezone=$3 AND d.currency='USD'
		  AND d.source IN ($4,$5) AND d.completeness='partial' AND d.finalized_at IS NULL
		  AND d.debit_basis->>'raw' IS NOT NULL AND COALESCE(d.final_value, d.latest_value) IS NOT NULL
		  AND d.debit_basis->'token_name_changed' IS DISTINCT FROM 'true'::jsonb
		  AND (d.debit_checked_at IS NULL OR d.debit_checked_at < $9)
		  AND (d.scope='channel' OR (
			  NOT starts_with(k.source_key, $6) AND EXISTS (
				  SELECT 1 FROM upmon_bindings b
				  WHERE b.channel_id=d.channel_id AND b.remote_key_id=d.remote_key_id AND b.started_at < $8
				    AND (b.ended_at IS NULL OR (b.ended_at > $7 AND b.ended_at > b.started_at))
			  )
		  ))
		ORDER BY d.debit_checked_at ASC NULLS FIRST, d.remote_key_id NULLS FIRST, d.id`,
		ch.ID, day, timezone, upmonRefreshSource, UpmonDailySourceRefreshNormalized, service.UpMonProbeSource+":", start, end, windowStart)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var checks []service.UpMonDayCheck
	for rows.Next() {
		check := service.UpMonDayCheck{Day: day}
		var remote sql.NullString
		var amount decimal.Decimal
		var basis []byte
		if err := rows.Scan(&check.ID, &check.Revision, &remote, &amount, &basis); err != nil {
			return nil, err
		}
		if remote.Valid {
			id, err := strconv.ParseInt(remote.String, 10, 64)
			if err != nil || id <= 0 || remote.String != strconv.FormatInt(id, 10) {
				continue
			}
			check.RemoteKeyID = id
		}
		if json.Unmarshal(basis, &check.Basis) == nil && check.Basis.ValidFor(ch.Type, ch.Revision, check.RemoteKeyID > 0, amount) {
			checks = append(checks, check)
		}
	}
	return checks, rows.Err()
}

func (r *UpstreamMonitorRepository) recordClosedDebits(ctx context.Context, channelID int64, result *service.UpMonRefreshResult, attempted time.Time, timezone string, loc *time.Location) error {
	local := attempted.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := day.AddDate(0, 0, -1).Format(time.DateOnly)
	end := service.UpMonBusinessDayStart(day, loc)
	for _, debit := range result.ClosedDebits {
		check := debit.Check
		if check.Day != yesterday || check.Basis.ChannelRevision != result.ChannelRevision {
			continue
		}
		basis := check.Basis
		basis.Raw = debit.Raw
		previous, err := marshalUpmonDebitBasis(&check.Basis)
		if err != nil {
			return err
		}
		closed, err := marshalUpmonDebitBasis(&basis)
		if err != nil {
			return err
		}
		_, err = r.db.ExecContext(ctx, `UPDATE upmon_daily d SET latest_value=$6, final_value=$6,
			observed_through=$7, finalized_at=$8, completeness='complete', null_reason='',
			debit_basis=$9, debit_checked_at=$8, revision=revision+1, updated_at=NOW()
			WHERE d.id=$1 AND d.revision=$2 AND d.channel_id=$3 AND d.business_day=$4::date AND d.timezone=$5
			  AND d.completeness='partial' AND d.finalized_at IS NULL AND d.currency='USD'
			  AND d.source IN ($10,$11) AND d.debit_basis=$12
			  AND (($13='0' AND d.scope='channel') OR ($13<>'0' AND d.scope='remote_key' AND EXISTS (
				  SELECT 1 FROM upmon_remote_keys k
				  WHERE k.id=d.remote_key_id AND k.channel_id=d.channel_id
				    AND k.remote_key_id=$13 AND NOT starts_with(k.source_key, $14)
			  )))`,
			check.ID, check.Revision, channelID, yesterday, timezone, debit.Amount, end, attempted, closed,
			upmonRefreshSource, UpmonDailySourceRefreshNormalized, previous, strconv.FormatInt(check.RemoteKeyID, 10), service.UpMonProbeSource+":")
		if err != nil {
			return err
		}
	}
	if len(result.DayCheckIDs) != 0 {
		// Each planned row consumes one window, even if a shared upstream error cuts the batch short.
		_, err := r.db.ExecContext(ctx, `UPDATE upmon_daily SET debit_checked_at=$5
			WHERE id=ANY($1) AND channel_id=$2 AND business_day=$3::date AND timezone=$4
			  AND completeness='partial' AND finalized_at IS NULL
			  AND (debit_checked_at IS NULL OR debit_checked_at < $5)`,
			pq.Array(result.DayCheckIDs), channelID, yesterday, timezone, attempted)
		return err
	}
	return nil
}
