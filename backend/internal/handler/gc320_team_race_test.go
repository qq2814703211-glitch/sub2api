//go:build integration

package handler_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGC320TC16 并发：团队解散 vs 在途批图「已预留已冻结」的捕获/释放。
// 不变量（任意交错下都成立）：
//   - 不存在「团队已解散但尚有 frozen_balance > 0」（冻结额被卷走）；
//   - 资金守恒：owner 最终实付 = 存款额 + 实际消耗，绝不因并发多退或少扣；
//   - 解散若成功，其冻结额必为 0 且退款额与实际余额一致；
//   - 解散若被冻结挡住（409），团队仍在且冻结可正常释放。
func TestGC320TC16(t *testing.T) {
	for round := 0; round < 6; round++ {
		f := newGC320BillingFixture(t)
		teamFix := newGC320TeamFixtureForDB(t, f.db)
		owner, _ := teamFix.createUser(fmt.Sprintf("tc16_owner_%d", round))
		member, _ := teamFix.createUser(fmt.Sprintf("tc16_member_%d", round))
		require.NoError(t, teamFix.setBalance(owner, "500.00000000"))
		require.NoError(t, teamFix.setBalance(member, "500.00000000"))
		resp := teamFix.do("POST", "/api/v1/teams", owner, map[string]any{"name": fmt.Sprintf("TC16 Race %d", round)})
		teamID := gc320TeamID(t, resp)
		defer teamFix.cleanupTeam(teamID)

		// 存入 40，并把 40 全部预留（冻结），使「捕获 40 后余额归零」，
		// 这样解散是否通过就完全取决于捕获与解散的先后。
		dep := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
			"amount": 40, "ref_id": fmt.Sprintf("tc16-dep-%d", round),
		})
		require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)
		teamFix.joinTeam(t, teamID, owner, member)
		teamKeyID := f.createKey(member, &teamID)
		ctx := context.Background()

		_, err := f.repo.ReserveBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
			RequestID: fmt.Sprintf("tc16-hold-%d", round), APIKeyID: teamKeyID, UserID: member,
			BatchID: fmt.Sprintf("tc16-b-%d", round), HoldAmount: 40,
		})
		require.NoError(t, err, "hold must succeed before the race")

		// 冻结期内的解散必须先被拒（前置不变量，非并发）。
		pre := teamFix.do("DELETE", fmt.Sprintf("/api/v1/teams/%d", teamID), owner, nil)
		require.Equal(t, 409, pre.HTTPStatus, "round=%d dissolve must be blocked while frozen", round)
		require.Equal(t, "TEAM_FROZEN_BALANCE_NON_ZERO", pre.Reason)

		// 并发：捕获（扣实 40，余额/冻结归零）与解散同时发生。
		var wg sync.WaitGroup
		wg.Add(2)
		var captureErr error
		var dissolve gc320Resp
		go func() {
			defer wg.Done()
			_, captureErr = f.repo.CaptureBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
				RequestID: fmt.Sprintf("tc16-cap-%d", round), APIKeyID: teamKeyID, UserID: member,
				BatchID: fmt.Sprintf("tc16-b-%d", round), HoldAmount: 40, ActualAmount: 40,
			})
		}()
		go func() {
			defer wg.Done()
			dissolve = teamFix.do("DELETE", fmt.Sprintf("/api/v1/teams/%d", teamID), owner, nil)
		}()
		wg.Wait()
		require.NoError(t, captureErr, "round=%d capture must succeed exactly once", round)

		var balance, frozen float64
		var deleted bool
		require.NoError(t, f.db.QueryRow(
			`SELECT balance::double precision, frozen_balance::double precision, deleted_at IS NOT NULL
			   FROM teams WHERE id = $1`, teamID,
		).Scan(&balance, &frozen, &deleted))
		require.Zero(t, frozen, "round=%d no frozen balance may survive (deleted=%v)", round, deleted)

		// 资金守恒：owner 付了 40 存款，且这 40 被实扣消耗；解散若成功则退款 0。
		// 任何交错下 owner 最终都应为 500-40=460，团队余额 0。
		require.InDelta(t, 460, teamFix.userBalanceFloat(owner), 1e-6,
			"round=%d owner net cost must be exactly the consumed 40 (dissolve=%d)", round, dissolve.HTTPStatus)
		require.Zero(t, balance, "round=%d team balance must be zero after capture", round)
		require.Contains(t, []int{200, 409}, dissolve.HTTPStatus,
			"round=%d dissolve must be either admitted (200) or blocked (409), got %d",
			round, dissolve.HTTPStatus)

		t.Logf("round=%d dissolve=%d deleted=%v balance=%.2f frozen=%.2f owner=%.2f",
			round, dissolve.HTTPStatus, deleted, balance, frozen, teamFix.userBalanceFloat(owner))
	}
}
