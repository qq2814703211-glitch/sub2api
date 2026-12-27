package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 团队计费扣款（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 repository/usage_billing_team_repo.go。
//
// 关键约束（晓 2026-12-24 07:02 指示）：
//   - 同一请求只扣一个获准主体：团队 Key 扣团队钱包，个人 Key 扣本人，绝不双扣；
//   - 保留用量与付款主体审计（team_usage_daily 记 team_id + user_id，
//     结果里回报实际扣款主体与 owner 兜底标记）；
//   - owner 兜底仅在「非预授权（本机全部为非预授权路径）+ 团队行已软删」时生效，
//     不把余额不足/普通失败扩大成转扣个人；
//   - 团队已禁用不算「在途已解散」，禁用只影响新请求准入，不改变既有扣款主体。
//
// 本机适配：无 billing_balance_settlements / 预授权 → 全部走 deductBalance=true 路径；
// 无 live outbox → 不做跨实例余额广播；批图冻结在 teams.frozen_balance。

// resolveTeamIDForBillingTx 解析该请求 Key 的团队归属；个人 Key 返回 nil。
func resolveTeamIDForBillingTx(ctx context.Context, tx *sql.Tx, apiKeyID int64) (*int64, error) {
	if apiKeyID <= 0 {
		return nil, nil
	}
	var teamID sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT team_id FROM api_keys WHERE id = $1`,
		apiKeyID,
	).Scan(&teamID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve api key team for billing: %w", err)
	}
	if !teamID.Valid || teamID.Int64 <= 0 {
		return nil, nil
	}
	return &teamID.Int64, nil
}

// teamUsageBillingDeductResult 团队扣款结果。
type teamUsageBillingDeductResult struct {
	NewBalance          float64
	Sufficient          bool
	CollectedAmount     float64
	FallbackOwnerUserID int64
	MemberQuotaExceeded bool
	// BudgetExhausted 团队日/月预算是否已打满（gc320 B2）。
	// 原先这一列被 Scan 到 new(bool) 后丢弃，导致预算超限「只算不拦」。
	BudgetExhausted bool
}

// deductTeamUsageBillingTx 扣团队钱包并滚动 24h/30d 用量窗口。
// 团队行已软删（在途解散）时，仅此情形转扣 owner 个人余额。
func deductTeamUsageBillingTx(ctx context.Context, tx *sql.Tx, teamID, userID int64, amount float64) (teamUsageBillingDeductResult, error) {
	var res teamUsageBillingDeductResult
	if amount <= 0 {
		return res, nil
	}

	err := tx.QueryRowContext(ctx, `
		UPDATE teams
		SET balance = balance - $1,
			daily_usage_usd = CASE
				WHEN daily_window_start IS NULL OR daily_window_start <= NOW() - INTERVAL '24 hours'
				THEN $1 ELSE daily_usage_usd + $1 END,
			daily_window_start = CASE
				WHEN daily_window_start IS NULL OR daily_window_start <= NOW() - INTERVAL '24 hours'
				THEN NOW() ELSE daily_window_start END,
			monthly_usage_usd = CASE
				WHEN monthly_window_start IS NULL OR monthly_window_start <= NOW() - INTERVAL '30 days'
				THEN $1 ELSE monthly_usage_usd + $1 END,
			monthly_window_start = CASE
				WHEN monthly_window_start IS NULL OR monthly_window_start <= NOW() - INTERVAL '30 days'
				THEN NOW() ELSE monthly_window_start END,
			updated_at = NOW()
		WHERE id = $2 AND deleted_at IS NULL
		RETURNING balance,
			(balance + $1 >= $1),
			(
				(daily_limit_usd IS NOT NULL AND daily_limit_usd > 0 AND daily_usage_usd >= daily_limit_usd)
				OR (monthly_limit_usd IS NOT NULL AND monthly_limit_usd > 0 AND monthly_usage_usd >= monthly_limit_usd)
			)
	`, amount, teamID).Scan(&res.NewBalance, &res.Sufficient, &res.BudgetExhausted)

	if errors.Is(err, sql.ErrNoRows) {
		// 团队在请求在途期间被解散：转扣 owner 个人余额，避免在途请求变成免费。
		var ownerUserID int64
		ownerErr := tx.QueryRowContext(ctx,
			`SELECT owner_user_id FROM teams WHERE id = $1`, teamID,
		).Scan(&ownerUserID)
		if errors.Is(ownerErr, sql.ErrNoRows) || (ownerErr == nil && ownerUserID <= 0) {
			return teamUsageBillingDeductResult{}, service.ErrTeamNotFound
		}
		if ownerErr != nil {
			return teamUsageBillingDeductResult{}, ownerErr
		}
		ownerNewBalance, ownerSufficient, deductErr := deductUsageBillingBalance(ctx, tx, ownerUserID, amount)
		if deductErr != nil {
			return teamUsageBillingDeductResult{}, deductErr
		}
		logger.LegacyPrintf(
			"repository.usage_billing",
			"[TeamBilling] team=%d dissolved in-flight; fell back usage charge %.8f to owner_user_id=%d (new_balance=%.8f sufficient=%v)",
			teamID, amount, ownerUserID, ownerNewBalance, ownerSufficient,
		)
		return teamUsageBillingDeductResult{
			NewBalance:          ownerNewBalance,
			Sufficient:          ownerSufficient,
			CollectedAmount:     computeTeamCollectedAmount(amount, ownerNewBalance, ownerSufficient),
			FallbackOwnerUserID: ownerUserID,
		}, nil
	}
	if err != nil {
		return teamUsageBillingDeductResult{}, err
	}
	res.CollectedAmount = computeTeamCollectedAmount(amount, res.NewBalance, res.Sufficient)

	// 成员配额累加与普通用量计费同语义：只有该成员仍在团队内才累加。
	if userID > 0 {
		exhausted := false
		quotaErr := tx.QueryRowContext(ctx, `
			UPDATE team_members
			SET quota_used = quota_used + $1,
				updated_at = NOW()
			WHERE team_id = $2 AND user_id = $3 AND deleted_at IS NULL
			RETURNING (quota_limit > 0 AND quota_used >= quota_limit)
		`, amount, teamID, userID).Scan(&exhausted)
		if quotaErr != nil && !errors.Is(quotaErr, sql.ErrNoRows) {
			return teamUsageBillingDeductResult{}, quotaErr
		}
		res.MemberQuotaExceeded = exhausted
	}
	return res, nil
}

// computeTeamCollectedAmount 与用户侧同口径：余额不足时按可用余额封顶。
func computeTeamCollectedAmount(amount, newBalance float64, sufficient bool) float64 {
	if sufficient {
		return amount
	}
	collected := amount + newBalance
	if collected < 0 {
		return 0
	}
	if collected > amount {
		return amount
	}
	return collected
}

// upsertTeamUsageDailyTx 累计团队日用量（团队计费审计主表）。
func upsertTeamUsageDailyTx(ctx context.Context, tx *sql.Tx, teamID, userID int64, cmd *service.UsageBillingCommand) error {
	if teamID <= 0 || userID <= 0 {
		return nil
	}
	inputTokens := cmd.InputTokens + cmd.CacheCreationTokens + cmd.CacheReadTokens
	_, err := tx.ExecContext(ctx, `
		INSERT INTO team_usage_daily (
			team_id, user_id, bucket_date, requests,
			input_tokens, output_tokens, cache_tokens, total_cost, actual_cost
		) VALUES (
			$1, $2, (NOW() AT TIME ZONE 'UTC')::date, 1,
			$3, $4, $5, $6::numeric, $7::numeric
		)
		ON CONFLICT (team_id, user_id, bucket_date) DO UPDATE
		SET requests      = team_usage_daily.requests + 1,
			input_tokens  = team_usage_daily.input_tokens + EXCLUDED.input_tokens,
			output_tokens = team_usage_daily.output_tokens + EXCLUDED.output_tokens,
			cache_tokens  = team_usage_daily.cache_tokens + EXCLUDED.cache_tokens,
			total_cost    = team_usage_daily.total_cost + EXCLUDED.total_cost,
			actual_cost   = team_usage_daily.actual_cost + EXCLUDED.actual_cost,
			updated_at    = NOW()
	`, teamID, userID, inputTokens, cmd.OutputTokens, cmd.CacheReadTokens,
		fmt.Sprintf("%.8f", cmd.BalanceCost), fmt.Sprintf("%.8f", cmd.BalanceCost),
	)
	if err != nil {
		return fmt.Errorf("upsert team usage daily: %w", err)
	}
	return nil
}

// teamExistsForBillingTx 团队是否仍存在（含软删判定用）。
func teamExistsForBillingTx(ctx context.Context, tx *sql.Tx, teamID int64) (bool, error) {
	var marker int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM teams WHERE id = $1 AND deleted_at IS NULL`, teamID).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// reserveTeamBatchImageBalanceTx 团队批图预留：扣 teams.balance、加 teams.frozen_balance。
func reserveTeamBatchImageBalanceTx(ctx context.Context, tx *sql.Tx, teamID int64, holdAmount, _ float64) (*service.BatchImageBalanceHoldResult, error) {
	if holdAmount <= 0 || teamID <= 0 {
		return &service.BatchImageBalanceHoldResult{}, nil
	}
	var balance, frozen float64
	err := tx.QueryRowContext(ctx, `
		UPDATE teams
		SET balance = balance - $1,
			frozen_balance = COALESCE(frozen_balance, 0) + $1,
			updated_at = NOW()
		WHERE id = $2 AND deleted_at IS NULL AND balance >= $1
		RETURNING balance, frozen_balance
	`, holdAmount, teamID).Scan(&balance, &frozen)
	if err == nil {
		return &service.BatchImageBalanceHoldResult{NewBalance: &balance, FrozenBalance: &frozen}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	exists, existsErr := teamExistsForBillingTx(ctx, tx, teamID)
	if existsErr != nil {
		return nil, existsErr
	}
	if !exists {
		return nil, service.ErrTeamNotFound
	}
	return nil, service.ErrBatchImageInsufficientBalance
}

// captureTeamBatchImageBalanceTx 团队批图结算：在冻结额内多退少补。
func captureTeamBatchImageBalanceTx(ctx context.Context, tx *sql.Tx, teamID int64, holdAmount, actualAmount float64) (*service.BatchImageBalanceHoldResult, error) {
	if holdAmount <= 0 && actualAmount <= 0 {
		return &service.BatchImageBalanceHoldResult{}, nil
	}
	if actualAmount-holdAmount > 0.00000001 {
		return nil, service.ErrBatchImageSettlementCostExceedsHold
	}
	var balance, frozen float64
	err := tx.QueryRowContext(ctx, `
		UPDATE teams
		SET balance = balance
				+ CASE WHEN $1 > $2 THEN $1 - $2 ELSE 0 END
				- CASE WHEN $2 > $1 THEN $2 - $1 ELSE 0 END,
			frozen_balance = COALESCE(frozen_balance, 0) - $1,
			updated_at = NOW()
		WHERE id = $3 AND deleted_at IS NULL AND COALESCE(frozen_balance, 0) >= $1
		RETURNING balance, frozen_balance
	`, holdAmount, actualAmount, teamID).Scan(&balance, &frozen)
	if err == nil {
		return &service.BatchImageBalanceHoldResult{NewBalance: &balance, FrozenBalance: &frozen}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	exists, existsErr := teamExistsForBillingTx(ctx, tx, teamID)
	if existsErr != nil {
		return nil, existsErr
	}
	if !exists {
		return nil, service.ErrTeamNotFound
	}
	return nil, errors.New("team batch image frozen balance is insufficient")
}

// releaseTeamBatchImageBalanceTx 团队批图释放：冻结额回退到团队余额。
func releaseTeamBatchImageBalanceTx(ctx context.Context, tx *sql.Tx, teamID int64, holdAmount, _ float64) (*service.BatchImageBalanceHoldResult, error) {
	if holdAmount <= 0 || teamID <= 0 {
		return &service.BatchImageBalanceHoldResult{}, nil
	}
	var balance, frozen float64
	err := tx.QueryRowContext(ctx, `
		UPDATE teams
		SET balance = balance + $1,
			frozen_balance = COALESCE(frozen_balance, 0) - $1,
			updated_at = NOW()
		WHERE id = $2 AND deleted_at IS NULL AND COALESCE(frozen_balance, 0) >= $1
		RETURNING balance, frozen_balance
	`, holdAmount, teamID).Scan(&balance, &frozen)
	if err == nil {
		return &service.BatchImageBalanceHoldResult{NewBalance: &balance, FrozenBalance: &frozen}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	exists, existsErr := teamExistsForBillingTx(ctx, tx, teamID)
	if existsErr != nil {
		return nil, existsErr
	}
	if !exists {
		return nil, service.ErrTeamNotFound
	}
	return nil, errors.New("team batch image frozen balance is insufficient")
}
