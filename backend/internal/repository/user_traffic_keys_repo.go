package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 用户流量视图的 API Key 筛选下拉数据源——GLORYCODE 0.3.20、DB02。
//
// 为什么不用 service.APIKeyService.List：
//
//	它的仓储 activeQuery() 会排除 deleted_at 非空的行，导致用户删掉 Key 后
//	无法再按它筛选历史流量。参考实现 repository/user_traffic.go:85-120 明确
//	「Deletion does not revoke the owner's ability to inspect their historical
//	traffic.」，因此这里直接查表并保留软删行，用 deleted 标记区分。
//
// 安全约束：只回 id / name / deleted，**永不**回 key（sk- 明文）与 key_hash。
const (
	userTrafficKeyOptionsSQL = `
SELECT id, name, deleted_at IS NOT NULL AS deleted
FROM api_keys
WHERE %s AND user_id = $%d
ORDER BY (deleted_at IS NOT NULL), name, id
LIMIT 30`
)

// UserTrafficKeyOptionsRepository 提供本人 Key 下拉选项（含软删）。
type UserTrafficKeyOptionsRepository interface {
	TrafficKeyOptions(ctx context.Context, userID int64, query string) ([]service.TrafficKeyOption, error)
}

type userTrafficKeyOptionsRepository struct {
	db *sql.DB
}

// NewUserTrafficKeyOptionsRepository 创建流量页 Key 选项仓储。
func NewUserTrafficKeyOptionsRepository(sqlDB *sql.DB) UserTrafficKeyOptionsRepository {
	return &userTrafficKeyOptionsRepository{db: sqlDB}
}

func (r *userTrafficKeyOptionsRepository) TrafficKeyOptions(
	ctx context.Context, userID int64, query string,
) ([]service.TrafficKeyOption, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("traffic key options: database unavailable")
	}
	if userID <= 0 {
		return []service.TrafficKeyOption{}, nil
	}

	query = strings.TrimSpace(query)
	// 默认按名称模糊；q=#<id> 时按 id 精确检索（参考实现同款约定）。
	// 复用本包既有 escapeLikePattern（ops_repo.go）：转义 \ % _，Postgres 默认以
	// 反斜杠为转义符，故不附加 ESCAPE 子句——与 audit_log_repo / ops_repo 的
	// 既有查询保持同一口径，避免同包出现两套转义语义。
	match := "name ILIKE $1"
	args := []any{"%" + escapeLikePattern(query) + "%"}
	if strings.HasPrefix(query, "#") {
		if id, err := strconv.ParseInt(strings.TrimPrefix(query, "#"), 10, 64); err == nil && id > 0 {
			match = "id = $1"
			args = []any{id}
		}
	}
	// userID 永远来自认证主体，不接受调用方传入他人 id 的路径。
	args = append(args, userID)
	stmt := fmt.Sprintf(userTrafficKeyOptionsSQL, match, len(args))

	rows, err := r.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("query traffic key options: %w", err)
	}
	defer func() { _ = rows.Close() }()

	options := make([]service.TrafficKeyOption, 0, 30)
	for rows.Next() {
		var option service.TrafficKeyOption
		if err := rows.Scan(&option.ID, &option.Name, &option.Deleted); err != nil {
			return nil, fmt.Errorf("scan traffic key option: %w", err)
		}
		options = append(options, option)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate traffic key options: %w", err)
	}
	return options, nil
}
