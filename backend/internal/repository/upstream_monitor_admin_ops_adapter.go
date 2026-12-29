package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UpMonAdminOpsAdapter implements service.UpMonAdminOpsRepository on top of the
// upstream-monitor storage rows. It is the only place that touches SQL for the
// O/P management endpoints (credential status/write, login secret, login-info
// clear, announcement events, rate-change events).
type UpMonAdminOpsAdapter struct {
	Upmon *UpstreamMonitorRepository
	// Encryptor wraps provider credentials with the host's AES-GCM encryptor
	// (service.SecretEncryptor). Plaintext never reaches SQL.
	Encryptor service.SecretEncryptor
}

// NewUpMonAdminOpsAdapter builds the ops adapter.
func NewUpMonAdminOpsAdapter(upmon *UpstreamMonitorRepository, enc service.SecretEncryptor) *UpMonAdminOpsAdapter {
	return &UpMonAdminOpsAdapter{Upmon: upmon, Encryptor: enc}
}

func (a *UpMonAdminOpsAdapter) opsError(err error, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrUpmonNotFound) || errors.Is(err, sql.ErrNoRows) {
		return service.UpMonAdminError(service.UpMonAdminErrNotFound, what+" not found")
	}
	return service.UpMonAdminError(service.UpMonAdminErrInvalid, err.Error())
}

// CredentialStatus reads the credential row's metadata without the ciphertext.
func (a *UpMonAdminOpsAdapter) CredentialStatus(ctx context.Context, channelID int64) (*service.UpMonAdminCredentialStatus, error) {
	if _, err := a.Upmon.GetChannel(ctx, channelID); err != nil {
		return nil, a.opsError(err, "channel")
	}
	cred, err := a.Upmon.GetChannelCredential(ctx, channelID)
	if err != nil {
		if errors.Is(err, ErrUpmonNotFound) {
			return &service.UpMonAdminCredentialStatus{
				ChannelID: channelID, State: "missing", HasCredential: false,
			}, nil
		}
		return nil, a.opsError(err, "credential")
	}
	out := &service.UpMonAdminCredentialStatus{
		ChannelID:      channelID,
		CredentialMode: cred.CredentialMode,
		State:          cred.State,
		HasCredential:  cred.State == "wrapped" && strings.TrimSpace(cred.CipherText) != "",
		WrappedAt:      cred.WrappedAt,
	}
	updated := cred.UpdatedAt
	out.UpdatedAt = &updated
	return out, nil
}

func (a *UpMonAdminOpsAdapter) WithChannelTransaction(ctx context.Context, write func(service.UpMonAdminRepository, service.UpMonAdminOpsRepository) error) error {
	return a.Upmon.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		return write(NewUpMonAdminRepositoryAdapter(repo, nil), NewUpMonAdminOpsAdapter(repo, a.Encryptor))
	})
}

// StoreCredential encrypts the plaintext with the host encryptor and stores
// the ciphertext as state=wrapped.
func (a *UpMonAdminOpsAdapter) StoreCredential(ctx context.Context, channelID int64, mode, plaintext string) (*service.UpMonAdminCredentialStatus, error) {
	if a.Encryptor == nil {
		return nil, service.UpMonAdminError(service.UpMonAdminErrUnavailable, "credential encryptor is not configured")
	}
	cipherText, err := a.Encryptor.Encrypt(plaintext)
	if err != nil {
		return nil, service.UpMonAdminError(service.UpMonAdminErrUnavailable, "credential encryption failed")
	}
	sum := sha256.Sum256([]byte(cipherText))
	var out *service.UpMonAdminCredentialStatus
	err = a.Upmon.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		if err := resetChannelLogin(ctx, repo, channelID); err != nil {
			return err
		}
		if _, err := repo.PutChannelCredential(ctx, channelID, mode, cipherText, "aes256gcm_b64_v1", hex.EncodeToString(sum[:]), "wrapped"); err != nil {
			return err
		}
		var err error
		out, err = NewUpMonAdminOpsAdapter(repo, a.Encryptor).CredentialStatus(ctx, channelID)
		return err
	})
	if err != nil {
		return nil, upMonAdminError(err, "channel")
	}
	return out, nil
}

// The row lock serializes credential changes. Revision also fences any refresh
// that still holds the previous login configuration.
func resetChannelLogin(ctx context.Context, repo *UpstreamMonitorRepository, id int64) error {
	result, err := repo.db.ExecContext(ctx, "UPDATE upmon_channels SET last_error='', revision=revision+1, updated_at=NOW(),local_modified_at=NOW() WHERE id=$1", id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return ErrUpmonNotFound
	}
	return nil
}

// ChannelLoginSecret returns the decrypted login material for one channel. It
// never leaves the service boundary.
func (a *UpMonAdminOpsAdapter) ChannelLoginSecret(ctx context.Context, channelID int64) (*service.UpMonAdminLoginSecret, error) {
	ch, err := a.Upmon.GetChannel(ctx, channelID)
	if err != nil {
		return nil, a.opsError(err, "channel")
	}
	out := &service.UpMonAdminLoginSecret{
		ChannelID: channelID,
		Type:      service.UpMonChannelType(ch.Type),
		SiteURL:   ch.SiteURL,
		Username:  ch.Username,
		Timezone:  ch.Timezone,
		State:     "missing",
	}
	cred, err := a.Upmon.GetChannelCredential(ctx, channelID)
	if err != nil {
		if errors.Is(err, ErrUpmonNotFound) {
			return out, nil
		}
		return nil, a.opsError(err, "credential")
	}
	out.CredentialMode = cred.CredentialMode
	out.State = cred.State
	if cred.State == "wrapped" && strings.TrimSpace(cred.CipherText) != "" && a.Encryptor != nil {
		plain, decErr := a.Encryptor.Decrypt(cred.CipherText)
		if decErr != nil {
			out.State = "needs_reauth"
			return out, nil
		}
		out.Password = plain
		out.HasCredential = true
	}
	return out, nil
}

// ClearLoginInfo clears the recorded login failure, and for token-mode channels
// drops the stored token (state=missing). A password-mode credential is kept.
func (a *UpMonAdminOpsAdapter) ClearLoginInfo(ctx context.Context, channelID int64) (*service.UpMonAdminClearLoginResult, error) {
	out := &service.UpMonAdminClearLoginResult{ChannelID: channelID, CredentialState: "missing", Cleared: []string{"last_error"}, LastErrorCleared: true}
	err := a.Upmon.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		if err := resetChannelLogin(ctx, repo, channelID); err != nil {
			return err
		}
		cred, err := repo.GetChannelCredential(ctx, channelID)
		if errors.Is(err, ErrUpmonNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		out.CredentialMode = cred.CredentialMode
		out.CredentialState = cred.State
		if cred.CredentialMode == "token" && cred.State != "missing" {
			if _, err := repo.PutChannelCredential(ctx, channelID, "token", "", "", "", "missing"); err != nil {
				return err
			}
			out.Cleared = append(out.Cleared, "token")
			out.CredentialState = "missing"
		}
		return nil
	})
	if err != nil {
		return nil, upMonAdminError(err, "channel")
	}
	return out, nil
}

// RecordAnnouncements writes every fetched announcement into upmon_events with
// the import-compatible dedup key (announcement:<source_key>, event_type
// announcement), so a live fetch and an import never duplicate each other.
func (a *UpMonAdminOpsAdapter) RecordAnnouncements(ctx context.Context, channelID int64, items []service.UpMonAnnouncement) (int, error) {
	type announcementEvent struct {
		Position   int            `json:"position"`
		SourceKey  string         `json:"source_key"`
		OccurredAt time.Time      `json:"occurred_at"`
		Summary    string         `json:"summary"`
		Payload    map[string]any `json:"payload"`
	}
	events := make([]announcementEvent, 0, len(items))
	for _, it := range items {
		sourceKey := strings.TrimSpace(it.SourceKey)
		if sourceKey == "" {
			continue
		}
		occurred := time.Now().UTC()
		if it.PublishedAt != nil {
			occurred = it.PublishedAt.UTC()
		} else if it.SourceUpdatedAt != nil {
			occurred = it.SourceUpdatedAt.UTC()
		}
		payload := map[string]any{
			"source_key":        sourceKey,
			"title":             it.Title,
			"content":           it.Content,
			"type":              it.Type,
			"published_at":      timeAny(it.PublishedAt),
			"source_updated_at": timeAny(it.SourceUpdatedAt),
		}
		events = append(events, announcementEvent{
			Position:   len(events),
			SourceKey:  sourceKey,
			OccurredAt: occurred,
			Summary:    it.Title,
			Payload:    payload,
		})
	}
	if len(events) == 0 {
		return 0, nil
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		return 0, a.opsError(err, "announcement events")
	}
	// Lock the channel first, as the refresh transaction does, before taking
	// any event locks. Concurrent live batches also follow the same order.
	result, err := a.Upmon.db.ExecContext(ctx, `WITH channel_lock AS MATERIALIZED (
		SELECT id FROM upmon_channels WHERE id=$1 FOR NO KEY UPDATE
	)
	INSERT INTO upmon_events
		(channel_id, dedup_key, event_type, source_key, occurred_at, summary, payload, severity, source)
		SELECT COALESCE((SELECT id FROM channel_lock), $1), 'announcement:' || source_key, 'announcement',
			source_key, occurred_at, summary, payload, 'info', 'upstream_refresh'
		FROM jsonb_to_recordset($2::jsonb) AS event(position integer, source_key text, occurred_at timestamptz, summary text, payload jsonb)
		ORDER BY position
		ON CONFLICT (channel_id, dedup_key) DO NOTHING`, channelID, string(encoded))
	if err != nil {
		return 0, a.opsError(err, "announcement events")
	}
	inserted, err := result.RowsAffected()
	return int(inserted), a.opsError(err, "announcement events")
}

func timeAny(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// ListAnnouncementEvents pages the stored announcement events of a channel.
func (a *UpMonAdminOpsAdapter) ListAnnouncementEvents(ctx context.Context, channelID int64, page, pageSize int) ([]service.UpMonAdminAnnouncement, int, error) {
	const filter = ` FROM upmon_events WHERE channel_id=$1 AND event_type='announcement'`
	var total int
	if err := a.Upmon.db.QueryRowContext(ctx, "SELECT COUNT(*)"+filter, channelID).Scan(&total); err != nil {
		return nil, 0, a.opsError(err, "announcement count")
	}
	if total == 0 || page > 1+(total-1)/pageSize {
		return []service.UpMonAdminAnnouncement{}, total, nil
	}
	rows, err := a.Upmon.db.QueryContext(ctx, `SELECT id, channel_id, NULL::text, source_key, occurred_at, summary, payload`+filter+
		` ORDER BY occurred_at DESC, id DESC LIMIT $2 OFFSET $3`, channelID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, a.opsError(err, "announcement events")
	}
	out, err := scanUpMonAnnouncementEvents(rows)
	return out, total, a.opsError(err, "announcement events")
}

func (a *UpMonAdminOpsAdapter) ListGlobalAnnouncementEvents(ctx context.Context, page, pageSize int) ([]service.UpMonAdminAnnouncement, int, error) {
	const filter = ` FROM upmon_events e JOIN upmon_channels c ON c.id=e.channel_id
		WHERE e.event_type='announcement' AND c.monitor_enabled AND NOT c.ignore_announcements`
	var total int
	if err := a.Upmon.db.QueryRowContext(ctx, "SELECT COUNT(*)"+filter).Scan(&total); err != nil {
		return nil, 0, a.opsError(err, "announcement count")
	}
	if page > (total+pageSize-1)/pageSize {
		return []service.UpMonAdminAnnouncement{}, total, nil
	}
	rows, err := a.Upmon.db.QueryContext(ctx, `SELECT e.id,e.channel_id,c.name,e.source_key,e.occurred_at,e.summary,e.payload`+filter+
		` ORDER BY e.occurred_at DESC, e.id DESC LIMIT $1 OFFSET $2`, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, a.opsError(err, "announcement events")
	}
	out, err := scanUpMonAnnouncementEvents(rows)
	return out, total, a.opsError(err, "announcement events")
}

func scanUpMonAnnouncementEvents(rows *sql.Rows) ([]service.UpMonAdminAnnouncement, error) {
	defer func() { _ = rows.Close() }()
	out := []service.UpMonAdminAnnouncement{}
	for rows.Next() {
		var row service.UpMonAdminAnnouncement
		var occurred time.Time
		var payload []byte
		if err := rows.Scan(&row.ID, &row.ChannelID, &row.ChannelName, &row.SourceKey, &occurred, &row.Title, &payload); err != nil {
			return nil, err
		}
		row.PublishedAt = &occurred
		row.FirstSeenAt = &occurred
		var p map[string]any
		if json.Unmarshal(payload, &p) == nil {
			if v, ok := p["title"].(string); ok && v != "" {
				row.Title = v
			}
			if v, ok := p["content"].(string); ok {
				row.Content = v
			}
			if v, ok := p["type"].(string); ok {
				row.Type = v
			}
			if v, ok := p["published_at"].(string); ok && v != "" {
				if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
					row.PublishedAt = &t
				}
			}
			if v, ok := p["source_updated_at"].(string); ok && v != "" {
				if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
					row.SourceUpdatedAt = &t
				}
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Match numeric ratios as JSONB and treat missing or nonnumeric values as NULL.
const upmonGroupRatioChanged = `
		AND (CASE WHEN jsonb_typeof(e.payload->'old_ratio') = 'number' THEN e.payload->'old_ratio' END)
		    IS DISTINCT FROM
		    (CASE WHEN jsonb_typeof(e.payload->'new_ratio') = 'number' THEN e.payload->'new_ratio' END)`

// Imported rate changes carry a group name in the payload instead of a group ID.
const upmonRateChangeInKeyGroups = `
		AND (NOT c.only_created_key_groups_enabled OR c.key_group_keys IS NULL
		     OR COALESCE(g.stable_key,e.source_key)=ANY(c.key_group_keys)
		     OR (e.group_id IS NULL AND e.source_table='rate_change_logs' AND (
		         ('name:' || (e.payload->>'model_name'))=ANY(c.key_group_keys)
		         OR EXISTS (SELECT 1 FROM upmon_groups imported_group
		             WHERE imported_group.channel_id=e.channel_id
		             AND imported_group.name=e.payload->>'model_name'
		             AND imported_group.stable_key=ANY(c.key_group_keys))
		     )))`

// ListRateChangeEvents pages the stored rate_changed events of a channel.
// Imported rows (source_table=rate_change_logs) and refresh-derived rows share
// the same event_type, so the endpoint has one shape regardless of origin.
func (a *UpMonAdminOpsAdapter) ListRateChangeEvents(ctx context.Context, channelID int64, page, pageSize int, groupOnly bool) ([]service.UpMonAdminRateChange, int, error) {
	filter := ` FROM upmon_events e JOIN upmon_channels c ON c.id=e.channel_id
        LEFT JOIN upmon_groups g ON g.id=e.group_id AND g.channel_id=e.channel_id
        WHERE e.channel_id=$1 AND e.event_type='rate_changed'` + upmonRateChangeInKeyGroups
	if groupOnly {
		filter += upmonGroupRatioChanged
	}
	var total int
	if err := a.Upmon.db.QueryRowContext(ctx, "SELECT COUNT(*)"+filter, channelID).Scan(&total); err != nil {
		return nil, 0, a.opsError(err, "rate change count")
	}
	if total == 0 || page > 1+(total-1)/pageSize {
		return []service.UpMonAdminRateChange{}, total, nil
	}
	rows, err := a.Upmon.db.QueryContext(ctx, `SELECT e.id,e.channel_id,NULL::text,e.occurred_at,e.summary,e.payload`+filter+
		` ORDER BY e.occurred_at DESC, e.id DESC LIMIT $2 OFFSET $3`, channelID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, a.opsError(err, "rate change events")
	}
	out, err := scanUpMonRateChangeEvents(rows, true)
	return out, total, a.opsError(err, "rate change events")
}

func (a *UpMonAdminOpsAdapter) ListGlobalRateChangeEvents(ctx context.Context, page, pageSize int) ([]service.UpMonAdminRateChange, int, error) {
	const filter = ` FROM upmon_events e JOIN upmon_channels c ON c.id=e.channel_id
		LEFT JOIN upmon_groups g ON g.id=e.group_id AND g.channel_id=e.channel_id
		WHERE e.event_type='rate_changed' AND c.monitor_enabled` + upmonGroupRatioChanged + upmonRateChangeInKeyGroups
	var total int
	if err := a.Upmon.db.QueryRowContext(ctx, "SELECT COUNT(*)"+filter).Scan(&total); err != nil {
		return nil, 0, a.opsError(err, "rate change count")
	}
	if page > (total+pageSize-1)/pageSize {
		return []service.UpMonAdminRateChange{}, total, nil
	}
	rows, err := a.Upmon.db.QueryContext(ctx, `SELECT e.id,e.channel_id,c.name,e.occurred_at,COALESCE(g.name,e.summary),e.payload`+filter+
		` ORDER BY e.occurred_at DESC, e.id DESC LIMIT $1 OFFSET $2`, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, a.opsError(err, "rate change events")
	}
	out, err := scanUpMonRateChangeEvents(rows, false)
	return out, total, a.opsError(err, "rate change events")
}

func scanUpMonRateChangeEvents(rows *sql.Rows, includeCompletionRatio bool) ([]service.UpMonAdminRateChange, error) {
	defer func() { _ = rows.Close() }()
	out := []service.UpMonAdminRateChange{}
	for rows.Next() {
		var row service.UpMonAdminRateChange
		var payload []byte
		if err := rows.Scan(&row.ID, &row.ChannelID, &row.ChannelName, &row.ChangedAt, &row.ModelName, &payload); err != nil {
			return nil, err
		}
		fillRateChangeFromPayload(&row, payload, includeCompletionRatio)
		out = append(out, row)
	}
	return out, rows.Err()
}

func fillRateChangeFromPayload(row *service.UpMonAdminRateChange, payload []byte, includeCompletionRatio bool) {
	var p map[string]any
	if json.Unmarshal(payload, &p) != nil {
		return
	}
	if v, ok := p["model_name"].(string); ok && v != "" {
		row.ModelName = v
	}
	pick := func(key string) *float64 {
		v, ok := p[key]
		if !ok || v == nil {
			return nil
		}
		if f, ok := v.(float64); ok {
			return &f
		}
		return nil
	}
	row.OldRatio = pick("old_ratio")
	row.NewRatio = pick("new_ratio")
	if includeCompletionRatio {
		row.OldCompletionRatio = pick("old_completion_ratio")
		row.NewCompletionRatio = pick("new_completion_ratio")
	}
}

// ensure the adapter satisfies the service contract at compile time.
var _ service.UpMonAdminOpsRepository = (*UpMonAdminOpsAdapter)(nil)
