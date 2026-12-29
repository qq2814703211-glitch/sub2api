package repository

import (
	"context"
	"fmt"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const upmonRefreshIntervalSettingKey = "upstream_monitor_default_refresh_interval_seconds"

// The uncorrelated subquery reads the setting once per statement, including
// when a due-list or lease recheck runs on another server.
var upmonRefreshIntervalSQL = fmt.Sprintf(
	`COALESCE((SELECT CASE WHEN value ~ '^[0-9]{1,10}$' THEN
		CASE WHEN value::bigint BETWEEN 1 AND %d THEN value::integer END
		END FROM settings WHERE key = '%s'), %d)`,
	service.UpMonMaxRefreshIntervalSeconds, upmonRefreshIntervalSettingKey, service.UpMonDefaultRefreshIntervalSeconds,
)

func readUpmonRefreshInterval(ctx context.Context, db sqlExecutor) (int, error) {
	var seconds int
	err := scanSingleRow(ctx, db, `SELECT `+upmonRefreshIntervalSQL, nil, &seconds)
	return seconds, err
}

func (a *UpMonAdminRepositoryAdapter) DefaultRefreshInterval(ctx context.Context) (int, error) {
	return readUpmonRefreshInterval(ctx, a.Upmon.db)
}

func (a *UpMonAdminRepositoryAdapter) SetDefaultRefreshInterval(ctx context.Context, seconds int) error {
	_, err := a.Upmon.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		upmonRefreshIntervalSettingKey, strconv.Itoa(seconds),
	)
	return err
}
