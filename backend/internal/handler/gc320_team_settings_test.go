//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// gc320SettingsRepo 用原生 SQL 读写真实 settings 表，实现 service.SettingRepository，
// 以便在集成测试里驱动真实的 SettingService（而非用内存假实现绕过）。
type gc320SettingsRepo struct{ db *sql.DB }

func (r gc320SettingsRepo) Get(ctx context.Context, key string) (*service.Setting, error) {
	var v string
	if err := r.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan(&v); err != nil {
		return nil, err
	}
	return &service.Setting{Key: key, Value: v}, nil
}

func (r gc320SettingsRepo) GetValue(ctx context.Context, key string) (string, error) {
	var v string
	err := r.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan(&v)
	return v, err
}

func (r gc320SettingsRepo) Set(ctx context.Context, key, value string) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, key, value)
	return err
}

func (r gc320SettingsRepo) GetMultiple(ctx context.Context, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		var v string
		err := r.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = $1`, k).Scan(&v)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func (r gc320SettingsRepo) SetMultiple(ctx context.Context, settings map[string]string) error {
	for k, v := range settings {
		if err := r.Set(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

func (r gc320SettingsRepo) GetAll(ctx context.Context) (map[string]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (r gc320SettingsRepo) Delete(ctx context.Context, key string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM settings WHERE key = $1`, key)
	return err
}

// newGC320TeamFixtureWithSettings 构造带真实 SettingService 的团队夹具。
func newGC320TeamFixtureWithSettings(t *testing.T) *gc320TeamFixture {
	t.Helper()
	base := newGC320TeamFixture(t)
	settingSvc := service.NewSettingService(gc320SettingsRepo{db: base.db}, nil)
	return newGC320TeamFixtureOpts(t, base.db, settingSvc)
}

// setRawSetting 直接写 settings 表（模拟后台开关落库）。
func (f *gc320TeamFixture) setRawSetting(key, value string) error {
	_, err := f.db.Exec(
		`INSERT INTO settings (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, key, value)
	return err
}

// reloadSettings 让 SettingService 重新读取（GetRawSettings 每次直读库，无缓存，故仅断言非空）。
func (f *gc320TeamFixture) reloadSettings() {
	if f.settings == nil {
		return
	}
	_, _ = f.settings.GetRawSettings(context.Background(), []string{service.SettingKeyTeamsEnabled})
}

// deleteRawSetting 删除 settings 行，用于把「缺省」状态还原。
func (f *gc320TeamFixture) deleteRawSetting(key string) error {
	_, err := f.db.Exec(`DELETE FROM settings WHERE key = $1`, key)
	return err
}
