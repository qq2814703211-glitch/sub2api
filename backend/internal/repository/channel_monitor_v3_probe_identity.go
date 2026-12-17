package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const validChannelMonitorV3ProbeBinding = `
	FROM channel_monitor_v3_probe_keys p
	JOIN channel_monitor_v3_probe_identity i ON i.id = 1
	JOIN users u ON u.id = i.user_id
	JOIN api_keys k ON k.id = p.api_key_id AND k.user_id = i.user_id AND k.group_id = p.group_id
	JOIN groups g ON g.id = p.group_id
	WHERE u.status = 'active' AND u.deleted_at IS NULL AND u.role IN ('admin', 'user')
	  AND u.signup_source = 'channel_monitor_v3' AND u.password_hash = '!'
	  AND g.status = 'active' AND g.deleted_at IS NULL
	  AND k.status = 'active' AND k.deleted_at IS NULL AND (k.quota <= 0 OR k.quota_used < k.quota)
	  AND (k.expires_at IS NULL OR k.expires_at > NOW())
	  AND NOT EXISTS (SELECT 1 FROM api_key_group_routes ar WHERE ar.api_key_id = k.id)`

// VerifyChannelMonitorV3Key checks the current pointer even when ingress had an auth cache hit.
func (r *apiKeyRepository) VerifyChannelMonitorV3Key(ctx context.Context, userID, keyID, groupID int64, key, platform string) (bool, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT 1 `+validChannelMonitorV3ProbeBinding+`
		AND i.user_id = $1 AND p.api_key_id = $2 AND p.group_id = $3 AND k.key = $4 AND g.platform = $5`,
		userID, keyID, groupID, key, platform)
	if err != nil {
		return false, fmt.Errorf("validate channel monitor v3 gateway key: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return rows.Next(), rows.Err()
}

func (r *channelMonitorV3Repository) ProbeKeyGroups(ctx context.Context, groupIDs []int64) (map[int64]bool, error) {
	out := make(map[int64]bool, len(groupIDs))
	if len(groupIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.QueryContext(ctx, `SELECT p.group_id `+validChannelMonitorV3ProbeBinding+` AND p.group_id = ANY($1)`, pq.Array(groupIDs))
	if err != nil {
		return nil, fmt.Errorf("list channel monitor v3 gateway keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var groupID int64
		if err := rows.Scan(&groupID); err != nil {
			return nil, err
		}
		out[groupID] = true
	}
	return out, rows.Err()
}

// EnsureProbeKey returns the gateway key owned by the monitor for this group.
// The singleton row serializes allocation across processes and config versions.
func (r *channelMonitorV3Repository) EnsureProbeKey(ctx context.Context, groupID int64) (service.ChannelMonitorV3ProbeCredential, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, err
	}
	defer func() { _ = tx.Rollback() }()

	userID, err := ensureChannelMonitorV3ProbeUser(ctx, tx)
	if err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, err
	}
	credential, err := ensureChannelMonitorV3GroupKey(ctx, tx, userID, groupID)
	if err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("commit monitor key for group %d: %w", groupID, err)
	}
	return credential, nil
}

func ensureChannelMonitorV3GroupKey(ctx context.Context, tx *sql.Tx, userID, groupID int64) (service.ChannelMonitorV3ProbeCredential, error) {
	var platform string
	if err := tx.QueryRowContext(ctx, `SELECT platform FROM groups
		WHERE id = $1 AND deleted_at IS NULL AND status = 'active' FOR SHARE`, groupID).Scan(&platform); err != nil {
		return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("read monitor group %d: %w", groupID, err)
	}
	credential := service.ChannelMonitorV3ProbeCredential{UserID: userID, GroupID: groupID, Platform: platform}
	var oldID, ownerID int64
	var usable bool
	err := tx.QueryRowContext(ctx, `
		SELECT k.id, k.user_id, k.key,
		       COALESCE(k.user_id = $2 AND k.group_id = $1 AND k.deleted_at IS NULL
		         AND k.status = 'active' AND (k.expires_at IS NULL OR k.expires_at > NOW())
		         AND (k.quota <= 0 OR k.quota_used < k.quota)
		         AND NOT EXISTS (SELECT 1 FROM api_key_group_routes ar WHERE ar.api_key_id = k.id), false)
		FROM channel_monitor_v3_probe_keys p JOIN api_keys k ON k.id = p.api_key_id
		WHERE p.group_id = $1 FOR UPDATE OF k`, groupID, userID,
	).Scan(&oldID, &ownerID, &credential.Key, &usable)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("read monitor key for group %d: %w", groupID, err)
	}
	if !usable {
		if ownerID == userID && oldID != 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET status = 'disabled', updated_at = NOW()
				WHERE id = $1 AND deleted_at IS NULL`, oldID); err != nil {
				return service.ChannelMonitorV3ProbeCredential{}, fmt.Errorf("revoke previous monitor key for group %d: %w", groupID, err)
			}
		}
		secret, err := randomChannelMonitorV3Secret()
		if err != nil {
			return service.ChannelMonitorV3ProbeCredential{}, err
		}
		credential.Key = "sk-" + secret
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
	return credential, nil
}

func ensureChannelMonitorV3ProbeUser(ctx context.Context, tx *sql.Tx) (int64, error) {
	// Lock the singleton identity row on its own, then validate the linked user
	// in a separate statement. A single LEFT JOIN ... FOR UPDATE OF i is not
	// enough: under READ COMMITTED, a waiter's EvalPlanQual re-checks the locked
	// identity row against the statement's original snapshot, so the user a
	// concurrent first boot just created is still invisible to the join
	// (u.id IS NULL) and every waiter would disable that user and create
	// another one. A fresh statement after the lock sees the committed row.
	var linkedID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT user_id
		FROM channel_monitor_v3_probe_identity
		WHERE id = 1 FOR UPDATE`).Scan(&linkedID); err != nil {
		return 0, fmt.Errorf("read channel monitor v3 identity: %w", err)
	}
	if linkedID.Valid {
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM users
			WHERE id = $1 AND deleted_at IS NULL AND status = 'active'
			  AND role IN ('admin', 'user') AND password_hash = '!' AND signup_source = 'channel_monitor_v3'
		)`, linkedID.Int64).Scan(&valid); err != nil {
			return 0, fmt.Errorf("validate channel monitor v3 identity user: %w", err)
		}
		if valid {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET credit_enabled = TRUE, credit_limit = 0, updated_at = NOW()
				WHERE id = $1 AND (credit_enabled = FALSE OR credit_limit <> 0)`, linkedID.Int64); err != nil {
				return 0, fmt.Errorf("normalize channel monitor v3 identity credit: %w", err)
			}
			return linkedID.Int64, nil
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET status = 'disabled', updated_at = NOW()
		WHERE signup_source = 'channel_monitor_v3' AND status = 'active'`); err != nil {
		return 0, fmt.Errorf("disable previous monitor identity: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys k SET status = 'disabled', updated_at = NOW()
		FROM users u WHERE k.user_id = u.id AND u.signup_source = 'channel_monitor_v3'
		AND k.deleted_at IS NULL AND k.status <> 'disabled'`); err != nil {
		return 0, fmt.Errorf("revoke previous monitor identity keys: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_monitor_v3_probe_keys`); err != nil {
		return 0, fmt.Errorf("detach invalid monitor identity: %w", err)
	}
	var id int64
	secret, err := randomChannelMonitorV3Secret()
	if err != nil {
		return 0, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO users (email, username, password_hash, role, credit_enabled, credit_limit, balance_notify_enabled, signup_source, concurrency)
		VALUES ($1, 'Channel Monitor V3', '!', 'user', TRUE, 0, false, 'channel_monitor_v3', 0) RETURNING id`,
		"probe-"+secret+service.ChannelMonitorV3ProbeEmailSuffix,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create channel monitor v3 identity: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE channel_monitor_v3_probe_identity SET user_id = $1 WHERE id = 1`, id); err != nil {
		return 0, fmt.Errorf("store channel monitor v3 identity: %w", err)
	}
	return id, nil
}

func randomChannelMonitorV3Secret() (string, error) {
	var value [24]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate channel monitor v3 secret: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}
