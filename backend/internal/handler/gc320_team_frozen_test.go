//go:build integration

package handler_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGC320TC15 团队批图冻结与解散/转让的并发安全。
// 覆盖晓 07:02 指示：已预留、已冻结的批量图任务必须挡住解散与转让，
// 冻结额只能回退到团队钱包，不得让解散把在途批图的冻结额「卷走」或退给 owner。
func TestGC320TC15(t *testing.T) {
	f := newGC320BillingFixture(t)
	teamFix := newGC320TeamFixtureForDB(t, f.db)
	owner, _ := teamFix.createUser("tc15_owner")
	member, _ := teamFix.createUser("tc15_member")

	require.NoError(t, teamFix.setBalance(owner, "300.00000000"))
	require.NoError(t, teamFix.setBalance(member, "300.00000000"))

	resp := teamFix.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC15 Batch Team"})
	teamID := gc320TeamID(t, resp)
	defer teamFix.cleanupTeam(teamID)

	dep := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 50, "ref_id": "tc15-dep",
	})
	require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)
	teamFix.joinTeam(t, teamID, owner, member)

	teamKeyID := f.createKey(member, &teamID)
	ctx := context.Background()

	// 1) 团队 Key 预留 20：团队 balance 50→30，frozen 0→20；成员个人不动
	holdCmd := &service.BatchImageBalanceHoldCommand{
		RequestID:  "tc15-hold-1",
		APIKeyID:   teamKeyID,
		UserID:     member,
		BatchID:    "tc15-batch-1",
		HoldAmount: 20,
	}
	hold, err := f.repo.ReserveBatchImageBalance(ctx, holdCmd)
	require.NoError(t, err)
	require.NotNil(t, hold.NewBalance)
	require.InDelta(t, 30, *hold.NewBalance, 1e-6, "team balance must drop by the hold")
	require.NotNil(t, hold.FrozenBalance)
	require.InDelta(t, 20, *hold.FrozenBalance, 1e-6, "team frozen balance must hold the reservation")
	require.InDelta(t, 300, teamFix.userBalanceFloat(member), 1e-6, "member personal balance must not be frozen")

	var dbBalance, dbFrozen float64
	require.NoError(t, f.db.QueryRow(
		`SELECT balance::double precision, frozen_balance::double precision FROM teams WHERE id = $1`, teamID,
	).Scan(&dbBalance, &dbFrozen))
	require.InDelta(t, 30, dbBalance, 1e-6)
	require.InDelta(t, 20, dbFrozen, 1e-6)

	// 2) 有冻结时解散必须被拒（不得把在途批图的钱退给 owner）
	dissolveBlocked := teamFix.do("DELETE", fmt.Sprintf("/api/v1/teams/%d", teamID), owner, nil)
	require.Equal(t, 409, dissolveBlocked.HTTPStatus, "message=%s", dissolveBlocked.Message)
	require.Equal(t, "TEAM_FROZEN_BALANCE_NON_ZERO", dissolveBlocked.Reason)

	var stillThere bool
	require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NULL FROM teams WHERE id = $1`, teamID).Scan(&stillThere))
	require.True(t, stillThere, "team must survive a blocked dissolve")

	// 3) 释放冻结：balance 30→50，frozen 20→0
	release, err := f.repo.ReleaseBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
		RequestID:  "tc15-release-1",
		APIKeyID:   teamKeyID,
		UserID:     member,
		BatchID:    "tc15-batch-1",
		HoldAmount: 20,
	})
	require.NoError(t, err)
	require.InDelta(t, 50, *release.NewBalance, 1e-6)
	require.InDelta(t, 0, *release.FrozenBalance, 1e-6)

	// 4) 再预留 20 后捕获 12：净退回 8，frozen 归零
	_, err = f.repo.ReserveBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
		RequestID: "tc15-hold-2", APIKeyID: teamKeyID, UserID: member, BatchID: "tc15-batch-2", HoldAmount: 20,
	})
	require.NoError(t, err)
	capture, err := f.repo.CaptureBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
		RequestID: "tc15-capture-2", APIKeyID: teamKeyID, UserID: member, BatchID: "tc15-batch-2",
		HoldAmount: 20, ActualAmount: 12,
	})
	require.NoError(t, err)
	require.InDelta(t, 38, *capture.NewBalance, 1e-6, "capture must charge the actual 12 and refund 8")
	require.InDelta(t, 0, *capture.FrozenBalance, 1e-6)
	require.InDelta(t, 300, teamFix.userBalanceFloat(member), 1e-6, "member personal balance still untouched")

	// 5) 转账也被冻结挡住（先存回余额，再制造冻结）
	_, err = f.repo.ReserveBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
		RequestID: "tc15-hold-3", APIKeyID: teamKeyID, UserID: member, BatchID: "tc15-batch-3", HoldAmount: 5,
	})
	require.NoError(t, err)
	transferBlocked := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner,
		map[string]any{"target_user_id": member})
	require.Equal(t, 409, transferBlocked.HTTPStatus, "message=%s", transferBlocked.Message)
	require.Equal(t, "TEAM_FROZEN_BALANCE_NON_ZERO", transferBlocked.Reason)

	// 释放后可转（余额需为 0，故先提现到 0）
	_, err = f.repo.ReleaseBatchImageBalance(ctx, &service.BatchImageBalanceHoldCommand{
		RequestID: "tc15-release-3", APIKeyID: teamKeyID, UserID: member, BatchID: "tc15-batch-3", HoldAmount: 5,
	})
	require.NoError(t, err)
	require.InDelta(t, 38, teamFix.userBalanceFloat(teamID, "team"), 1e-6)

	transferNonZero := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner,
		map[string]any{"target_user_id": member})
	require.Equal(t, 409, transferNonZero.HTTPStatus, "message=%s", transferNonZero.Message)
	require.Equal(t, "TEAM_TRANSFER_REQUIRES_ZERO_BALANCE", transferNonZero.Reason)

	wd := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), owner,
		map[string]any{"amount": 38, "ref_id": "tc15-wd"})
	require.Equal(t, 200, wd.HTTPStatus, "message=%s", wd.Message)

	transferOK := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner,
		map[string]any{"target_user_id": member})
	require.Equal(t, 200, transferOK.HTTPStatus, "message=%s", transferOK.Message)

	var newOwner int64
	require.NoError(t, f.db.QueryRow(`SELECT owner_user_id FROM teams WHERE id = $1`, teamID).Scan(&newOwner))
	require.Equal(t, member, newOwner, "ownership must move to the target member")
}
