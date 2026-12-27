package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 团队 Key 认证上下文装载（gc320 B1）。
//
// 背景：本机 api_keys 表由 ent 管理，ent schema 尚未生成 team_id 字段，
// 因此 ent 侧的 GetByKeyForAuth 投影拿不到 team_id（938 只在 PG 上加了该列）。
// 这里补一条按 api_keys.id 定点回查的原生 SQL，把 team_id 与 teams/team_members
// 的准入上下文补回认证结果，语义对齐参考 8847cdeb 的
// repository/api_key_repo.go:375-378（teamJoins）、:424-435（扫描）、:512-530（组装）。
//
// 约束：
//   - 只在 PG 生效（teams/team_members 由 938 建，SQLite 单测环境没有这两张表）；
//   - 个人 Key（team_id IS NULL 或 <= 0）不产生任何额外上下文，行为与改动前完全一致；
//   - 按 id 定点查，不重复 ent 那套 user/group 大投影。
const apiKeyTeamContextQuery = `
	SELECT ak.team_id,
	       t.id, t.name, t.status, t.owner_user_id,
	       t.balance::double precision,
	       t.daily_limit_usd::double precision,
	       t.daily_usage_usd::double precision,
	       t.daily_window_start,
	       t.monthly_limit_usd::double precision,
	       t.monthly_usage_usd::double precision,
	       t.monthly_window_start,
	       tm.id, tm.role, tm.status,
	       tm.quota_limit::double precision,
	       tm.quota_used::double precision
	  FROM api_keys ak
	  LEFT JOIN teams t ON ak.team_id IS NOT NULL AND ak.team_id > 0
	                   AND t.id = ak.team_id AND t.deleted_at IS NULL
	  LEFT JOIN team_members tm ON t.id IS NOT NULL AND tm.team_id = t.id
	                           AND tm.user_id = ak.user_id AND tm.deleted_at IS NULL
	 WHERE ak.id = $1 AND ak.deleted_at IS NULL`

// loadTeamContextForAuth 为认证结果补齐团队上下文；个人 Key 原样返回。
// 单条 SQL 失败不应让认证整体失败（团队闸门另有兜底：缺失即拒绝），
// 但也不能静默吞掉——因此把错误上抛给调用方决定。
func (r *apiKeyRepository) loadTeamContextForAuth(ctx context.Context, out *service.APIKey) error {
	if r == nil || r.sql == nil || out == nil || out.ID <= 0 {
		return nil
	}
	if !r.isPostgres() {
		return nil
	}

	var (
		teamID           sql.NullInt64
		tID              sql.NullInt64
		tName            sql.NullString
		tStatus          sql.NullString
		tOwnerUserID     sql.NullInt64
		tBalance         sql.NullFloat64
		tDailyLimit      sql.NullFloat64
		tDailyUsage      sql.NullFloat64
		tDailyStart      sql.NullTime
		tMonthlyLimit    sql.NullFloat64
		tMonthlyUsage    sql.NullFloat64
		tMonthlyStart    sql.NullTime
		memberID         sql.NullInt64
		memberRole       sql.NullString
		memberStatus     sql.NullString
		memberQuotaLimit sql.NullFloat64
		memberQuotaUsed  sql.NullFloat64
	)
	err := func() error {
		rows, err := r.sql.QueryContext(ctx, apiKeyTeamContextQuery, out.ID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			if rowsErr := rows.Err(); rowsErr != nil {
				return rowsErr
			}
			return sql.ErrNoRows
		}
		return rows.Scan(
			&teamID,
			&tID, &tName, &tStatus, &tOwnerUserID,
			&tBalance,
			&tDailyLimit, &tDailyUsage, &tDailyStart,
			&tMonthlyLimit, &tMonthlyUsage, &tMonthlyStart,
			&memberID, &memberRole, &memberStatus,
			&memberQuotaLimit, &memberQuotaUsed,
		)
	}()
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load team context for api key %d: %w", out.ID, err)
	}
	if !teamID.Valid || teamID.Int64 <= 0 {
		// 个人 Key：不写团队字段，保持零值语义。
		return nil
	}

	v := teamID.Int64
	out.TeamID = &v

	// 团队已被软删或记录缺失时 t.* 全为 NULL：此时仍然回填 team_id
	// （调用方据此认定这是团队 Key），但 Team 留空 → 准入返回 TEAM_DISABLED，
	// 与参考「团队不存在即拒绝」一致，绝不退化成个人余额分支。
	if tID.Valid && tID.Int64 > 0 {
		out.Team = &service.APIKeyTeamContext{
			ID:                 tID.Int64,
			Name:               tName.String,
			Status:             tStatus.String,
			OwnerUserID:        tOwnerUserID.Int64,
			Balance:            tBalance.Float64,
			DailyLimitUSD:      sqlNullFloat64Ptr(tDailyLimit),
			DailyUsageUSD:      tDailyUsage.Float64,
			DailyWindowStart:   sqlNullTimePtr(tDailyStart),
			MonthlyLimitUSD:    sqlNullFloat64Ptr(tMonthlyLimit),
			MonthlyUsageUSD:    tMonthlyUsage.Float64,
			MonthlyWindowStart: sqlNullTimePtr(tMonthlyStart),
		}
	}
	// 成员记录缺失（已移除/已软删）时 TeamMember 保持 nil → 准入返回 TEAM_NOT_MEMBER。
	if memberID.Valid && memberID.Int64 > 0 {
		out.TeamMember = &service.APIKeyTeamMemberContext{
			ID:         memberID.Int64,
			Role:       memberRole.String,
			Status:     memberStatus.String,
			QuotaLimit: memberQuotaLimit.Float64,
			QuotaUsed:  memberQuotaUsed.Float64,
		}
	}
	return nil
}

// isPostgres 判定当前仓储是否跑在 PostgreSQL 上。
// 与 dashboard_aggregation_repo.go 的 isPostgresDriver 同口径（pq.Driver 类型判定），
// 但这里没有 *sql.DB，只能看 sqlExecutor 的动态类型；非 *sql.DB 实现（测试桩）一律按非 PG 处理。
func (r *apiKeyRepository) isPostgres() bool {
	db, ok := r.sql.(*sql.DB)
	if !ok {
		return false
	}
	return isPostgresDriver(db)
}

func sqlNullFloat64Ptr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func sqlNullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}
