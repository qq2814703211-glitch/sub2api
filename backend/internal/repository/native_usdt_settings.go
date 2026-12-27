package repository

import (
	"context"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// CompareAndSetNativeUsdtSettings serializes native USDT updates, including
// the first update when the versioned network document does not exist yet.
func (r *settingRepository) CompareAndSetNativeUsdtSettings(ctx context.Context, previous string, updates map[string]string) (bool, error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	client := tx.Client()
	if client.Driver().Dialect() == dialect.Postgres {
		if _, err := client.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", service.SettingNativeUsdtNetworks); err != nil {
			return false, fmt.Errorf("lock native usdt settings: %w", err)
		}
	}
	store := settingRepository{client: client}
	stored, err := store.GetValue(ctx, service.SettingNativeUsdtNetworks)
	if err != nil && !errors.Is(err, service.ErrSettingNotFound) {
		return false, err
	}
	if stored != previous {
		return false, nil
	}
	if err := store.SetMultiple(ctx, updates); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
