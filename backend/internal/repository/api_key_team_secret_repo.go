package repository

import (
	"context"
	"database/sql"
)

// ListTeamAPIKeySecrets 列出团队（可限定创建者）下所有未软删 Key 的明文，
// 供认证缓存按 sha256(key) 精确驱逐（gc320 B1/B2）。
//
// 本机 api_keys 无 key_hash 列（见 938 迁移头部说明），认证缓存键统一由
// api_keys.key 现算 SHA-256 hex，因此这里只能返回明文；返回值不出仓储层，
// 仅用于删除缓存条目，不写日志、不进快照。
//
// userID <= 0 表示不限创建者（整团驱逐）。
func (r *apiKeyRepository) ListTeamAPIKeySecrets(ctx context.Context, teamID, userID int64) ([]string, error) {
	if r == nil || r.sql == nil || teamID <= 0 {
		return nil, nil
	}
	if !r.isPostgres() {
		// SQLite（单测）没有 938 的 team_id 列语义，直接返回空，个人路径不受影响。
		return nil, nil
	}

	query := `SELECT key FROM api_keys WHERE team_id = $1 AND deleted_at IS NULL`
	args := []any{teamID}
	if userID > 0 {
		query += ` AND user_id = $2`
		args = append(args, userID)
	}

	rows, err := r.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	keys := make([]string, 0, 8)
	for rows.Next() {
		var key sql.NullString
		if scanErr := rows.Scan(&key); scanErr != nil {
			return nil, scanErr
		}
		if key.Valid && key.String != "" {
			keys = append(keys, key.String)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	return keys, nil
}

// 编译期断言：确保 *apiKeyRepository 实现 service 侧的可选驱逐接口。
var _ interface {
	ListTeamAPIKeySecrets(ctx context.Context, teamID, userID int64) ([]string, error)
} = (*apiKeyRepository)(nil)
