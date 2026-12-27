package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 管理端团队仓储（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 repository/team_repo.go 管理端分支
// （ListAllTeams / adminUpdateTeamTx / adminAdjustTeamBalanceTx / adminRemoveMemberTx 等）。
//
// 本机适配：无 live outbox → 管理端改余额直接落 teams.balance 并写 ledger；
// 无 subsite → 管理端改团队不带 subsite 校验。

const teamAdminSelectColumns = `
	t.id, t.name, t.description, t.owner_user_id, t.status,
	t.balance::double precision, t.frozen_balance::double precision,
	t.max_members, t.max_api_keys, t.allow_member_key_creation,
	t.created_at, t.updated_at, t.deleted_at`

// scanAdminTeamRow 扫描管理端团队行。
func scanAdminTeamRow(scanner interface{ Scan(...any) error }) (*service.Team, error) {
	var t service.Team
	var deletedAt sql.NullTime
	if err := scanner.Scan(
		&t.ID, &t.Name, &t.Description, &t.OwnerUserID, &t.Status,
		&t.Balance, &t.FrozenBalance,
		&t.MaxMembers, &t.MaxAPIKeys, &t.AllowMemberKeyCreation,
		&t.CreatedAt, &t.UpdatedAt, &deletedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, err
	}
	if deletedAt.Valid {
		v := deletedAt.Time
		t.DeletedAt = &v
	}
	return &t, nil
}

// ListAllTeams 管理端分页列出所有团队（status 过滤，含已软删）。
func (r *teamCollaborationRepo) ListAllTeams(ctx context.Context, params pagination.PaginationParams, status, search string) ([]service.Team, *pagination.PaginationResult, error) {
	page, pageSize := normalizeTeamPagination(params)
	if r == nil || r.db == nil {
		return []service.Team{}, &pagination.PaginationResult{Page: page, PageSize: pageSize}, nil
	}
	where := []string{"1 = 1"}
	args := []any{}
	if s := strings.TrimSpace(status); s != "" {
		args = append(args, s)
		where = append(where, fmt.Sprintf("t.status = $%d", len(args)))
	}
	if q := strings.TrimSpace(search); q != "" {
		args = append(args, "%"+q+"%")
		where = append(where, fmt.Sprintf("t.name ILIKE $%d", len(args)))
	}
	whereSQL := strings.Join(where, " AND ")

	var total int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM teams t WHERE `+whereSQL, args...,
	).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count admin teams: %w", err)
	}

	args = append(args, params.Limit(), params.Offset())
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+teamAdminSelectColumns+`
		   FROM teams t
		  WHERE `+whereSQL+`
		  ORDER BY t.created_at DESC, t.id DESC
		  LIMIT $`+fmt.Sprint(len(args)-1)+` OFFSET $`+fmt.Sprint(len(args)),
		args...,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("list admin teams: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.Team, 0)
	for rows.Next() {
		team, err := scanAdminTeamRow(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("scan admin team: %w", err)
		}
		items = append(items, *team)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate admin teams: %w", err)
	}
	pages := 0
	if pageSize > 0 {
		pages = int((total + int64(pageSize) - 1) / int64(pageSize))
	}
	return items, &pagination.PaginationResult{Total: total, Page: page, PageSize: pageSize, Pages: pages}, nil
}

// GetTeamByIDIncludingDeleted 管理端可读已软删团队。
func (r *teamCollaborationRepo) GetTeamByIDIncludingDeleted(ctx context.Context, teamID int64) (*service.Team, error) {
	if r == nil || r.db == nil || teamID <= 0 {
		return nil, service.ErrTeamNotFound
	}
	return scanAdminTeamRow(r.db.QueryRowContext(ctx,
		`SELECT `+teamAdminSelectColumns+` FROM teams t WHERE t.id = $1`, teamID,
	))
}

// AdminUpdateTeamAtomic 管理端改团队配置（nil = 不修改）。
func (r *teamCollaborationRepo) AdminUpdateTeamAtomic(ctx context.Context, teamID int64, name *string, maxAPIKeys *int, allowMemberKeyCreation *bool) (*service.Team, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	sets := []string{"updated_at = NOW()"}
	args := []any{}
	add := func(sqlPart string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf(sqlPart, len(args)))
	}
	if name != nil {
		add("name = $%d", *name)
	}
	if maxAPIKeys != nil {
		add("max_api_keys = $%d", *maxAPIKeys)
	}
	if allowMemberKeyCreation != nil {
		add("allow_member_key_creation = $%d", *allowMemberKeyCreation)
	}
	if len(args) == 0 {
		return r.GetTeamByIDIncludingDeleted(ctx, teamID)
	}
	args = append(args, teamID)
	return scanAdminTeamRow(r.db.QueryRowContext(ctx,
		`UPDATE teams t SET `+strings.Join(sets, ", ")+`
		  WHERE t.id = $`+fmt.Sprint(len(args))+`
		  RETURNING `+teamAdminSelectColumns,
		args...,
	))
}

// AdminSetTeamStatusAtomic 启用 / 禁用团队；禁用时批量停用名下团队 Key。
func (r *teamCollaborationRepo) AdminSetTeamStatusAtomic(ctx context.Context, teamID int64, status string) (*service.Team, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	if status != service.TeamStatusActive && status != service.TeamStatusDisabled {
		return nil, service.ErrTeamInvalidInput
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin admin set team status tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, teamID,
	).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for admin status: %w", err)
	}

	updated, err := scanAdminTeamRow(tx.QueryRowContext(ctx,
		`UPDATE teams t SET status = $1, updated_at = NOW()
		  WHERE t.id = $2 AND t.deleted_at IS NULL
		  RETURNING `+teamAdminSelectColumns,
		status, teamID,
	))
	if err != nil {
		return nil, fmt.Errorf("admin set team status: %w", err)
	}

	if status == service.TeamStatusDisabled {
		if _, err := tx.ExecContext(ctx,
			`UPDATE api_keys SET status = $1, updated_at = NOW()
			  WHERE team_id = $2 AND deleted_at IS NULL AND status <> $1`,
			service.StatusAPIKeyDisabled, teamID,
		); err != nil {
			return nil, fmt.Errorf("disable team keys on admin status change: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit admin set team status: %w", err)
	}
	return updated, nil
}

// AdminAdjustTeamBalanceAtomic 管理端调账：写 admin_adjust 账本，金额可正可负。
func (r *teamCollaborationRepo) AdminAdjustTeamBalanceAtomic(ctx context.Context, teamID, adminUserID int64, amount float64, refID, note string) (*service.TeamWalletLedgerEntry, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	amtDec := teamTrunc8(teamParseDecimal(fmt.Sprintf("%.8f", amount)))
	if amtDec.IsZero() {
		return nil, service.ErrTeamInvalidAmount
	}
	if refID == "" {
		hex, err := generateRepoTeamRefID(8)
		if err != nil {
			return nil, err
		}
		refID = "adj:" + hex
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin admin adjust tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::bigint)`, teamBalanceWithdrawLockKey(teamID)); err != nil {
		return nil, fmt.Errorf("lock team adjust gate: %w", err)
	}

	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, teamID,
	).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for admin adjust: %w", err)
	}

	if existing, existingAmt, err := r.findTeamLedgerByRefTx(ctx, tx, teamID, refID); err != nil {
		return nil, err
	} else if existing != nil {
		if existing.Action != service.TeamWalletActionAdminAdjust || !existingAmt.Equal(amtDec) {
			return nil, service.ErrTeamRefIDConflict
		}
		return existing, nil
	}

	var newBalRaw string
	if err := tx.QueryRowContext(ctx,
		`UPDATE teams SET balance = balance + $1, updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL
		  RETURNING balance::text`,
		amtDec.StringFixed(8), teamID,
	).Scan(&newBalRaw); err != nil {
		return nil, fmt.Errorf("admin adjust team balance: %w", err)
	}
	newBalDec := teamTrunc8(teamParseDecimal(newBalRaw))
	newBalFloat, _ := newBalDec.Float64()

	var entry service.TeamWalletLedgerEntry
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO team_wallet_ledger (
			team_id, actor_user_id, action, amount, team_balance_after, user_balance_after, ref_id, note
		) VALUES ($1, $2, $3, $4, $5, NULL, $6, $7)
		RETURNING id, created_at`,
		teamID, adminUserID, service.TeamWalletActionAdminAdjust,
		amtDec.StringFixed(8), newBalDec.StringFixed(8), refID, note,
	).Scan(&entry.ID, &entry.CreatedAt); err != nil {
		if isUniqueViolation(err) {
			return nil, service.ErrTeamRefIDConflict
		}
		return nil, fmt.Errorf("insert admin adjust ledger: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit admin adjust: %w", err)
	}

	amtFloat, _ := amtDec.Float64()
	entry.TeamID = teamID
	entry.ActorUserID = adminUserID
	entry.Action = service.TeamWalletActionAdminAdjust
	entry.Amount = amtFloat
	entry.TeamBalanceAfter = newBalFloat
	entry.RefID = refID
	entry.Note = note
	return &entry, nil
}

// ListUserTeams 管理端列出某用户所属的团队。
func (r *teamCollaborationRepo) ListUserTeams(ctx context.Context, userID int64) ([]service.TeamMembershipRecord, error) {
	if r == nil || r.db == nil || userID <= 0 {
		return []service.TeamMembershipRecord{}, nil
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT t.id, t.name, t.owner_user_id, t.status, tm.role, tm.status, tm.joined_at
		   FROM team_members tm
		   INNER JOIN teams t ON t.id = tm.team_id AND t.deleted_at IS NULL
		  WHERE tm.user_id = $1 AND tm.deleted_at IS NULL
		  ORDER BY tm.joined_at DESC, t.id DESC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list user teams: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]service.TeamMembershipRecord, 0)
	for rows.Next() {
		var rec service.TeamMembershipRecord
		if err := rows.Scan(&rec.TeamID, &rec.TeamName, &rec.OwnerUserID, &rec.TeamStatus, &rec.Role, &rec.MemberStatus, &rec.JoinedAt); err != nil {
			return nil, fmt.Errorf("scan user team record: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user team records: %w", err)
	}
	return out, nil
}

// AdminRemoveMemberAtomic 管理端移除成员（不能移除 owner）。
// 与用户面一致：软删成员行 + 撤销其 pending 邀请 + 停用其团队 Key + 锁团队行。
func (r *teamCollaborationRepo) AdminRemoveMemberAtomic(ctx context.Context, teamID, userID int64) error {
	if r == nil || r.db == nil {
		return errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin admin remove member tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockTeamForMemberMutationTx(ctx, tx, teamID, "admin remove member"); err != nil {
		return err
	}

	var role string
	if err := tx.QueryRowContext(ctx,
		`SELECT role FROM team_members
		  WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, userID,
	).Scan(&role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotMember
		}
		return fmt.Errorf("lock member for admin removal: %w", err)
	}
	if role == service.TeamRoleOwner {
		return service.ErrTeamForbidden
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_members SET status = $1, deleted_at = NOW(), updated_at = NOW()
		  WHERE team_id = $2 AND user_id = $3 AND deleted_at IS NULL`,
		service.TeamMemberStatusRemoved, teamID, userID,
	); err != nil {
		return fmt.Errorf("admin remove member: %w", err)
	}
	if err := revokePendingInvitationsByInviterTx(ctx, tx, teamID, userID); err != nil {
		return err
	}
	if err := disableTeamKeysForMemberTx(ctx, tx, teamID, userID); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit admin remove member: %w", err)
	}
	return nil
}

// generateRepoTeamRefID 管理端调账 refID 生成（本仓库内独立实现，避免依赖 service 私有函数）。
func generateRepoTeamRefID(numBytes int) (string, error) {
	if numBytes <= 0 {
		numBytes = 8
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

var _ = time.Now
