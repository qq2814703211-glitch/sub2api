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
	"github.com/shopspring/decimal"
)

// 团队协作域持久层（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 repository/team_repo.go。
// 本机适配：无 subsite 列；未结算判定（billing_balance_settlements / live outbox）留待计费阶段。

type teamCollaborationRepo struct {
	db *sql.DB
}

// NewTeamCollaborationRepository 构造团队协作持久层（原生 database/sql）。
func NewTeamCollaborationRepository(db *sql.DB) service.TeamRepository {
	return &teamCollaborationRepo{db: db}
}

func teamTrunc8(d decimal.Decimal) decimal.Decimal {
	return d.Truncate(8)
}

func teamParseDecimal(raw string) decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(raw))
	if err != nil {
		return decimal.Zero
	}
	return d
}

func normalizeTeamPagination(params pagination.PaginationParams) (int, int) {
	page := params.Page
	if page < 1 {
		page = 1
	}
	return page, params.Limit()
}

const teamSelectColumns = `
	id, name, description, owner_user_id, status,
	balance::double precision, frozen_balance::double precision,
	max_members, max_api_keys, allow_member_key_creation,
	daily_limit_usd::double precision, daily_usage_usd::double precision, daily_window_start,
	monthly_limit_usd::double precision, monthly_usage_usd::double precision, monthly_window_start,
	created_at, updated_at, deleted_at`

func scanTeamRow(row *sql.Row) (*service.Team, error) {
	var t service.Team
	var dailyLimitF, monthlyLimitF sql.NullFloat64
	var dailyWinT, monthlyWinT, deletedT sql.NullTime
	err := row.Scan(
		&t.ID, &t.Name, &t.Description, &t.OwnerUserID, &t.Status,
		&t.Balance, &t.FrozenBalance,
		&t.MaxMembers, &t.MaxAPIKeys, &t.AllowMemberKeyCreation,
		&dailyLimitF, &t.DailyUsageUSD, &dailyWinT,
		&monthlyLimitF, &t.MonthlyUsageUSD, &monthlyWinT,
		&t.CreatedAt, &t.UpdatedAt, &deletedT,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, err
	}
	if dailyLimitF.Valid {
		v := dailyLimitF.Float64
		t.DailyLimitUSD = &v
	}
	if dailyWinT.Valid {
		tm := dailyWinT.Time
		t.DailyWindowStart = &tm
	}
	if monthlyLimitF.Valid {
		v := monthlyLimitF.Float64
		t.MonthlyLimitUSD = &v
	}
	if monthlyWinT.Valid {
		tm := monthlyWinT.Time
		t.MonthlyWindowStart = &tm
	}
	if deletedT.Valid {
		tm := deletedT.Time
		t.DeletedAt = &tm
	}
	return &t, nil
}

func (r *teamCollaborationRepo) GetUserByID(ctx context.Context, userID int64) (*service.TeamUserRecord, error) {
	if r == nil || r.db == nil || userID <= 0 {
		return nil, service.ErrUserNotFound
	}
	var rec service.TeamUserRecord
	var balRaw, frozenRaw string
	err := r.db.QueryRowContext(ctx,
		`SELECT id, email, username, status, balance::text, frozen_balance::text
		   FROM users
		  WHERE id = $1 AND deleted_at IS NULL`,
		userID,
	).Scan(&rec.ID, &rec.Email, &rec.Username, &rec.Status, &balRaw, &frozenRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUserNotFound
		}
		return nil, fmt.Errorf("get user for team: %w", err)
	}
	rec.Balance = teamTrunc8(teamParseDecimal(balRaw))
	rec.FrozenBalance = teamTrunc8(teamParseDecimal(frozenRaw))
	return &rec, nil
}

func (r *teamCollaborationRepo) GetUserByEmail(ctx context.Context, email string) (*service.TeamUserRecord, error) {
	if r == nil || r.db == nil || strings.TrimSpace(email) == "" {
		return nil, service.ErrUserNotFound
	}
	var rec service.TeamUserRecord
	var balRaw, frozenRaw string
	err := r.db.QueryRowContext(ctx,
		`SELECT id, email, username, status, balance::text, frozen_balance::text
		   FROM users
		  WHERE LOWER(email) = LOWER($1) AND deleted_at IS NULL
		  LIMIT 1`,
		strings.TrimSpace(email),
	).Scan(&rec.ID, &rec.Email, &rec.Username, &rec.Status, &balRaw, &frozenRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUserNotFound
		}
		return nil, fmt.Errorf("get user by email for team: %w", err)
	}
	rec.Balance = teamTrunc8(teamParseDecimal(balRaw))
	rec.FrozenBalance = teamTrunc8(teamParseDecimal(frozenRaw))
	return &rec, nil
}

// CreateTeamAtomic 建团队 + owner 成员行（同事务，owner 行唯一）。
func (r *teamCollaborationRepo) CreateTeamAtomic(ctx context.Context, input service.TeamCreateInput) (*service.Team, *service.TeamMember, error) {
	if r == nil || r.db == nil {
		return nil, nil, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin create team tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var userStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		input.OwnerUserID,
	).Scan(&userStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, service.ErrUserNotFound
		}
		return nil, nil, fmt.Errorf("lock owner user: %w", err)
	}
	if userStatus != service.StatusActive {
		return nil, nil, service.ErrTeamForbidden
	}

	var ownedCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM teams WHERE owner_user_id = $1 AND deleted_at IS NULL`,
		input.OwnerUserID,
	).Scan(&ownedCount); err != nil {
		return nil, nil, fmt.Errorf("count owned teams: %w", err)
	}
	if input.MaxOwnedTeams > 0 && ownedCount >= input.MaxOwnedTeams {
		return nil, nil, service.ErrTeamLimitReached
	}

	var dailyLimitArg, monthlyLimitArg any
	if input.DailyLimitUSD != nil {
		dailyLimitArg = teamTrunc8(*input.DailyLimitUSD).StringFixed(8)
	}
	if input.MonthlyLimitUSD != nil {
		monthlyLimitArg = teamTrunc8(*input.MonthlyLimitUSD).StringFixed(8)
	}

	team, err := scanTeamRow(tx.QueryRowContext(ctx,
		`INSERT INTO teams (
			name, description, owner_user_id, status,
			max_members, max_api_keys, allow_member_key_creation,
			daily_limit_usd, monthly_limit_usd
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING `+teamSelectColumns,
		input.Name, input.Description, input.OwnerUserID, service.TeamStatusActive,
		input.MaxMembers, input.MaxAPIKeys, input.AllowMemberKeyCreation,
		dailyLimitArg, monthlyLimitArg,
	))
	if err != nil {
		return nil, nil, fmt.Errorf("insert team: %w", err)
	}

	var member service.TeamMember
	var quotaLimit, quotaUsed float64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used)
		 VALUES ($1, $2, $3, $4, 0, 0)
		 RETURNING id, team_id, user_id, role, status, quota_limit::double precision, quota_used::double precision, joined_at, created_at, updated_at`,
		team.ID, input.OwnerUserID, service.TeamRoleOwner, service.TeamMemberStatusActive,
	).Scan(&member.ID, &member.TeamID, &member.UserID, &member.Role, &member.Status, &quotaLimit, &quotaUsed, &member.JoinedAt, &member.CreatedAt, &member.UpdatedAt); err != nil {
		return nil, nil, fmt.Errorf("insert team owner member: %w", err)
	}
	member.QuotaLimit = &quotaLimit
	member.QuotaUsed = &quotaUsed

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit create team: %w", err)
	}
	return team, &member, nil
}

func (r *teamCollaborationRepo) GetTeamByID(ctx context.Context, teamID int64) (*service.Team, error) {
	if r == nil || r.db == nil || teamID <= 0 {
		return nil, service.ErrTeamNotFound
	}
	team, err := scanTeamRow(r.db.QueryRowContext(ctx,
		`SELECT `+teamSelectColumns+` FROM teams WHERE id = $1 AND deleted_at IS NULL`,
		teamID,
	))
	if err != nil {
		if errors.Is(err, service.ErrTeamNotFound) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("get team by id: %w", err)
	}
	return team, nil
}

func (r *teamCollaborationRepo) GetMember(ctx context.Context, teamID, userID int64) (*service.TeamMember, error) {
	if r == nil || r.db == nil || teamID <= 0 || userID <= 0 {
		return nil, service.ErrTeamNotMember
	}
	return scanTeamMember(r.db.QueryRowContext(ctx,
		`SELECT tm.id, tm.team_id, tm.user_id, COALESCE(u.email, ''), COALESCE(u.username, ''),
		        tm.role, tm.status, tm.quota_limit::double precision, tm.quota_used::double precision,
		        tm.invited_by, tm.joined_at, tm.created_at, tm.updated_at
		   FROM team_members tm
		   LEFT JOIN users u ON u.id = tm.user_id
		  WHERE tm.team_id = $1 AND tm.user_id = $2 AND tm.deleted_at IS NULL`,
		teamID, userID,
	))
}

func scanTeamMember(row *sql.Row) (*service.TeamMember, error) {
	var m service.TeamMember
	var quotaLimit, quotaUsed float64
	var invitedBy sql.NullInt64
	err := row.Scan(
		&m.ID, &m.TeamID, &m.UserID, &m.Email, &m.Username,
		&m.Role, &m.Status, &quotaLimit, &quotaUsed,
		&invitedBy, &m.JoinedAt, &m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotMember
		}
		return nil, fmt.Errorf("get team member: %w", err)
	}
	m.QuotaLimit = &quotaLimit
	m.QuotaUsed = &quotaUsed
	if invitedBy.Valid {
		v := invitedBy.Int64
		m.InvitedBy = &v
	}
	return &m, nil
}

func (r *teamCollaborationRepo) CountActiveMembers(ctx context.Context, teamID int64) (int64, error) {
	if r == nil || r.db == nil || teamID <= 0 {
		return 0, nil
	}
	var cnt int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND status = $2 AND deleted_at IS NULL`,
		teamID, service.TeamMemberStatusActive,
	).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count active team members: %w", err)
	}
	return cnt, nil
}

// ListTeamsByUser 仅返回 status=active 的成员关系命中的团队；余额只给 owner/admin。
func (r *teamCollaborationRepo) ListTeamsByUser(ctx context.Context, userID int64) ([]service.TeamSummary, error) {
	if r == nil || r.db == nil || userID <= 0 {
		return []service.TeamSummary{}, nil
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT t.id, t.name, t.description, t.owner_user_id, t.status,
		        tm.role, tm.status, tm.quota_limit::double precision, tm.quota_used::double precision,
		        t.allow_member_key_creation, t.balance::double precision,
		        (SELECT COUNT(*) FROM team_members cm WHERE cm.team_id = t.id AND cm.status = 'active' AND cm.deleted_at IS NULL) AS member_count,
		        t.created_at, t.updated_at
		   FROM teams t
		   INNER JOIN team_members tm ON tm.team_id = t.id
		  WHERE tm.user_id = $1
		    AND tm.status = 'active'
		    AND tm.deleted_at IS NULL
		    AND t.deleted_at IS NULL
		  ORDER BY t.created_at DESC, t.id DESC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list teams by user: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]service.TeamSummary, 0)
	for rows.Next() {
		var item service.TeamSummary
		var bal float64
		if err := rows.Scan(
			&item.ID, &item.Name, &item.Description, &item.OwnerUserID, &item.Status,
			&item.MyRole, &item.MyStatus, &item.MyQuotaLimit, &item.MyQuotaUsed,
			&item.AllowMemberKeyCreation, &bal, &item.MemberCount,
			&item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan team summary: %w", err)
		}
		if item.MyRole == service.TeamRoleOwner || item.MyRole == service.TeamRoleAdmin {
			b := bal
			item.Balance = &b
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate team summaries: %w", err)
	}
	return out, nil
}

// UpdateTeamAtomic owner/admin 更新团队；admin 不得改 status、max_members、max_api_keys、预算上限。
func (r *teamCollaborationRepo) UpdateTeamAtomic(ctx context.Context, teamID, actorUserID int64, input service.TeamUpdateInput) (*service.Team, bool, error) {
	if r == nil || r.db == nil {
		return nil, false, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin update team tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanTeamRow(tx.QueryRowContext(ctx,
		`SELECT `+teamSelectColumns+` FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	))
	if err != nil {
		if errors.Is(err, service.ErrTeamNotFound) {
			return nil, false, service.ErrTeamNotFound
		}
		return nil, false, fmt.Errorf("lock team for update team: %w", err)
	}

	var actorRole, actorStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, actorUserID,
	).Scan(&actorRole, &actorStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, service.ErrTeamNotMember
		}
		return nil, false, fmt.Errorf("lock actor membership: %w", err)
	}
	if actorStatus != service.TeamMemberStatusActive {
		return nil, false, service.ErrTeamNotMember
	}
	if actorRole != service.TeamRoleOwner && actorRole != service.TeamRoleAdmin {
		return nil, false, service.ErrTeamForbidden
	}
	if actorRole != service.TeamRoleOwner {
		if input.Status != nil {
			return nil, false, service.ErrTeamForbidden
		}
		if input.MaxMembers != nil && *input.MaxMembers != existing.MaxMembers {
			return nil, false, service.ErrTeamForbidden
		}
		if input.MaxAPIKeys != nil && *input.MaxAPIKeys != existing.MaxAPIKeys {
			return nil, false, service.ErrTeamForbidden
		}
		if input.ClearDailyLimit && existing.DailyLimitUSD != nil {
			return nil, false, service.ErrTeamForbidden
		}
		if input.DailyLimitUSD != nil && (existing.DailyLimitUSD == nil || !teamTrunc8(*input.DailyLimitUSD).Equal(teamTrunc8(decimal.NewFromFloat(*existing.DailyLimitUSD)))) {
			return nil, false, service.ErrTeamForbidden
		}
		if input.ClearMonthlyLimit && existing.MonthlyLimitUSD != nil {
			return nil, false, service.ErrTeamForbidden
		}
		if input.MonthlyLimitUSD != nil && (existing.MonthlyLimitUSD == nil || !teamTrunc8(*input.MonthlyLimitUSD).Equal(teamTrunc8(decimal.NewFromFloat(*existing.MonthlyLimitUSD)))) {
			return nil, false, service.ErrTeamForbidden
		}
	}
	// 平台禁用的团队不允许 owner 自行恢复
	if input.Status != nil && *input.Status != existing.Status &&
		existing.Status == service.TeamStatusDisabled && *input.Status == service.TeamStatusActive {
		return nil, false, service.ErrTeamForbidden
	}

	name := existing.Name
	if input.Name != nil {
		name = *input.Name
	}
	desc := existing.Description
	if input.Description != nil {
		desc = *input.Description
	}
	maxMembers := existing.MaxMembers
	if input.MaxMembers != nil {
		maxMembers = *input.MaxMembers
	}
	maxAPIKeys := existing.MaxAPIKeys
	if input.MaxAPIKeys != nil {
		maxAPIKeys = *input.MaxAPIKeys
	}
	allowMemberKeys := existing.AllowMemberKeyCreation
	if input.AllowMemberKeyCreation != nil {
		allowMemberKeys = *input.AllowMemberKeyCreation
	}
	status := existing.Status
	statusChanged := false
	if input.Status != nil && *input.Status != existing.Status {
		status = *input.Status
		statusChanged = true
	}

	var dailyLimitArg any
	if input.DailyLimitUSD != nil {
		dailyLimitArg = teamTrunc8(*input.DailyLimitUSD).StringFixed(8)
	}
	var monthlyLimitArg any
	if input.MonthlyLimitUSD != nil {
		monthlyLimitArg = teamTrunc8(*input.MonthlyLimitUSD).StringFixed(8)
	}

	updated, err := scanTeamRow(tx.QueryRowContext(ctx,
		`UPDATE teams
		    SET name = $1,
		        description = $2,
		        max_members = $3,
		        max_api_keys = $4,
		        allow_member_key_creation = $5,
		        daily_limit_usd = CASE WHEN $10 THEN NULL WHEN $6::numeric IS NOT NULL THEN $6::numeric ELSE daily_limit_usd END,
		        monthly_limit_usd = CASE WHEN $11 THEN NULL WHEN $7::numeric IS NOT NULL THEN $7::numeric ELSE monthly_limit_usd END,
		        status = $8,
		        updated_at = NOW()
		  WHERE id = $9 AND deleted_at IS NULL
		  RETURNING `+teamSelectColumns,
		name, desc, maxMembers, maxAPIKeys, allowMemberKeys,
		dailyLimitArg, monthlyLimitArg, status, teamID, input.ClearDailyLimit, input.ClearMonthlyLimit,
	))
	if err != nil {
		return nil, false, fmt.Errorf("update team row: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit update team: %w", err)
	}
	return updated, statusChanged, nil
}

func (r *teamCollaborationRepo) ListMembers(ctx context.Context, teamID int64) ([]service.TeamMember, error) {
	if r == nil || r.db == nil || teamID <= 0 {
		return []service.TeamMember{}, nil
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT tm.id, tm.team_id, tm.user_id, COALESCE(u.email, ''), COALESCE(u.username, ''),
		        tm.role, tm.status, tm.quota_limit::double precision, tm.quota_used::double precision,
		        tm.invited_by, tm.joined_at, tm.created_at, tm.updated_at
		   FROM team_members tm
		   LEFT JOIN users u ON u.id = tm.user_id
		  WHERE tm.team_id = $1 AND tm.deleted_at IS NULL
		  ORDER BY CASE tm.role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END, tm.joined_at ASC, tm.id ASC`,
		teamID,
	)
	if err != nil {
		return nil, fmt.Errorf("list team members: %w", err)
	}
	defer func() { _ = rows.Close() }()

	members := make([]service.TeamMember, 0)
	for rows.Next() {
		var m service.TeamMember
		var quotaLimit, quotaUsed float64
		var invitedBy sql.NullInt64
		if err := rows.Scan(
			&m.ID, &m.TeamID, &m.UserID, &m.Email, &m.Username,
			&m.Role, &m.Status, &quotaLimit, &quotaUsed,
			&invitedBy, &m.JoinedAt, &m.CreatedAt, &m.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan team member: %w", err)
		}
		m.QuotaLimit = &quotaLimit
		m.QuotaUsed = &quotaUsed
		if invitedBy.Valid {
			v := invitedBy.Int64
			m.InvitedBy = &v
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate team members: %w", err)
	}
	return members, nil
}

// UpdateMemberAtomic 改成员角色/状态/额度：admin 不能改 owner 行，不能提权到 owner；owner 行不可停用。
func (r *teamCollaborationRepo) UpdateMemberAtomic(ctx context.Context, teamID, actorUserID, targetUserID int64, input service.TeamMemberUpdateInput, deactivateHook service.TeamTxHook) (*service.TeamMember, bool, error) {
	if r == nil || r.db == nil {
		return nil, false, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin update member tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var teamStatus string
	var teamMaxMembers int
	if err := tx.QueryRowContext(ctx,
		`SELECT status, max_members FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	).Scan(&teamStatus, &teamMaxMembers); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, service.ErrTeamNotFound
		}
		return nil, false, fmt.Errorf("lock team for update member: %w", err)
	}
	_ = teamStatus

	var actorRole, actorStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, actorUserID,
	).Scan(&actorRole, &actorStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, service.ErrTeamNotMember
		}
		return nil, false, fmt.Errorf("lock actor member: %w", err)
	}
	if actorStatus != service.TeamMemberStatusActive {
		return nil, false, service.ErrTeamNotMember
	}
	if actorRole != service.TeamRoleOwner && actorRole != service.TeamRoleAdmin {
		return nil, false, service.ErrTeamForbidden
	}

	var tRole, tStatus string
	var tQuotaLimit, tQuotaUsed float64
	var tInvitedBy sql.NullInt64
	var tJoinedAt, tCreatedAt, tUpdatedAt time.Time
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status, quota_limit::double precision, quota_used::double precision, invited_by, joined_at, created_at, updated_at
		   FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, targetUserID,
	).Scan(&tRole, &tStatus, &tQuotaLimit, &tQuotaUsed, &tInvitedBy, &tJoinedAt, &tCreatedAt, &tUpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, service.ErrTeamNotMember
		}
		return nil, false, fmt.Errorf("lock target member: %w", err)
	}
	if tRole == service.TeamRoleOwner {
		return nil, false, service.ErrTeamForbidden
	}
	if actorRole != service.TeamRoleOwner && tRole == service.TeamRoleAdmin {
		return nil, false, service.ErrTeamForbidden
	}

	role := tRole
	status := tStatus
	quotaLimit := tQuotaLimit
	roleChanged := false
	statusChanged := false
	if input.Role != nil {
		if *input.Role != service.TeamRoleAdmin && *input.Role != service.TeamRoleMember {
			return nil, false, service.ErrTeamInvalidInput
		}
		if *input.Role == service.TeamRoleAdmin && actorRole != service.TeamRoleOwner {
			return nil, false, service.ErrTeamForbidden
		}
		if *input.Role != tRole {
			role = *input.Role
			roleChanged = true
		}
	}
	if input.Status != nil {
		// PATCH 只允许 active / suspended：removed 是退出/移除语义，必须走软删写者（RemoveMember/Leave/AdminRemove），
		// 不能通过更新状态制造「removed 但 deleted_at IS NULL」的残留行（参考 TC：status must be active or suspended）。
		if *input.Status != service.TeamMemberStatusActive && *input.Status != service.TeamMemberStatusSuspended {
			return nil, false, service.ErrTeamInvalidInput
		}
		if *input.Status != tStatus {
			if *input.Status == service.TeamMemberStatusActive && tStatus != service.TeamMemberStatusActive {
				var activeCount int
				if err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND status = $2 AND deleted_at IS NULL`,
					teamID, service.TeamMemberStatusActive,
				).Scan(&activeCount); err != nil {
					return nil, false, fmt.Errorf("count active members on reactivate: %w", err)
				}
				if teamMaxMembers > 0 && activeCount >= teamMaxMembers {
					return nil, false, service.ErrTeamMemberLimitReached
				}
			}
			status = *input.Status
			statusChanged = true
		}
	}
	if input.QuotaLimit != nil {
		quotaLimit = teamTrunc8(*input.QuotaLimit).InexactFloat64()
	}

	updated, err := func() (*service.TeamMember, error) {
		var m service.TeamMember
		var ql, qu float64
		var invitedBy sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`UPDATE team_members
			    SET role = $1, status = $2, quota_limit = $3::numeric, updated_at = NOW()
			  WHERE team_id = $4 AND user_id = $5 AND deleted_at IS NULL
			  RETURNING id, team_id, user_id, role, status, quota_limit::double precision, quota_used::double precision, invited_by, joined_at, created_at, updated_at`,
			role, status, quotaLimit, teamID, targetUserID,
		).Scan(&m.ID, &m.TeamID, &m.UserID, &m.Role, &m.Status, &ql, &qu, &invitedBy, &m.JoinedAt, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, fmt.Errorf("update team member row: %w", err)
		}
		m.QuotaLimit = &ql
		m.QuotaUsed = &qu
		if invitedBy.Valid {
			v := invitedBy.Int64
			m.InvitedBy = &v
		}
		return &m, nil
	}()
	if err != nil {
		return nil, false, err
	}
	memberDeactivated := statusChanged && status != service.TeamMemberStatusActive
	demotedToMember := roleChanged && role == service.TeamRoleMember
	if memberDeactivated || demotedToMember {
		// 失去管理权限或被停用者不得留下 pending 邀请后门（参考 revokePendingInvitationsByInviterTx）。
		if err := revokePendingInvitationsByInviterTx(ctx, tx, teamID, targetUserID); err != nil {
			return nil, false, err
		}
	}
	if memberDeactivated {
		// 停用/降级后其团队 Key 同步停用（应用层状态联动；重新激活后 Key 不会自动恢复）。
		if err := disableTeamKeysForMemberTx(ctx, tx, teamID, targetUserID); err != nil {
			return nil, false, err
		}
		if deactivateHook != nil {
			if err := deactivateHook(ctx, tx); err != nil {
				return nil, false, err
			}
		}
	}

	// 回填用户展示字段
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(email, ''), COALESCE(username, '') FROM users WHERE id = $1`,
		targetUserID,
	).Scan(&updated.Email, &updated.Username); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("load member user display: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit update member: %w", err)
	}
	return updated, roleChanged || statusChanged, nil
}

// ResetMemberQuotaAtomic 重置成员已用额度（owner/admin；admin 不能重置 owner）。
func (r *teamCollaborationRepo) ResetMemberQuotaAtomic(ctx context.Context, teamID, actorUserID, targetUserID int64) (*service.TeamMember, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin reset member quota tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var actorRole, actorStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, actorUserID,
	).Scan(&actorRole, &actorStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotMember
		}
		return nil, fmt.Errorf("lock actor member: %w", err)
	}
	if actorStatus != service.TeamMemberStatusActive {
		return nil, service.ErrTeamNotMember
	}
	if actorRole != service.TeamRoleOwner && actorRole != service.TeamRoleAdmin {
		return nil, service.ErrTeamForbidden
	}

	var m service.TeamMember
	var ql, qu float64
	var invitedBy sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`UPDATE team_members SET quota_used = 0, updated_at = NOW()
		  WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL
		  RETURNING id, team_id, user_id, role, status, quota_limit::double precision, quota_used::double precision, invited_by, joined_at, created_at, updated_at`,
		teamID, targetUserID,
	).Scan(&m.ID, &m.TeamID, &m.UserID, &m.Role, &m.Status, &ql, &qu, &invitedBy, &m.JoinedAt, &m.CreatedAt, &m.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotMember
		}
		return nil, fmt.Errorf("reset member quota row: %w", err)
	}
	if m.Role == service.TeamRoleOwner && actorRole != service.TeamRoleOwner {
		return nil, service.ErrTeamForbidden
	}
	m.QuotaLimit = &ql
	m.QuotaUsed = &qu
	if invitedBy.Valid {
		v := invitedBy.Int64
		m.InvitedBy = &v
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(email, ''), COALESCE(username, '') FROM users WHERE id = $1`,
		targetUserID,
	).Scan(&m.Email, &m.Username); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load member user display: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reset member quota: %w", err)
	}
	return &m, nil
}

// revokePendingInvitationsByInviterTx 撤销某邀请人在该团队发出的 pending 邀请
// （参考 revokePendingInvitationsByInviterTx：不能留下后门邀请在邀请人失去权限后仍可接受）。
func revokePendingInvitationsByInviterTx(ctx context.Context, tx *sql.Tx, teamID, inviterUserID int64) error {
	if teamID <= 0 || inviterUserID <= 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE team_invitations
		    SET status = $1, updated_at = NOW()
		  WHERE team_id = $2 AND inviter_user_id = $3 AND status = $4`,
		service.TeamInviteStatusRevoked, teamID, inviterUserID, service.TeamInviteStatusPending,
	); err != nil {
		return fmt.Errorf("revoke pending invitations by inviter: %w", err)
	}
	return nil
}

// disableTeamKeysForMemberTx 成员被移除/退出/停用后，停用其在该团队下的团队 Key
// （参考 OnMemberDeactivatedTx → DisableTeamKeysByTeamAndUserIDTx；api_keys 184 触发器会入缓存失效 outbox）。
func disableTeamKeysForMemberTx(ctx context.Context, tx *sql.Tx, teamID, userID int64) error {
	if teamID <= 0 || userID <= 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE api_keys
		    SET status = $1, updated_at = NOW()
		  WHERE team_id = $2 AND user_id = $3 AND deleted_at IS NULL AND status <> $1`,
		service.StatusAPIKeyDisabled, teamID, userID,
	); err != nil {
		return fmt.Errorf("disable team api keys for member: %w", err)
	}
	return nil
}

// disableTeamKeysByTeamTx 团队禁用/解散时停用该团队名下全部团队 Key。
func disableTeamKeysByTeamTx(ctx context.Context, tx *sql.Tx, teamID int64) error {
	if teamID <= 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE api_keys
		    SET status = $1, updated_at = NOW()
		  WHERE team_id = $2 AND deleted_at IS NULL AND status <> $1`,
		service.StatusAPIKeyDisabled, teamID,
	); err != nil {
		return fmt.Errorf("disable team api keys by team: %w", err)
	}
	return nil
}

// lockTeamForMemberMutationTx 成员变更事务先锁团队行（参考锁序 teams → team_members → team_invitations）。
func lockTeamForMemberMutationTx(ctx context.Context, tx *sql.Tx, teamID int64, op string) error {
	var lockedTeamID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	).Scan(&lockedTeamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotFound
		}
		return fmt.Errorf("lock team for %s: %w", op, err)
	}
	return nil
}

// RemoveMemberAtomic 移除成员：不能移除 owner；admin 不能移除 admin/owner。
// 移除为软删（status=removed, deleted_at=NOW()），保留历史行但释放有效成员唯一索引，
// 并撤销被移除者发出的 pending 邀请、停用其团队 Key。
func (r *teamCollaborationRepo) RemoveMemberAtomic(ctx context.Context, teamID, actorUserID, targetUserID int64, deactivateHook service.TeamTxHook) error {
	if r == nil || r.db == nil {
		return errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remove member tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockTeamForMemberMutationTx(ctx, tx, teamID, "remove member"); err != nil {
		return err
	}

	var actorRole, actorStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, actorUserID,
	).Scan(&actorRole, &actorStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotMember
		}
		return fmt.Errorf("lock actor member: %w", err)
	}
	if actorStatus != service.TeamMemberStatusActive {
		return service.ErrTeamNotMember
	}
	if actorRole != service.TeamRoleOwner && actorRole != service.TeamRoleAdmin {
		return service.ErrTeamForbidden
	}

	var tRole string
	if err := tx.QueryRowContext(ctx,
		`SELECT role FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, targetUserID,
	).Scan(&tRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotMember
		}
		return fmt.Errorf("lock target member: %w", err)
	}
	if tRole == service.TeamRoleOwner {
		return service.ErrTeamForbidden
	}
	if actorRole != service.TeamRoleOwner && tRole == service.TeamRoleAdmin {
		return service.ErrTeamForbidden
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_members SET status = $1, deleted_at = NOW(), updated_at = NOW()
		  WHERE team_id = $2 AND user_id = $3 AND deleted_at IS NULL`,
		service.TeamMemberStatusRemoved, teamID, targetUserID,
	); err != nil {
		return fmt.Errorf("remove team member row: %w", err)
	}
	if err := revokePendingInvitationsByInviterTx(ctx, tx, teamID, targetUserID); err != nil {
		return err
	}
	if err := disableTeamKeysForMemberTx(ctx, tx, teamID, targetUserID); err != nil {
		return err
	}
	if deactivateHook != nil {
		if err := deactivateHook(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit remove member: %w", err)
	}
	return nil
}

// LeaveTeamAtomic 主动退出：owner 不可直接退出（须先转让或解散）。
// 与移除一致写软删（status=removed, deleted_at=NOW()），并撤销其 pending 邀请、停用其团队 Key。
func (r *teamCollaborationRepo) LeaveTeamAtomic(ctx context.Context, teamID, userID int64, deactivateHook service.TeamTxHook) error {
	if r == nil || r.db == nil {
		return errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin leave team tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockTeamForMemberMutationTx(ctx, tx, teamID, "leave team"); err != nil {
		return err
	}

	var role, status string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, userID,
	).Scan(&role, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotMember
		}
		return fmt.Errorf("lock leaving member: %w", err)
	}
	if status != service.TeamMemberStatusActive {
		return service.ErrTeamNotMember
	}
	if role == service.TeamRoleOwner {
		return service.ErrTeamOwnerCannotLeave
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE team_members SET status = $1, deleted_at = NOW(), updated_at = NOW()
		  WHERE team_id = $2 AND user_id = $3 AND deleted_at IS NULL`,
		service.TeamMemberStatusRemoved, teamID, userID,
	); err != nil {
		return fmt.Errorf("leave team row: %w", err)
	}
	if err := revokePendingInvitationsByInviterTx(ctx, tx, teamID, userID); err != nil {
		return err
	}
	if err := disableTeamKeysForMemberTx(ctx, tx, teamID, userID); err != nil {
		return err
	}
	if deactivateHook != nil {
		if err := deactivateHook(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit leave team: %w", err)
	}
	return nil
}

// CreateInvitationAtomic 创建邀请：owner 可发 admin/member，admin 只能发 member；
// 必填邮箱的直邀不得与现有成员邮箱重复；挂起邀请上限 50。
func (r *teamCollaborationRepo) CreateInvitationAtomic(ctx context.Context, input service.TeamCreateInvitationInput) (*service.TeamInvitation, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create invitation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	team, err := scanTeamRow(tx.QueryRowContext(ctx,
		`SELECT `+teamSelectColumns+` FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		input.TeamID,
	))
	if err != nil {
		if errors.Is(err, service.ErrTeamNotFound) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for invitation: %w", err)
	}
	if team.Status != service.TeamStatusActive {
		return nil, service.ErrTeamDisabled
	}

	var inviterRole, inviterStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		input.TeamID, input.InviterUserID,
	).Scan(&inviterRole, &inviterStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotMember
		}
		return nil, fmt.Errorf("lock inviter member: %w", err)
	}
	if inviterStatus != service.TeamMemberStatusActive {
		return nil, service.ErrTeamNotMember
	}
	if inviterRole != service.TeamRoleOwner && inviterRole != service.TeamRoleAdmin {
		return nil, service.ErrTeamForbidden
	}
	if input.Role != service.TeamRoleAdmin && input.Role != service.TeamRoleMember {
		return nil, service.ErrTeamInvalidInput
	}
	if input.Role == service.TeamRoleAdmin && inviterRole != service.TeamRoleOwner {
		return nil, service.ErrTeamForbidden
	}

	var pendingCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*)
		   FROM team_invitations
		  WHERE team_id = $1
		    AND status = $2
		    AND expires_at > NOW()
		    AND used_count < max_uses`,
		input.TeamID, service.TeamInviteStatusPending,
	).Scan(&pendingCount); err != nil {
		return nil, fmt.Errorf("count pending team invitations: %w", err)
	}
	if pendingCount >= service.TeamMaxPendingInvitations {
		return nil, service.ErrTeamPendingInvitationsLimit
	}

	inviteeEmail := strings.TrimSpace(input.InviteeEmail)
	if input.InviteType == service.TeamInviteTypeDirect {
		if inviteeEmail == "" {
			return nil, service.ErrTeamInvalidInput
		}
		var existingID int64
		if err := tx.QueryRowContext(ctx,
			`SELECT tm.id
			   FROM team_members tm
			   INNER JOIN users u ON u.id = tm.user_id
			  WHERE tm.team_id = $1
			    AND tm.deleted_at IS NULL
			    AND u.deleted_at IS NULL
			    AND LOWER(u.email) = LOWER($2)
			  LIMIT 1`,
			input.TeamID, inviteeEmail,
		).Scan(&existingID); err == nil {
			return nil, service.ErrTeamAlreadyMember
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("check existing team member by email: %w", err)
		}
	} else {
		inviteeEmail = ""
	}

	var inv service.TeamInvitation
	var inviterUID, inviteeUID sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO team_invitations (
			team_id, inviter_user_id, invitee_user_id, invitee_email,
			invite_type, role, token_hash, token_prefix, max_uses, used_count, status, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 0, $10, $11)
		RETURNING id, team_id, inviter_user_id, invitee_user_id, invitee_email,
		          invite_type, role, token_prefix, max_uses, used_count, status, expires_at, created_at, updated_at`,
		input.TeamID, input.InviterUserID, sql.NullInt64{}, inviteeEmail,
		input.InviteType, input.Role, input.TokenHash, input.TokenPrefix,
		input.MaxUses, service.TeamInviteStatusPending, input.ExpiresAt,
	).Scan(
		&inv.ID, &inv.TeamID, &inviterUID, &inviteeUID, &inv.InviteeEmail,
		&inv.InviteType, &inv.Role, &inv.TokenPrefix, &inv.MaxUses, &inv.UsedCount,
		&inv.Status, &inv.ExpiresAt, &inv.CreatedAt, &inv.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("insert team invitation: %w", err)
	}
	if inviterUID.Valid {
		inv.InviterUserID = inviterUID.Int64
	}
	if inviteeUID.Valid {
		v := inviteeUID.Int64
		inv.InviteeUserID = &v
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create invitation: %w", err)
	}
	return &inv, nil
}

// ListTeamInvitations 团队邀请分页（owner/admin）。
func (r *teamCollaborationRepo) ListTeamInvitations(ctx context.Context, teamID int64, params pagination.PaginationParams) ([]service.TeamInvitation, *pagination.PaginationResult, error) {
	page, pageSize := normalizeTeamPagination(params)
	if r == nil || r.db == nil || teamID <= 0 {
		return []service.TeamInvitation{}, &pagination.PaginationResult{Page: page, PageSize: pageSize}, nil
	}
	var total int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM team_invitations WHERE team_id = $1`,
		teamID,
	).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count team invitations: %w", err)
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT i.id, i.team_id, COALESCE(t.name, ''), i.inviter_user_id, COALESCE(NULLIF(u.username, ''), ''),
		        i.invitee_user_id, i.invitee_email, i.invite_type, i.role, i.token_prefix,
		        i.max_uses, i.used_count, i.status, i.expires_at, i.accepted_by, i.accepted_at,
		        i.created_at, i.updated_at
		   FROM team_invitations i
		   LEFT JOIN teams t ON t.id = i.team_id
		   LEFT JOIN users u ON u.id = i.inviter_user_id
		  WHERE i.team_id = $1
		  ORDER BY i.created_at DESC, i.id DESC
		  LIMIT $2 OFFSET $3`,
		teamID, params.Limit(), params.Offset(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("list team invitations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.TeamInvitation, 0)
	for rows.Next() {
		var inv service.TeamInvitation
		var inviteeID, acceptedBy sql.NullInt64
		var acceptedAt sql.NullTime
		if err := rows.Scan(
			&inv.ID, &inv.TeamID, &inv.TeamName, &inv.InviterUserID, &inv.InviterName,
			&inviteeID, &inv.InviteeEmail, &inv.InviteType, &inv.Role, &inv.TokenPrefix,
			&inv.MaxUses, &inv.UsedCount, &inv.Status, &inv.ExpiresAt, &acceptedBy, &acceptedAt,
			&inv.CreatedAt, &inv.UpdatedAt,
		); err != nil {
			return nil, nil, fmt.Errorf("scan team invitation: %w", err)
		}
		if inviteeID.Valid {
			v := inviteeID.Int64
			inv.InviteeUserID = &v
		}
		if acceptedBy.Valid {
			v := acceptedBy.Int64
			inv.AcceptedBy = &v
		}
		if acceptedAt.Valid {
			tm := acceptedAt.Time
			inv.AcceptedAt = &tm
		}
		items = append(items, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate team invitations: %w", err)
	}
	pages := 0
	if pageSize > 0 {
		pages = int((total + int64(pageSize) - 1) / int64(pageSize))
	}
	return items, &pagination.PaginationResult{Total: total, Page: page, PageSize: pageSize, Pages: pages}, nil
}

// RevokeInvitationAtomic 撤回邀请（owner/admin；admin 不能撤 owner 发出的 admin 邀请）。
func (r *teamCollaborationRepo) RevokeInvitationAtomic(ctx context.Context, teamID, actorUserID, inviteID int64) error {
	if r == nil || r.db == nil {
		return errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin revoke invitation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var actorRole, actorStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, actorUserID,
	).Scan(&actorRole, &actorStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotMember
		}
		return fmt.Errorf("lock actor member: %w", err)
	}
	if actorStatus != service.TeamMemberStatusActive {
		return service.ErrTeamNotMember
	}
	if actorRole != service.TeamRoleOwner && actorRole != service.TeamRoleAdmin {
		return service.ErrTeamForbidden
	}

	var invTeamID int64
	var invRole, invStatus string
	var inviterUID sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT team_id, role, status, inviter_user_id FROM team_invitations WHERE id = $1 AND team_id = $2 FOR UPDATE`,
		inviteID, teamID,
	).Scan(&invTeamID, &invRole, &invStatus, &inviterUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamInvitationNotFound
		}
		return fmt.Errorf("lock invitation for revoke: %w", err)
	}
	if invStatus != service.TeamInviteStatusPending {
		return service.ErrTeamInvitationInvalid
	}
	// admin 不能撤 owner 发出的 admin 邀请
	if actorRole != service.TeamRoleOwner && invRole == service.TeamRoleAdmin {
		return service.ErrTeamForbidden
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE team_invitations SET status = $1, updated_at = NOW() WHERE id = $2`,
		service.TeamInviteStatusRevoked, inviteID,
	); err != nil {
		return fmt.Errorf("revoke invitation row: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit revoke invitation: %w", err)
	}
	return nil
}

// ListMyInvitations 我收到的 pending 邀请（按邮箱匹配或已绑定 invitee_user_id）。
func (r *teamCollaborationRepo) ListMyInvitations(ctx context.Context, userID int64, userEmail string) ([]service.TeamInvitation, error) {
	if r == nil || r.db == nil || userID <= 0 {
		return []service.TeamInvitation{}, nil
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT i.id, i.team_id, COALESCE(t.name, ''), i.inviter_user_id, COALESCE(NULLIF(u.username, ''), ''),
		        i.invitee_user_id, i.invitee_email, i.invite_type, i.role, i.token_prefix,
		        i.max_uses, i.used_count, i.status, i.expires_at, i.accepted_by, i.accepted_at,
		        i.created_at, i.updated_at
		   FROM team_invitations i
		   LEFT JOIN teams t ON t.id = i.team_id
		   LEFT JOIN users u ON u.id = i.inviter_user_id
		  WHERE i.status = 'pending'
		    AND i.expires_at > NOW()
		    AND i.used_count < i.max_uses
		    AND t.deleted_at IS NULL
		    AND (i.invitee_user_id = $1 OR (i.invitee_email <> '' AND LOWER(i.invitee_email) = LOWER($2)))
		  ORDER BY i.created_at DESC, i.id DESC`,
		userID, strings.TrimSpace(userEmail),
	)
	if err != nil {
		return nil, fmt.Errorf("list my invitations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.TeamInvitation, 0)
	for rows.Next() {
		var inv service.TeamInvitation
		var inviteeID, acceptedBy sql.NullInt64
		var acceptedAt sql.NullTime
		if err := rows.Scan(
			&inv.ID, &inv.TeamID, &inv.TeamName, &inv.InviterUserID, &inv.InviterName,
			&inviteeID, &inv.InviteeEmail, &inv.InviteType, &inv.Role, &inv.TokenPrefix,
			&inv.MaxUses, &inv.UsedCount, &inv.Status, &inv.ExpiresAt, &acceptedBy, &acceptedAt,
			&inv.CreatedAt, &inv.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan my invitation: %w", err)
		}
		if inviteeID.Valid {
			v := inviteeID.Int64
			inv.InviteeUserID = &v
		}
		if acceptedBy.Valid {
			v := acceptedBy.Int64
			inv.AcceptedBy = &v
		}
		if acceptedAt.Valid {
			tm := acceptedAt.Time
			inv.AcceptedAt = &tm
		}
		items = append(items, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate my invitations: %w", err)
	}
	return items, nil
}

// GetInvitationPreviewByTokenHash 令牌预览：逐项判定有效性与 invalid_reason。
func (r *teamCollaborationRepo) GetInvitationPreviewByTokenHash(ctx context.Context, tokenHash string, viewerUserID int64) (*service.TeamInvitationPreview, error) {
	if r == nil || r.db == nil || tokenHash == "" {
		return nil, service.ErrTeamInvitationNotFound
	}
	var p service.TeamInvitationPreview
	var status string
	var maxUses, usedCount int
	var teamDeletedAt sql.NullTime
	var inviteeUID sql.NullInt64
	var inviteeEmail string
	var inviterRole, inviterStatus sql.NullString
	var previouslyRemoved bool
	err := r.db.QueryRowContext(ctx,
		`SELECT t.id, t.name, t.description, t.status, t.deleted_at,
		        i.role, i.invite_type, COALESCE(NULLIF(u.username, ''), 'Team Admin'),
		        i.expires_at, i.status, i.max_uses, i.used_count, i.invitee_user_id, i.invitee_email,
		        invm.role, invm.status,
		        EXISTS (SELECT 1 FROM team_members prior WHERE prior.invitation_id = i.id
		                  AND prior.user_id = $2 AND prior.deleted_at IS NOT NULL)
		   FROM team_invitations i
		   INNER JOIN teams t ON t.id = i.team_id
		   LEFT JOIN users u ON u.id = i.inviter_user_id
		   LEFT JOIN team_members invm ON invm.team_id = i.team_id AND invm.user_id = i.inviter_user_id AND invm.deleted_at IS NULL
		  WHERE i.token_hash = $1`,
		tokenHash, viewerUserID,
	).Scan(
		&p.TeamID, &p.TeamName, &p.TeamDescription, &p.TeamStatus, &teamDeletedAt,
		&p.Role, &p.InviteType, &p.InviterName,
		&p.ExpiresAt, &status, &maxUses, &usedCount, &inviteeUID, &inviteeEmail,
		&inviterRole, &inviterStatus, &previouslyRemoved,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamInvitationNotFound
		}
		return nil, fmt.Errorf("preview invitation: %w", err)
	}

	p.Valid = true
	switch {
	case teamDeletedAt.Valid:
		p.Valid = false
		p.InvalidReason = "TEAM_NOT_FOUND"
	case p.TeamStatus != service.TeamStatusActive:
		p.Valid = false
		p.InvalidReason = "TEAM_DISABLED"
	case previouslyRemoved:
		p.Valid = false
		p.InvalidReason = "INVITATION_ACCEPTED"
	case status != service.TeamInviteStatusPending:
		p.Valid = false
		p.InvalidReason = "INVITATION_" + strings.ToUpper(status)
	case !p.ExpiresAt.After(time.Now()):
		p.Valid = false
		p.InvalidReason = "INVITATION_EXPIRED"
	case usedCount >= maxUses:
		p.Valid = false
		p.InvalidReason = "INVITATION_MAX_USES_REACHED"
	case !inviterRole.Valid || !inviterStatus.Valid || inviterStatus.String != service.TeamMemberStatusActive:
		p.Valid = false
		p.InvalidReason = "INVITATION_REVOKED"
	case p.Role == service.TeamRoleAdmin && inviterRole.String != service.TeamRoleOwner:
		p.Valid = false
		p.InvalidReason = "INVITATION_REVOKED"
	case p.Role == service.TeamRoleMember && inviterRole.String != service.TeamRoleOwner && inviterRole.String != service.TeamRoleAdmin:
		p.Valid = false
		p.InvalidReason = "INVITATION_REVOKED"
	}

	if viewerUserID > 0 {
		var memberID int64
		if err := r.db.QueryRowContext(ctx,
			`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			p.TeamID, viewerUserID,
		).Scan(&memberID); err == nil {
			p.AlreadyMember = true
		}
		if p.Valid {
			var viewerEmail string
			if err := r.db.QueryRowContext(ctx,
				`SELECT email FROM users WHERE id = $1 AND deleted_at IS NULL`,
				viewerUserID,
			).Scan(&viewerEmail); err == nil {
				if p.InviteType == service.TeamInviteTypeDirect {
					if inviteeUID.Valid && inviteeUID.Int64 != viewerUserID {
						p.Valid = false
						p.InvalidReason = "TEAM_INVITATION_WRONG_TARGET"
					} else if !inviteeUID.Valid && inviteeEmail != "" && !strings.EqualFold(inviteeEmail, viewerEmail) {
						p.Valid = false
						p.InvalidReason = "TEAM_INVITATION_WRONG_TARGET"
					}
				}
			}
		}
	}

	return &p, nil
}

// AcceptInvitationByTokenHashAtomic 按令牌接受（一次性消费：条件更新 used_count/status）。
func (r *teamCollaborationRepo) AcceptInvitationByTokenHashAtomic(ctx context.Context, tokenHash string, userID int64) (*service.TeamMember, error) {
	return r.acceptInvitationAtomic(ctx, `WHERE token_hash = $1`, tokenHash, userID, false)
}

// AcceptInvitationByIDAtomic 按邀请 ID 接受（限 direct；链接邀请必须用令牌）。
func (r *teamCollaborationRepo) AcceptInvitationByIDAtomic(ctx context.Context, inviteID, userID int64) (*service.TeamMember, error) {
	return r.acceptInvitationAtomic(ctx, `WHERE id = $1`, inviteID, userID, true)
}

func (r *teamCollaborationRepo) acceptInvitationAtomic(ctx context.Context, whereClause string, arg any, userID int64, directOnly bool) (*service.TeamMember, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin accept invitation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 先查 team_id 再按 teams -> team_invitations -> users 全局锁序加锁，避免死锁。
	var teamID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT team_id FROM team_invitations `+whereClause,
		arg,
	).Scan(&teamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamInvitationNotFound
		}
		return nil, fmt.Errorf("lookup invitation team for accept: %w", err)
	}

	team, err := scanTeamRow(tx.QueryRowContext(ctx,
		`SELECT `+teamSelectColumns+` FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	))
	if err != nil {
		if errors.Is(err, service.ErrTeamNotFound) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for accept invitation: %w", err)
	}
	if team.Status != service.TeamStatusActive {
		return nil, service.ErrTeamDisabled
	}

	var invID, lockedTeamID int64
	var inviterUID, inviteeUID sql.NullInt64
	var inviteeEmail, inviteType, role, invStatus string
	var maxUses, usedCount int
	var expiresAt time.Time
	query := `SELECT id, team_id, inviter_user_id, invitee_user_id, invitee_email,
	                 invite_type, role, max_uses, used_count, status, expires_at
	            FROM team_invitations ` + whereClause + ` FOR UPDATE`
	if err := tx.QueryRowContext(ctx, query, arg).Scan(
		&invID, &lockedTeamID, &inviterUID, &inviteeUID, &inviteeEmail,
		&inviteType, &role, &maxUses, &usedCount, &invStatus, &expiresAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamInvitationNotFound
		}
		return nil, fmt.Errorf("lock invitation for accept: %w", err)
	}
	if lockedTeamID != team.ID {
		return nil, service.ErrTeamInvitationNotFound
	}
	if directOnly && inviteType != service.TeamInviteTypeDirect {
		return nil, service.ErrTeamInvitationInvalid
	}

	// Retrying the original acceptance may read its active membership. A new
	// invitation after removal creates a different row, even for the same user.
	if usedCount > 0 && (invStatus == service.TeamInviteStatusPending || invStatus == service.TeamInviteStatusAccepted) {
		member, err := scanTeamMember(tx.QueryRowContext(ctx, `
			SELECT tm.id, tm.team_id, tm.user_id, u.email, u.username, tm.role,
			       CASE WHEN tm.deleted_at IS NULL THEN tm.status ELSE 'removed' END,
			       tm.quota_limit::double precision, tm.quota_used::double precision,
			       tm.invited_by, tm.joined_at, tm.created_at, tm.updated_at
			  FROM team_members tm
			  JOIN users u ON u.id = tm.user_id AND u.deleted_at IS NULL AND u.status = $4
			  JOIN team_invitations i ON i.team_id = tm.team_id AND i.id = $3
			 WHERE tm.team_id = $1 AND tm.user_id = $2
			   AND (tm.invitation_id = i.id OR
			       (tm.invitation_id IS NULL AND i.accepted_by = tm.user_id AND i.accepted_at = tm.joined_at))`,
			teamID, userID, invID, service.StatusActive,
		))
		if err == nil {
			// A shared invitation may have unused capacity for other recipients.
			if member.Status != service.TeamMemberStatusActive {
				return nil, service.ErrTeamInvitationInvalid
			}
			return member, nil
		}
		if !errors.Is(err, service.ErrTeamNotMember) {
			return nil, err
		}
	}

	// 一次性消费的核心守卫：状态必须仍为 pending、未超使用次数、未过期。
	if invStatus != service.TeamInviteStatusPending || usedCount >= maxUses || !expiresAt.After(time.Now()) {
		return nil, service.ErrTeamInvitationInvalid
	}

	// 复核邀请人当前仍持有对应角色的有效权限（降级/移除的管理员不能留后门）。
	if !inviterUID.Valid || inviterUID.Int64 <= 0 {
		return nil, service.ErrTeamInvitationInvalid
	}
	var inviterRole, inviterStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR SHARE`,
		teamID, inviterUID.Int64,
	).Scan(&inviterRole, &inviterStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamInvitationInvalid
		}
		return nil, fmt.Errorf("verify inviter membership on accept: %w", err)
	}
	if inviterStatus != service.TeamMemberStatusActive {
		return nil, service.ErrTeamInvitationInvalid
	}
	switch role {
	case service.TeamRoleAdmin:
		if inviterRole != service.TeamRoleOwner {
			return nil, service.ErrTeamInvitationInvalid
		}
	case service.TeamRoleMember:
		if inviterRole != service.TeamRoleOwner && inviterRole != service.TeamRoleAdmin {
			return nil, service.ErrTeamInvitationInvalid
		}
	default:
		return nil, service.ErrTeamInvitationInvalid
	}

	var existingMemberID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, userID,
	).Scan(&existingMemberID); err == nil {
		return nil, service.ErrTeamAlreadyMember
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check existing membership on accept: %w", err)
	}

	var userEmail, userUsername, userStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT email, username, status FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		userID,
	).Scan(&userEmail, &userUsername, &userStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUserNotFound
		}
		return nil, fmt.Errorf("lock invitee user on accept: %w", err)
	}
	if userStatus != service.StatusActive {
		return nil, service.ErrTeamForbidden
	}

	if inviteType == service.TeamInviteTypeDirect {
		if inviteeUID.Valid {
			if inviteeUID.Int64 != userID {
				return nil, service.ErrTeamInvitationWrongTarget
			}
		} else if inviteeEmail == "" || !strings.EqualFold(inviteeEmail, userEmail) {
			return nil, service.ErrTeamInvitationWrongTarget
		}
	}

	var activeMembers int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND status = $2 AND deleted_at IS NULL`,
		teamID, service.TeamMemberStatusActive,
	).Scan(&activeMembers); err != nil {
		return nil, fmt.Errorf("count active members on accept: %w", err)
	}
	if activeMembers >= team.MaxMembers {
		return nil, service.ErrTeamMemberLimitReached
	}

	var member service.TeamMember
	var quotaLimit, quotaUsed float64
	var invitedByOut sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used, invited_by, invitation_id)
		 VALUES ($1, $2, $3, $4, 0, 0, $5, $6)
		 RETURNING id, team_id, user_id, role, status, quota_limit::double precision, quota_used::double precision, invited_by, joined_at, created_at, updated_at`,
		teamID, userID, role, service.TeamMemberStatusActive, inviterUID, invID,
	).Scan(
		&member.ID, &member.TeamID, &member.UserID, &member.Role, &member.Status,
		&quotaLimit, &quotaUsed, &invitedByOut, &member.JoinedAt, &member.CreatedAt, &member.UpdatedAt,
	); err != nil {
		if isUniqueViolation(err) {
			return nil, service.ErrTeamAlreadyMember
		}
		return nil, fmt.Errorf("insert accepted team member: %w", err)
	}
	member.Email = userEmail
	member.Username = userUsername
	member.QuotaLimit = &quotaLimit
	member.QuotaUsed = &quotaUsed
	if invitedByOut.Valid {
		v := invitedByOut.Int64
		member.InvitedBy = &v
	}

	newStatus := service.TeamInviteStatusPending
	if usedCount+1 >= maxUses {
		newStatus = service.TeamInviteStatusAccepted
	}
	// 条件更新：只有仍处于 pending 且 used_count 未变时才消费，杜绝并发重复消费。
	res, err := tx.ExecContext(ctx,
		`UPDATE team_invitations
		    SET used_count = used_count + 1,
		        status = $1,
		        accepted_by = $2,
		        accepted_at = NOW(),
		        updated_at = NOW()
		  WHERE id = $3 AND status = $4 AND used_count = $5`,
		newStatus, userID, invID, service.TeamInviteStatusPending, usedCount,
	)
	if err != nil {
		return nil, fmt.Errorf("update invitation accepted: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, service.ErrTeamInvitationInvalid
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit accept invitation: %w", err)
	}
	return &member, nil
}

// DeclineInvitationAtomic 拒绝直邀：仅目标本人、仅 direct、仅 pending 且未过期。
func (r *teamCollaborationRepo) DeclineInvitationAtomic(ctx context.Context, inviteID, userID int64) error {
	if r == nil || r.db == nil {
		return errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin decline invitation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var teamID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT team_id FROM team_invitations WHERE id = $1`,
		inviteID,
	).Scan(&teamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamInvitationNotFound
		}
		return fmt.Errorf("lookup invitation team for decline: %w", err)
	}

	var lockedTeamID int64
	var inviteeUID sql.NullInt64
	var inviteeEmail, inviteType, status string
	var expiresAt time.Time
	if err := tx.QueryRowContext(ctx,
		`SELECT team_id, invitee_user_id, invitee_email, invite_type, status, expires_at
		   FROM team_invitations
		  WHERE id = $1
		  FOR UPDATE`,
		inviteID,
	).Scan(&lockedTeamID, &inviteeUID, &inviteeEmail, &inviteType, &status, &expiresAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamInvitationNotFound
		}
		return fmt.Errorf("lock invitation for decline: %w", err)
	}
	if lockedTeamID != teamID || inviteType != service.TeamInviteTypeDirect || status != service.TeamInviteStatusPending || !expiresAt.After(time.Now()) {
		return service.ErrTeamInvitationInvalid
	}

	var userEmail string
	if err := tx.QueryRowContext(ctx,
		`SELECT email FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		userID,
	).Scan(&userEmail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrUserNotFound
		}
		return fmt.Errorf("lock user for decline: %w", err)
	}
	if inviteeUID.Valid {
		if inviteeUID.Int64 != userID {
			return service.ErrTeamInvitationWrongTarget
		}
	} else if inviteeEmail == "" || !strings.EqualFold(inviteeEmail, userEmail) {
		return service.ErrTeamInvitationWrongTarget
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_invitations SET status = $1, updated_at = NOW() WHERE id = $2`,
		service.TeamInviteStatusDeclined, inviteID,
	); err != nil {
		return fmt.Errorf("update invitation declined: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit decline invitation: %w", err)
	}
	return nil
}
