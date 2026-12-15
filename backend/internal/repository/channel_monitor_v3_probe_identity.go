package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// EnsureProbeKey returns the gateway key owned by the monitor for this group.
// The singleton row serializes allocation across processes and config versions.
func (r *channelMonitorV3Repository) EnsureProbeKey(ctx context.Context, groupID int64) (service.ChannelMonitorV3ProbeCredential, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var platform string
	if err := tx.QueryRowContext(ctx, `SELECT platform FROM groups
		WHERE id = $1 AND deleted_at IS NULL AND status = 'active' FOR SHARE`, groupID).Scan(&platform); err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("read monitor group %d: %w", groupID, err)
	}
	userID, err := ensureChannelMonitorV3ProbeUser(ctx, tx)
	if err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, err
	}
	credential := service.ChannelMonitorV3ProbeCredential{UserID: userID, GroupID: groupID, Platform: platform}
	var oldID, ownerID int64
	var usable bool
	err = tx.QueryRowContext(ctx, `
		SELECT k.id, k.user_id, k.key,
		       COALESCE(k.user_id = $2 AND k.group_id = $1 AND k.deleted_at IS NULL
		         AND k.status = 'active' AND (k.expires_at IS NULL OR k.expires_at > NOW())
		         AND NOT EXISTS (SELECT 1 FROM api_key_group_routes ar WHERE ar.api_key_id = k.id), false)
		FROM channel_monitor_v3_probe_keys p JOIN api_keys k ON k.id = p.api_key_id
		WHERE p.group_id = $1 FOR UPDATE OF k`, groupID, userID,
	).Scan(&oldID, &ownerID, &credential.Key, &usable)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("read monitor key for group %d: %w", groupID, err)
	}
	if !usable {
		if ownerID == userID && oldID != 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET status = 'inactive', updated_at = NOW()
				WHERE id = $1 AND deleted_at IS NULL`, oldID); err != nil {
				return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("revoke previous monitor key for group %d: %w", groupID, err)
			}
		}
		credential.Key = "sk-" + randomChannelMonitorV3Secret()
		err = tx.QueryRowContext(ctx, `INSERT INTO api_keys (user_id, group_id, key, name)
			VALUES ($1, $2, $3, $4) ON CONFLICT (key) DO NOTHING RETURNING id`,
			userID, groupID, credential.Key, "Channel Monitor V3",
		).Scan(&credential.KeyID)
		if err != nil {
			return service.ChannelMonitorV3ProbeCredential{}, errors.New("create channel monitor v3 gateway key")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO channel_monitor_v3_probe_keys (group_id, api_key_id)
			VALUES ($1, $2) ON CONFLICT (group_id) DO UPDATE SET api_key_id = EXCLUDED.api_key_id`, groupID, credential.KeyID); err != nil {
			return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("bind monitor key to group %d: %w", groupID, err)
		}
	} else {
		credential.KeyID = oldID
	}
	if err := tx.Commit(); err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("commit monitor key for group %d: %w", groupID, err)
	}
	return credential, nil
}

func ensureChannelMonitorV3ProbeUser(ctx context.Context, tx *sql.Tx) (int64, error) {
	var userID, activeID sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT i.user_id, u.id
		FROM channel_monitor_v3_probe_identity i
		LEFT JOIN users u ON u.id = i.user_id AND u.deleted_at IS NULL AND u.status = 'active'
		  AND u.role = 'admin' AND u.password_hash = '!' AND u.email LIKE '%@channel-monitor-v3.invalid'
		WHERE i.id = 1 FOR UPDATE OF i`).Scan(&userID, &activeID)
	if err != nil {
		return 0, fmt.Errorf("read channel monitor v3 identity: %w", err)
	}
	if activeID.Valid {
		return activeID.Int64, nil
	}
	if userID.Valid {
		// Leave a modified principal intact. It no longer authorizes monitor probes.
		if _, err := tx.ExecContext(ctx, `DELETE FROM channel_monitor_v3_probe_keys`); err != nil {
			return 0, fmt.Errorf("detach invalid monitor identity: %w", err)
		}
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO users (email, username, password_hash, role, balance_notify_enabled)
		VALUES ($1, 'Channel Monitor V3', '!', 'admin', false) RETURNING id`,
		"probe-"+randomChannelMonitorV3Secret()+service.ChannelMonitorV3ProbeEmailSuffix,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create channel monitor v3 identity: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE channel_monitor_v3_probe_identity SET user_id = $1 WHERE id = 1`, id); err != nil {
		return 0, fmt.Errorf("store channel monitor v3 identity: %w", err)
	}
	return id, nil
}

func randomChannelMonitorV3Secret() string {
	var value [24]byte
	rand.Read(value[:])
	return hex.EncodeToString(value[:])
}
