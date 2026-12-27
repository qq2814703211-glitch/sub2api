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
	"github.com/shopspring/decimal"
)

// 团队钱包 / 所有权 / 解散 / 用量 持久层（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 repository/team_repo.go
// （DepositToTeamAtomic/WithdrawFromTeamAtomic/ListWalletLedger/
// TransferOwnershipAtomic/dissolveTeamAtomicCore/GetTeamUsageSummary）。
//
// 本机适配：
//   - 无 billing_balance_settlements → 团队可用余额直接取 teams.balance；
//     未结算扣减这一层不存在，故 withdraw 不再扣减「未结算团队结算额」，
//     但保留「该团队名下仍有未结束批图任务则不可提现」的安全闸（本机批图按
//     api_keys.team_id 归属团队）。
//   - 无 live_team_balance_adjustment_outbox → 不做跨实例实时余额同步。
//   - 无 users.balance_disabled → deposit 不再校验该开关。
//   - 无 subsite → transfer 不再有 TEAM_SITE_MISMATCH 分支。

// teamOwnerWithdrawLockMask 与计费侧共享的每团队 advisory xact 锁命名空间。
// 提现/转让/解散用独占锁，团队计费写入用共享锁，两者互斥。
const teamOwnerWithdrawLockMask int64 = 0x5442574C00000000

func teamBalanceWithdrawLockKey(teamID int64) int64 {
	return teamOwnerWithdrawLockMask + teamID
}

// teamBatchImageActiveStatuses 本机 batch_image_jobs 的未结束状态集合。
var teamBatchImageActiveStatuses = []string{"created", "uploading", "submitted", "running", "indexing", "settling"}

func scanTeamWalletLedgerRow(row interface{ Scan(...any) error }) (*service.TeamWalletLedgerEntry, decimal.Decimal, error) {
	var entry service.TeamWalletLedgerEntry
	var amtRaw, teamBalRaw string
	var userBalRaw sql.NullString
	err := row.Scan(
		&entry.ID, &entry.TeamID, &entry.ActorUserID, &entry.Action,
		&amtRaw, &teamBalRaw, &userBalRaw, &entry.RefID, &entry.Note, &entry.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, decimal.Zero, nil
		}
		return nil, decimal.Zero, err
	}
	amtDec := teamTrunc8(teamParseDecimal(amtRaw))
	entry.Amount, _ = amtDec.Float64()
	entry.TeamBalanceAfter, _ = teamTrunc8(teamParseDecimal(teamBalRaw)).Float64()
	if userBalRaw.Valid {
		v, _ := teamTrunc8(teamParseDecimal(userBalRaw.String)).Float64()
		entry.UserBalanceAfter = &v
	}
	return &entry, amtDec, nil
}

const teamLedgerSelectColumns = `id, team_id, actor_user_id, action, amount::text, team_balance_after::text, user_balance_after::text, ref_id, note, created_at`

// findTeamLedgerByRefTx 幂等：同 ref_id 已存在时按 action/actor/amount 严格比对。
func (r *teamCollaborationRepo) findTeamLedgerByRefTx(ctx context.Context, tx *sql.Tx, teamID int64, refID string) (*service.TeamWalletLedgerEntry, decimal.Decimal, error) {
	return scanTeamWalletLedgerRow(tx.QueryRowContext(ctx,
		`SELECT `+teamLedgerSelectColumns+` FROM team_wallet_ledger WHERE team_id = $1 AND ref_id = $2`,
		teamID, refID,
	))
}

// sumOwnerWithdrawableTeamCapTx 计算 owner 可提现上限：
// 只看「上一次团队余额归零之后」的流水，避免把成员存入的钱提走。
func sumOwnerWithdrawableTeamCapTx(ctx context.Context, tx *sql.Tx, teamID, ownerUserID int64) (decimal.Decimal, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `
		WITH last_zero AS (
			SELECT COALESCE(MAX(CASE WHEN team_balance_after <= 0 THEN id ELSE 0 END), 0) AS after_zero_id,
			       COALESCE(MAX(CASE WHEN team_balance_after - amount <= 0 THEN id ELSE 0 END), 0) AS before_zero_id
			  FROM team_wallet_ledger
			 WHERE team_id = $1
		)
		SELECT COALESCE(SUM(
			CASE
				WHEN l.action = 'deposit' AND l.actor_user_id = $2 THEN l.amount
				WHEN l.action = 'withdraw' AND l.actor_user_id = $2 THEN l.amount
				WHEN l.action = 'admin_adjust' THEN l.amount
				ELSE 0
			END
		), 0)::text
		  FROM team_wallet_ledger l, last_zero z
		 WHERE l.team_id = $1
		   AND l.id > z.after_zero_id
		   AND l.id >= z.before_zero_id
	`, teamID, ownerUserID).Scan(&raw)
	if err != nil {
		return decimal.Zero, fmt.Errorf("compute owner withdrawable team cap: %w", err)
	}
	capDec := teamTrunc8(teamParseDecimal(raw))
	if capDec.IsNegative() {
		return decimal.Zero, nil
	}
	return capDec, nil
}

// teamHasActiveBatchImageJobsTx 该团队名下是否还有未结束的批图任务（提现/解散安全闸）。
func (r *teamCollaborationRepo) teamHasActiveBatchImageJobsTx(ctx context.Context, tx *sql.Tx, teamID int64) (bool, error) {
	var marker int
	err := tx.QueryRowContext(ctx,
		`SELECT 1
		   FROM batch_image_jobs j
		   INNER JOIN api_keys k ON k.id = j.api_key_id
		  WHERE k.team_id = $1
		    AND j.status = ANY($2)
		  LIMIT 1`,
		teamID, pq.Array(teamBatchImageActiveStatuses),
	).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check team active batch image jobs: %w", err)
	}
	return true, nil
}

// DepositToTeamAtomic owner/admin 用个人余额给团队充值。
// 团队禁用时仅允许 owner 补缴欠款（上限 = |team.balance|）。
func (r *teamCollaborationRepo) DepositToTeamAtomic(ctx context.Context, teamID, actorUserID int64, amount decimal.Decimal, refID, note string) (*service.TeamWalletTransferResult, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	amtDec := teamTrunc8(amount)
	if !amtDec.IsPositive() {
		return nil, service.ErrTeamInvalidAmount
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin deposit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var teamStatus, teamBalRaw string
	if err := tx.QueryRowContext(ctx,
		`SELECT status, balance::text FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	).Scan(&teamStatus, &teamBalRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for deposit: %w", err)
	}
	teamBalDec := teamTrunc8(teamParseDecimal(teamBalRaw))

	var role, memberStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, actorUserID,
	).Scan(&role, &memberStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotMember
		}
		return nil, fmt.Errorf("lock actor member for deposit: %w", err)
	}
	if memberStatus != service.TeamMemberStatusActive {
		return nil, service.ErrTeamNotMember
	}
	if role != service.TeamRoleOwner && role != service.TeamRoleAdmin {
		return nil, service.ErrTeamForbidden
	}

	if existing, existingAmt, err := r.findTeamLedgerByRefTx(ctx, tx, teamID, refID); err != nil {
		return nil, fmt.Errorf("check deposit ref_id: %w", err)
	} else if existing != nil {
		if existing.Action != service.TeamWalletActionDeposit || existing.ActorUserID != actorUserID || !existingAmt.Equal(amtDec) {
			return nil, service.ErrTeamRefIDConflict
		}
		var uBal float64
		if existing.UserBalanceAfter != nil {
			uBal = *existing.UserBalanceAfter
		}
		return &service.TeamWalletTransferResult{
			Ledger:           existing,
			TeamBalance:      existing.TeamBalanceAfter,
			UserBalance:      uBal,
			IdempotentReplay: true,
		}, nil
	}

	if teamStatus != service.TeamStatusActive {
		// 禁用团队仅允许 owner 补缴欠款，且不得超过欠款额度。
		if teamStatus != service.TeamStatusDisabled || role != service.TeamRoleOwner || !teamBalDec.IsNegative() {
			return nil, service.ErrTeamDisabled
		}
		if amtDec.GreaterThan(teamBalDec.Abs()) {
			return nil, service.ErrTeamInvalidAmount
		}
	}

	var userBalRaw, userStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT balance::text, status FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		actorUserID,
	).Scan(&userBalRaw, &userStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUserNotFound
		}
		return nil, fmt.Errorf("lock actor user for deposit: %w", err)
	}
	if userStatus != service.StatusActive {
		return nil, service.ErrTeamForbidden
	}
	// 本机 users.balance 已扣掉了批图冻结额，无需再减 frozen_balance。
	if teamTrunc8(teamParseDecimal(userBalRaw)).LessThan(amtDec) {
		return nil, service.ErrTeamUserInsufficientFunds
	}

	var newUserBalRaw string
	if err := tx.QueryRowContext(ctx,
		`UPDATE users SET balance = balance - $1, updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL
		  RETURNING balance::text`,
		amtDec.StringFixed(8), actorUserID,
	).Scan(&newUserBalRaw); err != nil {
		return nil, fmt.Errorf("debit user balance: %w", err)
	}

	var newTeamBalRaw string
	if err := tx.QueryRowContext(ctx,
		`UPDATE teams SET balance = balance + $1, updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL
		  RETURNING balance::text`,
		amtDec.StringFixed(8), teamID,
	).Scan(&newTeamBalRaw); err != nil {
		return nil, fmt.Errorf("credit team balance: %w", err)
	}

	newUserBal := teamTrunc8(teamParseDecimal(newUserBalRaw))
	newTeamBal := teamTrunc8(teamParseDecimal(newTeamBalRaw))

	var entry service.TeamWalletLedgerEntry
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO team_wallet_ledger (
			team_id, actor_user_id, action, amount, team_balance_after, user_balance_after, ref_id, note
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at`,
		teamID, actorUserID, service.TeamWalletActionDeposit,
		amtDec.StringFixed(8), newTeamBal.StringFixed(8), newUserBal.StringFixed(8),
		refID, note,
	).Scan(&entry.ID, &entry.CreatedAt); err != nil {
		if isUniqueViolation(err) {
			return nil, service.ErrTeamRefIDConflict
		}
		return nil, fmt.Errorf("insert deposit ledger: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit deposit tx: %w", err)
	}

	amtFloat, _ := amtDec.Float64()
	teamBalFloat, _ := newTeamBal.Float64()
	userBalFloat, _ := newUserBal.Float64()
	entry.TeamID = teamID
	entry.ActorUserID = actorUserID
	entry.Action = service.TeamWalletActionDeposit
	entry.Amount = amtFloat
	entry.TeamBalanceAfter = teamBalFloat
	entry.UserBalanceAfter = &userBalFloat
	entry.RefID = refID
	entry.Note = note

	return &service.TeamWalletTransferResult{
		Ledger:           &entry,
		TeamBalance:      teamBalFloat,
		UserBalance:      userBalFloat,
		UserBalanceDelta: -amtFloat,
	}, nil
}

// WithdrawFromTeamAtomic 仅 owner 可提现；受团队可用余额与「owner 可提现上限」双重约束。
func (r *teamCollaborationRepo) WithdrawFromTeamAtomic(ctx context.Context, teamID, ownerUserID int64, amount decimal.Decimal, refID, note string) (*service.TeamWalletTransferResult, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	amtDec := teamTrunc8(amount)
	if !amtDec.IsPositive() {
		return nil, service.ErrTeamInvalidAmount
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin withdraw tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 先拿每团队独占 advisory 锁，才读余额，避免与团队计费写入交错。
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::bigint)`, teamBalanceWithdrawLockKey(teamID)); err != nil {
		return nil, fmt.Errorf("lock team withdrawal settlement gate: %w", err)
	}

	var lockedOwnerID int64
	var teamBalRaw string
	if err := tx.QueryRowContext(ctx,
		`SELECT owner_user_id, balance::text FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	).Scan(&lockedOwnerID, &teamBalRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for withdraw: %w", err)
	}
	if lockedOwnerID != ownerUserID {
		return nil, service.ErrTeamForbidden
	}

	if existing, existingAmt, err := r.findTeamLedgerByRefTx(ctx, tx, teamID, refID); err != nil {
		return nil, fmt.Errorf("check withdraw ref_id: %w", err)
	} else if existing != nil {
		if existing.Action != service.TeamWalletActionWithdraw || existing.ActorUserID != ownerUserID || !existingAmt.Equal(amtDec.Neg()) {
			return nil, service.ErrTeamRefIDConflict
		}
		var uBal float64
		if existing.UserBalanceAfter != nil {
			uBal = *existing.UserBalanceAfter
		}
		return &service.TeamWalletTransferResult{
			Ledger:           existing,
			TeamBalance:      existing.TeamBalanceAfter,
			UserBalance:      uBal,
			IdempotentReplay: true,
		}, nil
	}

	// 名下仍有未结束批图任务时禁止提现，避免把冻结中的预算提走。
	if active, batchErr := r.teamHasActiveBatchImageJobsTx(ctx, tx, teamID); batchErr != nil {
		return nil, batchErr
	} else if active {
		return nil, service.ErrTeamFrozenBalanceNonZero
	}

	teamAvail := teamTrunc8(teamParseDecimal(teamBalRaw))
	if teamAvail.LessThan(amtDec) {
		return nil, service.ErrTeamInsufficientBalance
	}
	ownerCap, err := sumOwnerWithdrawableTeamCapTx(ctx, tx, teamID, ownerUserID)
	if err != nil {
		return nil, err
	}
	if amtDec.GreaterThan(ownerCap) {
		return nil, service.ErrTeamInsufficientBalance
	}

	var userStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		ownerUserID,
	).Scan(&userStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUserNotFound
		}
		return nil, fmt.Errorf("lock owner user for withdraw: %w", err)
	}
	if userStatus != service.StatusActive {
		return nil, service.ErrTeamForbidden
	}

	var newTeamBalRaw string
	if err := tx.QueryRowContext(ctx,
		`UPDATE teams SET balance = balance - $1, updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL
		  RETURNING balance::text`,
		amtDec.StringFixed(8), teamID,
	).Scan(&newTeamBalRaw); err != nil {
		return nil, fmt.Errorf("debit team balance: %w", err)
	}
	var newUserBalRaw string
	if err := tx.QueryRowContext(ctx,
		`UPDATE users SET balance = balance + $1, updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL
		  RETURNING balance::text`,
		amtDec.StringFixed(8), ownerUserID,
	).Scan(&newUserBalRaw); err != nil {
		return nil, fmt.Errorf("credit owner user balance: %w", err)
	}

	newTeamBal := teamTrunc8(teamParseDecimal(newTeamBalRaw))
	newUserBal := teamTrunc8(teamParseDecimal(newUserBalRaw))
	negAmt := amtDec.Neg()

	var entry service.TeamWalletLedgerEntry
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO team_wallet_ledger (
			team_id, actor_user_id, action, amount, team_balance_after, user_balance_after, ref_id, note
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at`,
		teamID, ownerUserID, service.TeamWalletActionWithdraw,
		negAmt.StringFixed(8), newTeamBal.StringFixed(8), newUserBal.StringFixed(8),
		refID, note,
	).Scan(&entry.ID, &entry.CreatedAt); err != nil {
		if isUniqueViolation(err) {
			return nil, service.ErrTeamRefIDConflict
		}
		return nil, fmt.Errorf("insert withdraw ledger: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit withdraw tx: %w", err)
	}

	amtFloat, _ := amtDec.Float64()
	negFloat, _ := negAmt.Float64()
	teamBalFloat, _ := newTeamBal.Float64()
	userBalFloat, _ := newUserBal.Float64()
	entry.TeamID = teamID
	entry.ActorUserID = ownerUserID
	entry.Action = service.TeamWalletActionWithdraw
	entry.Amount = negFloat
	entry.TeamBalanceAfter = teamBalFloat
	entry.UserBalanceAfter = &userBalFloat
	entry.RefID = refID
	entry.Note = note

	return &service.TeamWalletTransferResult{
		Ledger:           &entry,
		TeamBalance:      teamBalFloat,
		UserBalance:      userBalFloat,
		UserBalanceDelta: amtFloat,
	}, nil
}

// ListWalletLedger 团队钱包账本分页（新→旧）。
func (r *teamCollaborationRepo) ListWalletLedger(ctx context.Context, teamID int64, params pagination.PaginationParams) ([]service.TeamWalletLedgerEntry, *pagination.PaginationResult, error) {
	page, pageSize := normalizeTeamPagination(params)
	if r == nil || r.db == nil || teamID <= 0 {
		return []service.TeamWalletLedgerEntry{}, &pagination.PaginationResult{Page: page, PageSize: pageSize}, nil
	}
	var total int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM team_wallet_ledger WHERE team_id = $1`,
		teamID,
	).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count team wallet ledger: %w", err)
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT l.id, l.team_id, l.actor_user_id, COALESCE(u.username, ''), COALESCE(u.email, ''),
		        l.action, l.amount::double precision, l.team_balance_after::double precision,
		        l.user_balance_after::double precision, l.ref_id, l.note, l.created_at
		   FROM team_wallet_ledger l
		   LEFT JOIN users u ON u.id = l.actor_user_id
		  WHERE l.team_id = $1
		  ORDER BY l.created_at DESC, l.id DESC
		  LIMIT $2 OFFSET $3`,
		teamID, params.Limit(), params.Offset(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("list team wallet ledger: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.TeamWalletLedgerEntry, 0)
	for rows.Next() {
		var e service.TeamWalletLedgerEntry
		var userBal sql.NullFloat64
		if err := rows.Scan(
			&e.ID, &e.TeamID, &e.ActorUserID, &e.ActorUsername, &e.ActorEmail,
			&e.Action, &e.Amount, &e.TeamBalanceAfter, &userBal, &e.RefID, &e.Note, &e.CreatedAt,
		); err != nil {
			return nil, nil, fmt.Errorf("scan team wallet ledger: %w", err)
		}
		if userBal.Valid {
			v := userBal.Float64
			e.UserBalanceAfter = &v
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate team wallet ledger: %w", err)
	}
	pages := 0
	if pageSize > 0 {
		pages = int((total + int64(pageSize) - 1) / int64(pageSize))
	}
	return items, &pagination.PaginationResult{Total: total, Page: page, PageSize: pageSize, Pages: pages}, nil
}

// TransferOwnershipAtomic 转让所有权：余额与冻结必须为 0、目标须为 active 成员、
// 目标拥有团队数不得超上限；先把现任 owner 降为 admin 满足 uq_team_members_owner。
func (r *teamCollaborationRepo) TransferOwnershipAtomic(ctx context.Context, teamID, currentOwnerID, targetUserID int64) (*service.Team, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	if currentOwnerID == targetUserID {
		return nil, service.ErrTeamInvalidInput
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin transfer ownership tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::bigint)`, teamBalanceWithdrawLockKey(teamID)); err != nil {
		return nil, fmt.Errorf("lock team transfer ownership settlement gate: %w", err)
	}

	team, err := scanTeamRow(tx.QueryRowContext(ctx,
		`SELECT `+teamSelectColumns+` FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	))
	if err != nil {
		if errors.Is(err, service.ErrTeamNotFound) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for transfer ownership: %w", err)
	}
	if team.OwnerUserID != currentOwnerID {
		return nil, service.ErrTeamForbidden
	}
	if team.Status != service.TeamStatusActive {
		return nil, service.ErrTeamDisabled
	}
	if !teamTrunc8(decimal.NewFromFloat(team.FrozenBalance)).IsZero() {
		return nil, service.ErrTeamFrozenBalanceNonZero
	}
	if !teamTrunc8(decimal.NewFromFloat(team.Balance)).IsZero() {
		return nil, service.ErrTeamTransferRequiresZeroBalance
	}

	var curMemberID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM team_members
		  WHERE team_id = $1 AND user_id = $2 AND role = $3 AND status = $4 AND deleted_at IS NULL
		  FOR UPDATE`,
		teamID, currentOwnerID, service.TeamRoleOwner, service.TeamMemberStatusActive,
	).Scan(&curMemberID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamForbidden
		}
		return nil, fmt.Errorf("lock current owner member: %w", err)
	}

	var targetMemberID int64
	var targetStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT id, status FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		teamID, targetUserID,
	).Scan(&targetMemberID, &targetStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotMember
		}
		return nil, fmt.Errorf("lock target member for transfer: %w", err)
	}
	if targetStatus != service.TeamMemberStatusActive {
		return nil, service.ErrTeamNotMember
	}

	var targetUserStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		targetUserID,
	).Scan(&targetUserStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrUserNotFound
		}
		return nil, fmt.Errorf("lock target user for transfer: %w", err)
	}
	if targetUserStatus != service.StatusActive {
		return nil, service.ErrTeamNotMember
	}

	var ownedCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM teams WHERE owner_user_id = $1 AND deleted_at IS NULL`,
		targetUserID,
	).Scan(&ownedCount); err != nil {
		return nil, fmt.Errorf("count target owned teams for transfer: %w", err)
	}
	if ownedCount >= service.TeamDefaultMaxOwnedTeams {
		return nil, service.ErrTeamLimitReached
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_members SET role = $1, updated_at = NOW() WHERE id = $2`,
		service.TeamRoleAdmin, curMemberID,
	); err != nil {
		return nil, fmt.Errorf("demote current owner: %w", err)
	}

	// 现任 owner 手上的待接受 admin 邀请在其降级后不再有授权力，直接撤回。
	if _, err := tx.ExecContext(ctx,
		`UPDATE team_invitations SET status = $1, updated_at = NOW()
		  WHERE team_id = $2 AND inviter_user_id = $3 AND role = $4 AND status = $5`,
		service.TeamInviteStatusRevoked, teamID, currentOwnerID, service.TeamRoleAdmin, service.TeamInviteStatusPending,
	); err != nil {
		return nil, fmt.Errorf("revoke pending admin invitations by inviter: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_members SET role = $1, updated_at = NOW() WHERE id = $2`,
		service.TeamRoleOwner, targetMemberID,
	); err != nil {
		return nil, fmt.Errorf("promote new owner: %w", err)
	}

	updated, err := scanTeamRow(tx.QueryRowContext(ctx,
		`UPDATE teams SET owner_user_id = $1, updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL
		  RETURNING `+teamSelectColumns,
		targetUserID, teamID,
	))
	if err != nil {
		return nil, fmt.Errorf("update team owner_user_id: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit transfer ownership: %w", err)
	}
	return updated, nil
}

// DissolveTeamAtomic 解散团队：冻结必须为 0、负余额须先补缴、非 owner 存入余额须先消费完；
// 余额退还 owner 并记 withdraw 账本，团队与成员软删除、待接受邀请撤回。
func (r *teamCollaborationRepo) DissolveTeamAtomic(ctx context.Context, teamID, ownerUserID int64, refID string, txHook service.TeamTxHook) (*service.TeamDissolveResult, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("team repository unavailable")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin dissolve team tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::bigint)`, teamBalanceWithdrawLockKey(teamID)); err != nil {
		return nil, fmt.Errorf("lock dissolve team settlement gate: %w", err)
	}

	var lockedOwnerID int64
	var balRaw, frozenRaw string
	if err := tx.QueryRowContext(ctx,
		`SELECT owner_user_id, balance::text, frozen_balance::text
		   FROM teams WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		teamID,
	).Scan(&lockedOwnerID, &balRaw, &frozenRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, fmt.Errorf("lock team for dissolve: %w", err)
	}
	if lockedOwnerID != ownerUserID {
		return nil, service.ErrTeamForbidden
	}

	if !teamTrunc8(teamParseDecimal(frozenRaw)).IsZero() {
		return nil, service.ErrTeamFrozenBalanceNonZero
	}
	balDec := teamTrunc8(teamParseDecimal(balRaw))
	if balDec.IsNegative() {
		return nil, service.ErrTeamNegativeBalance
	}
	if active, batchErr := r.teamHasActiveBatchImageJobsTx(ctx, tx, teamID); batchErr != nil {
		return nil, batchErr
	} else if active {
		return nil, service.ErrTeamFrozenBalanceNonZero
	}

	var ownerBalFloat, refundedFloat float64
	if balDec.IsPositive() {
		ownerCap, err := sumOwnerWithdrawableTeamCapTx(ctx, tx, teamID, ownerUserID)
		if err != nil {
			return nil, err
		}
		if balDec.GreaterThan(ownerCap) {
			return nil, service.ErrTeamNonOwnerBalanceRemaining
		}

		var lockedUID int64
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
			ownerUserID,
		).Scan(&lockedUID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, service.ErrUserNotFound
			}
			return nil, fmt.Errorf("lock owner user for dissolve refund: %w", err)
		}

		var newOwnerBalRaw string
		if err := tx.QueryRowContext(ctx,
			`UPDATE users SET balance = balance + $1, updated_at = NOW()
			  WHERE id = $2 AND deleted_at IS NULL
			  RETURNING balance::text`,
			balDec.StringFixed(8), ownerUserID,
		).Scan(&newOwnerBalRaw); err != nil {
			return nil, fmt.Errorf("refund team balance to owner on dissolve: %w", err)
		}
		newOwnerBalDec := teamTrunc8(teamParseDecimal(newOwnerBalRaw))
		ownerBalFloat, _ = newOwnerBalDec.Float64()
		refundedFloat, _ = balDec.Float64()

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO team_wallet_ledger (
				team_id, actor_user_id, action, amount, team_balance_after, user_balance_after, ref_id, note
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			teamID, ownerUserID, service.TeamWalletActionWithdraw,
			balDec.Neg().StringFixed(8), "0.00000000", newOwnerBalDec.StringFixed(8),
			refID, "team dissolved refund",
		); err != nil {
			return nil, fmt.Errorf("insert dissolve refund ledger: %w", err)
		}
	} else {
		var curOwnerBalRaw string
		if err := tx.QueryRowContext(ctx,
			`SELECT balance::text FROM users WHERE id = $1 AND deleted_at IS NULL`,
			ownerUserID,
		).Scan(&curOwnerBalRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, service.ErrUserNotFound
			}
			return nil, fmt.Errorf("load owner balance for dissolve: %w", err)
		}
		ownerBalFloat, _ = teamTrunc8(teamParseDecimal(curOwnerBalRaw)).Float64()
	}

	if txHook != nil {
		if err := txHook(ctx, tx); err != nil {
			return nil, fmt.Errorf("dissolve team tx hook: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE teams SET status = $1, balance = 0, deleted_at = NOW(), updated_at = NOW()
		  WHERE id = $2 AND deleted_at IS NULL`,
		service.TeamStatusDisabled, teamID,
	); err != nil {
		return nil, fmt.Errorf("soft delete team on dissolve: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_members SET status = $1, deleted_at = NOW(), updated_at = NOW()
		  WHERE team_id = $2 AND deleted_at IS NULL`,
		service.TeamMemberStatusRemoved, teamID,
	); err != nil {
		return nil, fmt.Errorf("remove team members on dissolve: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE team_invitations SET status = $1, updated_at = NOW()
		  WHERE team_id = $2 AND status = $3`,
		service.TeamInviteStatusRevoked, teamID, service.TeamInviteStatusPending,
	); err != nil {
		return nil, fmt.Errorf("revoke pending invitations on dissolve: %w", err)
	}

	// 解散时停用该团队名下全部团队 Key（参考 OnTeamDissolvedTx → DisableTeamKeysByTeamIDTx）。
	if err := disableTeamKeysByTeamTx(ctx, tx, teamID); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit dissolve team: %w", err)
	}
	return &service.TeamDissolveResult{
		TeamID:         teamID,
		OwnerUserID:    ownerUserID,
		RefundedAmount: refundedFloat,
		OwnerBalance:   ownerBalFloat,
	}, nil
}

// Team keys are created with an immutable team_id. A revoked key still owns its
// historical requests. Limit both queries to the same team and key holder.
func (r *teamCollaborationRepo) ListTeamUsage(ctx context.Context, teamID int64, query service.TeamUsageQuery) ([]service.TeamUsageRecord, *pagination.PaginationResult, error) {
	conditions, args := usageLogListConditions(query.Filters)
	args = append(args, teamID)
	conditions = append(conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM api_keys k
  WHERE k.id=usage_logs.api_key_id AND k.user_id=usage_logs.user_id AND k.team_id=$%d)`, len(args)))
	where := buildWhere(conditions)
	var total int64
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_logs "+where, args...).Scan(&total); err != nil {
		return nil, nil, err
	}
	page := query.Page
	sqlText := fmt.Sprintf(`SELECT id, COALESCE(request_id,''), user_id, api_key_id, %s,
   input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, actual_cost, created_at
  FROM usage_logs %s ORDER BY %s LIMIT $%d OFFSET $%d`,
		resolveModelDimensionExpression(query.Filters.ModelFilterSource), where, usageLogOrderBy(page), len(args)+1, len(args)+2)
	args = append(args, page.Limit(), page.Offset())
	rows, err := r.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.TeamUsageRecord, 0, page.Limit())
	for rows.Next() {
		var item service.TeamUsageRecord
		if err := rows.Scan(&item.ID, &item.RequestID, &item.UserID, &item.APIKeyID, &item.Model,
			&item.InputTokens, &item.OutputTokens, &item.CacheReadTokens, &item.CacheCreationTokens, &item.ActualCost, &item.CreatedAt); err != nil {
			return nil, nil, err
		}
		item.Tokens = item.InputTokens + item.OutputTokens + item.CacheReadTokens + item.CacheCreationTokens
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return items, paginationResultFromTotal(total, page), nil
}

// GetTeamUsageSummary 按成员聚合 team_usage_daily（onlyUserID 非空时只算该成员）。
func (r *teamCollaborationRepo) GetTeamUsageSummary(ctx context.Context, teamID int64, startDate, endDate time.Time, onlyUserID *int64) (*service.TeamUsageSummary, error) {
	if r == nil || r.db == nil || teamID <= 0 {
		return nil, service.ErrTeamNotFound
	}
	summary := &service.TeamUsageSummary{
		TeamID:    teamID,
		StartDate: startDate.Format("2006-01-02"),
		EndDate:   endDate.Format("2006-01-02"),
		Members:   make([]service.TeamMemberUsageItem, 0),
	}

	args := []any{teamID, summary.StartDate, summary.EndDate}
	userFilter := ""
	if onlyUserID != nil && *onlyUserID > 0 {
		userFilter = " AND d.user_id = $4"
		args = append(args, *onlyUserID)
	}

	rows, err := r.db.QueryContext(ctx,
		`SELECT d.user_id,
		        COALESCE(u.username, ''),
		        COALESCE(u.email, ''),
		        COALESCE(tm.role, 'removed'),
		        COALESCE(tm.status, 'removed'),
		        COALESCE(SUM(d.requests), 0),
		        COALESCE(SUM(d.input_tokens), 0),
		        COALESCE(SUM(d.output_tokens), 0),
		        COALESCE(SUM(d.cache_tokens), 0),
		        COALESCE(SUM(d.total_cost), 0)::double precision,
		        COALESCE(SUM(d.actual_cost), 0)::double precision
		   FROM team_usage_daily d
		   LEFT JOIN users u ON u.id = d.user_id
		   LEFT JOIN team_members tm ON tm.team_id = d.team_id AND tm.user_id = d.user_id AND tm.deleted_at IS NULL
		  WHERE d.team_id = $1
		    AND d.bucket_date >= $2::date
		    AND d.bucket_date <= $3::date`+userFilter+`
		  GROUP BY d.user_id, u.username, u.email, tm.role, tm.status
		  ORDER BY COALESCE(SUM(d.actual_cost), 0) DESC, COALESCE(SUM(d.requests), 0) DESC, d.user_id ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query team usage summary: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var totalCostDec, actualCostDec decimal.Decimal
	for rows.Next() {
		var item service.TeamMemberUsageItem
		if err := rows.Scan(
			&item.UserID, &item.Username, &item.Email, &item.Role, &item.Status,
			&item.Requests, &item.InputTokens, &item.OutputTokens, &item.CacheTokens,
			&item.TotalCost, &item.ActualCost,
		); err != nil {
			return nil, fmt.Errorf("scan team usage member item: %w", err)
		}
		summary.Requests += item.Requests
		summary.InputTokens += item.InputTokens
		summary.OutputTokens += item.OutputTokens
		summary.CacheTokens += item.CacheTokens
		totalCostDec = totalCostDec.Add(decimal.NewFromFloat(item.TotalCost))
		actualCostDec = actualCostDec.Add(decimal.NewFromFloat(item.ActualCost))
		summary.Members = append(summary.Members, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate team usage summary: %w", err)
	}

	summary.TotalCost, _ = teamTrunc8(totalCostDec).Float64()
	summary.ActualCost, _ = teamTrunc8(actualCostDec).Float64()
	return summary, nil
}

// GetWalletLedgerByRef 幂等回放读（按团队 + ref_id）。
func (r *teamCollaborationRepo) GetWalletLedgerByRef(ctx context.Context, teamID int64, refID string) (*service.TeamWalletLedgerEntry, decimal.Decimal, error) {
	if r == nil || r.db == nil || teamID <= 0 || strings.TrimSpace(refID) == "" {
		return nil, decimal.Zero, nil
	}
	return scanTeamWalletLedgerRow(r.db.QueryRowContext(ctx,
		`SELECT `+teamLedgerSelectColumns+` FROM team_wallet_ledger WHERE team_id = $1 AND ref_id = $2`,
		teamID, refID,
	))
}
