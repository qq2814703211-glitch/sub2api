package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// 团队 API Key 持久层（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 repository/api_key_repo.go 团队分支。
//
// 本机适配：api_keys 表由 ent 管理，ent schema 尚未生成 team_id 字段，
// 因此团队 Key 的读写全部走原生 SQL（938 已在本机 api_keys 上加 team_id 列）。
// 个人 Key 路径（ent）完全不受影响。

const teamAPIKeySelectColumns = `
	id, user_id, team_id, key, name, group_id, status,
	ip_whitelist, ip_blacklist, concurrency_limit,
	quota::double precision, quota_used::double precision, expires_at,
	rate_limit_5h::double precision, rate_limit_1d::double precision, rate_limit_7d::double precision,
	usage_5h::double precision, usage_1d::double precision, usage_7d::double precision,
	window_5h_start, window_1d_start, window_7d_start,
	last_used_at, created_at, updated_at`

// scanTeamAPIKey 扫描团队 Key 行（NULL 容忍）。
func scanTeamAPIKey(scanner interface{ Scan(...any) error }) (*service.APIKey, error) {
	var k service.APIKey
	var teamID sql.NullInt64
	var groupID sql.NullInt64
	var ipWhite, ipBlack []byte
	var expiresAt, w5, w1, w7, lastUsedAt sql.NullTime
	if err := scanner.Scan(
		&k.ID, &k.UserID, &teamID, &k.Key, &k.Name, &groupID, &k.Status,
		&ipWhite, &ipBlack, &k.ConcurrencyLimit,
		&k.Quota, &k.QuotaUsed, &expiresAt,
		&k.RateLimit5h, &k.RateLimit1d, &k.RateLimit7d,
		&k.Usage5h, &k.Usage1d, &k.Usage7d,
		&w5, &w1, &w7,
		&lastUsedAt, &k.CreatedAt, &k.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrAPIKeyNotFound
		}
		return nil, err
	}
	if teamID.Valid {
		v := teamID.Int64
		k.TeamID = &v
	}
	if groupID.Valid {
		v := groupID.Int64
		k.GroupID = &v
	}
	if len(ipWhite) > 0 {
		k.IPWhitelist = decodeTeamKeyIPList(ipWhite)
	}
	if len(ipBlack) > 0 {
		k.IPBlacklist = decodeTeamKeyIPList(ipBlack)
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		k.ExpiresAt = &t
	}
	if w5.Valid {
		t := w5.Time
		k.Window5hStart = &t
	}
	if w1.Valid {
		t := w1.Time
		k.Window1dStart = &t
	}
	if w7.Valid {
		t := w7.Time
		k.Window7dStart = &t
	}
	if lastUsedAt.Valid {
		t := lastUsedAt.Time
		k.LastUsedAt = &t
	}
	return &k, nil
}

// decodeTeamKeyIPList 解 jsonb 数组（只取字符串元素）。
func decodeTeamKeyIPList(raw []byte) []string {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return nil
	}
	text = strings.TrimPrefix(text, "[")
	text = strings.TrimSuffix(text, "]")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	parts := strings.Split(text, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.Trim(strings.TrimSpace(p), `"`)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func encodeTeamKeyIPList(list []string) any {
	if len(list) == 0 {
		return nil
	}
	quoted := make([]string, 0, len(list))
	for _, item := range list {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		quoted = append(quoted, `"`+strings.ReplaceAll(v, `"`, `\"`)+`"`)
	}
	if len(quoted) == 0 {
		return nil
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

// ListTeamAPIKeys 团队 Key 列表（onlyUserID 非空时只看该成员的 Key）。
func (r *teamCollaborationRepo) ListTeamAPIKeys(ctx context.Context, teamID int64, onlyUserID *int64, params pagination.PaginationParams, status string) ([]service.APIKey, *pagination.PaginationResult, error) {
	page, pageSize := normalizeTeamPagination(params)
	if r == nil || r.db == nil || teamID <= 0 {
		return []service.APIKey{}, &pagination.PaginationResult{Page: page, PageSize: pageSize}, nil
	}
	where := []string{"team_id = $1", "deleted_at IS NULL"}
	args := []any{teamID}
	if status = strings.TrimSpace(status); status != "" {
		args = append(args, status)
		where = append(where, fmt.Sprintf("status = $%d", len(args)))
	}
	if onlyUserID != nil && *onlyUserID > 0 {
		args = append(args, *onlyUserID)
		where = append(where, fmt.Sprintf("user_id = $%d", len(args)))
	}
	whereSQL := strings.Join(where, " AND ")

	var total int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM api_keys WHERE `+whereSQL, args...,
	).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count team api keys: %w", err)
	}

	args = append(args, params.Limit(), params.Offset())
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+teamAPIKeySelectColumns+`
		   FROM api_keys
		  WHERE `+whereSQL+`
		  ORDER BY created_at DESC, id DESC
		  LIMIT $`+fmt.Sprint(len(args)-1)+` OFFSET $`+fmt.Sprint(len(args)),
		args...,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("list team api keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.APIKey, 0)
	for rows.Next() {
		k, err := scanTeamAPIKey(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("scan team api key: %w", err)
		}
		items = append(items, *k)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate team api keys: %w", err)
	}
	pages := 0
	if pageSize > 0 {
		pages = int((total + int64(pageSize) - 1) / int64(pageSize))
	}
	return items, &pagination.PaginationResult{Total: total, Page: page, PageSize: pageSize, Pages: pages}, nil
}

// CreateTeamAPIKeyAtomic 建团队 Key：同事务锁团队行校验上限，保证并发不越限。
func (r *teamCollaborationRepo) CreateTeamAPIKeyAtomic(ctx context.Context, input service.TeamAPIKeyCreateInput, maxKeys int) (*service.APIKey, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	if strings.TrimSpace(input.Key) == "" || input.TeamID <= 0 || input.OwnerUserID <= 0 {
		return nil, service.ErrTeamInvalidInput
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create team api key tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var teamStatus string
	var teamMaxKeys int
	if err := tx.QueryRowContext(ctx,
		`SELECT status, max_api_keys FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		input.TeamID,
	).Scan(&teamStatus, &teamMaxKeys); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for create api key: %w", err)
	}
	if teamStatus != service.TeamStatusActive {
		return nil, service.ErrTeamDisabled
	}

	// 上限以库内团队设置为准（调用方传入值只作兜底）。
	limit := teamMaxKeys
	if limit <= 0 {
		limit = maxKeys
	}
	if limit > 0 {
		var active int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM api_keys WHERE team_id = $1 AND deleted_at IS NULL`,
			input.TeamID,
		).Scan(&active); err != nil {
			return nil, fmt.Errorf("count team api keys for limit: %w", err)
		}
		if active >= int64(limit) {
			return nil, service.ErrTeamAPIKeyLimitReached
		}
	}

	created, err := scanTeamAPIKey(tx.QueryRowContext(ctx,
		`INSERT INTO api_keys (
			user_id, team_id, key, name, group_id, status,
			ip_whitelist, ip_blacklist, concurrency_limit,
			quota, quota_used, expires_at,
			rate_limit_5h, rate_limit_1d, rate_limit_7d,
			usage_5h, usage_1d, usage_7d
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7::jsonb, $8::jsonb, $9,
			$10::numeric, 0, $11,
			$12::numeric, $13::numeric, $14::numeric,
			0, 0, 0
		)
		RETURNING `+teamAPIKeySelectColumns,
		input.OwnerUserID, input.TeamID, input.Key, input.Name, input.GroupID, service.StatusAPIKeyActive,
		encodeTeamKeyIPList(input.IPWhitelist), encodeTeamKeyIPList(input.IPBlacklist), input.ConcurrencyLimit,
		fmt.Sprintf("%.8f", input.Quota), input.ExpiresAt,
		fmt.Sprintf("%.8f", input.RateLimit5h), fmt.Sprintf("%.8f", input.RateLimit1d), fmt.Sprintf("%.8f", input.RateLimit7d),
	))
	if err != nil {
		if isUniqueViolation(err) {
			return nil, service.ErrAPIKeyExists
		}
		return nil, fmt.Errorf("insert team api key: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create team api key: %w", err)
	}
	return created, nil
}

// GetTeamAPIKey 校验 Key 属于该团队（否则 ErrAPIKeyNotFound，不泄露跨团队存在性）。
func (r *teamCollaborationRepo) GetTeamAPIKey(ctx context.Context, teamID, keyID int64) (*service.APIKey, error) {
	if r == nil || r.db == nil || teamID <= 0 || keyID <= 0 {
		return nil, service.ErrAPIKeyNotFound
	}
	key, err := scanTeamAPIKey(r.db.QueryRowContext(ctx,
		`SELECT `+teamAPIKeySelectColumns+`
		   FROM api_keys
		  WHERE id = $1 AND team_id = $2 AND deleted_at IS NULL`,
		keyID, teamID,
	))
	if err != nil {
		if errors.Is(err, service.ErrAPIKeyNotFound) {
			return nil, service.ErrAPIKeyNotFound
		}
		return nil, fmt.Errorf("get team api key: %w", err)
	}
	return key, nil
}

// UpdateTeamAPIKeyAtomic 更新团队 Key（nil = 不修改）。
func (r *teamCollaborationRepo) UpdateTeamAPIKeyAtomic(ctx context.Context, teamID, keyID int64, input service.TeamAPIKeyUpdateInput) (*service.APIKey, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update team api key tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM api_keys WHERE id = $1 AND team_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		keyID, teamID,
	).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrAPIKeyNotFound
		}
		return nil, fmt.Errorf("lock team api key: %w", err)
	}

	sets := []string{"updated_at = NOW()"}
	args := []any{}
	add := func(sqlPart string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf(sqlPart, len(args)))
	}
	if input.Name != nil {
		add("name = $%d", *input.Name)
	}
	if input.GroupID != nil {
		add("group_id = $%d", *input.GroupID)
	}
	if input.Status != nil {
		add("status = $%d", *input.Status)
	}
	if input.IPWhitelist != nil {
		add("ip_whitelist = $%d::jsonb", encodeTeamKeyIPList(*input.IPWhitelist))
	}
	if input.IPBlacklist != nil {
		add("ip_blacklist = $%d::jsonb", encodeTeamKeyIPList(*input.IPBlacklist))
	}
	if input.ConcurrencyLimit != nil {
		add("concurrency_limit = $%d", *input.ConcurrencyLimit)
	}
	if input.Quota != nil {
		add("quota = $%d::numeric", fmt.Sprintf("%.8f", *input.Quota))
	}
	if input.ExpiresAt != nil {
		add("expires_at = $%d", *input.ExpiresAt)
	}
	if input.ResetQuota {
		sets = append(sets, "quota_used = 0")
	}

	args = append(args, keyID, teamID)
	updated, err := scanTeamAPIKey(tx.QueryRowContext(ctx,
		`UPDATE api_keys SET `+strings.Join(sets, ", ")+`
		  WHERE id = $`+fmt.Sprint(len(args)-1)+` AND team_id = $`+fmt.Sprint(len(args))+` AND deleted_at IS NULL
		  RETURNING `+teamAPIKeySelectColumns,
		args...,
	))
	if err != nil {
		return nil, fmt.Errorf("update team api key: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update team api key: %w", err)
	}
	return updated, nil
}

// DeleteTeamAPIKeyAtomic 软删团队 Key（认证缓存失效由 938 的 api_keys 触发器链路处理）。
func (r *teamCollaborationRepo) DeleteTeamAPIKeyAtomic(ctx context.Context, teamID, keyID int64) error {
	if r == nil || r.db == nil {
		return errors.New("team repository unavailable")
	}
	res, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET status = $1, deleted_at = NOW(), updated_at = NOW()
		  WHERE id = $2 AND team_id = $3 AND deleted_at IS NULL`,
		service.StatusAPIKeyDisabled, keyID, teamID,
	)
	if err != nil {
		return fmt.Errorf("delete team api key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return service.ErrAPIKeyNotFound
	}
	return nil
}

// DisableTeamAPIKeys 团队禁用/解散时批量停用其名下 Key（供管理端与解散流程调用）。
func (r *teamCollaborationRepo) DisableTeamAPIKeys(ctx context.Context, teamID int64) error {
	if r == nil || r.db == nil || teamID <= 0 {
		return nil
	}
	if _, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET status = $1, updated_at = NOW()
		  WHERE team_id = $2 AND deleted_at IS NULL AND status <> $1`,
		service.StatusAPIKeyDisabled, teamID,
	); err != nil {
		return fmt.Errorf("disable team api keys: %w", err)
	}
	return nil
}

// countTeamAPIKeysTx 事务内统计团队 Key 数（管理端校验用）。
func countTeamAPIKeysTx(ctx context.Context, tx *sql.Tx, teamID int64) (int64, error) {
	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM api_keys WHERE team_id = $1 AND deleted_at IS NULL`, teamID,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count team api keys: %w", err)
	}
	return n, nil
}

var _ = pq.Array
var _ = time.Now
