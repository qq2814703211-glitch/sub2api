//go:build integration

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/stretchr/testify/require"
)

// TestGC320T03 proves the owner's manual hash lookup is only an index into the
// same observation + matcher the scanner uses. The frozen intent decides the
// chain, contract, decimals, receive address and amount; the browser can only
// supply a hash. A hash that does not describe this order's transfer never
// claims an event, and repeated lookups of the same event are stable.
func TestGC320T03(t *testing.T) {
	t.Run("pending_transfer_reports_progress_without_claiming", func(t *testing.T) {
		f := gc320T04Setup(t)
		// Rewind the chain anchor so the receipt is real but not final yet.
		f.node.mu.Lock()
		f.node.finalized = 0
		f.node.mu.Unlock()

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("pending verify: %+v", *res)
		require.False(t, res.Matched)
		require.False(t, res.Credited)
		require.Equal(t, "awaiting_confirmation", res.Reason)
		require.Greater(t, res.Confirmations, uint64(0))
		require.Equal(t, 3, res.RequiredConfs, "required confirmations come from the frozen intent")

		// No claim and no event credit was written: an unconfirmed transfer may
		// not occupy the uniqueness key.
		var claims int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, f.txHash).Scan(&claims))
		require.Zero(t, claims, "an unconfirmed transfer must not claim the event")

		var balance float64
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT balance FROM users WHERE id=$1`, f.userID).Scan(&balance))
		require.InDelta(t, 100.0, balance, 1e-6)

		// Once the chain finalizes the same hash, the same call credits once.
		f.node.mu.Lock()
		f.node.finalized = f.node.head
		f.node.mu.Unlock()
		final, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("final verify: %+v", *final)
		require.True(t, final.Matched)
		require.True(t, final.Credited)
		require.Equal(t, "matched_unique", final.Reason)
		f.assertCreditedOnce(t)
	})

	t.Run("other_users_hash_never_claims", func(t *testing.T) {
		f := gc320T04Setup(t)
		// A second order for a second user, whose amount slot differs, plus a
		// transfer that pays the FIRST order. The second user must not be able
		// to bind that hash to their own order.
		secondID := gc320SeedSecondOrder(t, f)
		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, gc320SecondUserID(t, f), secondID, f.txHash)
		require.NoError(t, err)
		t.Logf("cross-order verify: %+v", *res)
		require.False(t, res.Matched)
		require.False(t, res.Credited)
		require.NotEqual(t, "matched_unique", res.Reason)

		var claims int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, f.txHash).Scan(&claims))
		require.Zero(t, claims, "a hash belonging to another order may not claim")

		var balance float64
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT balance FROM users WHERE id=$1`, f.userID).Scan(&balance))
		require.InDelta(t, 100.0, balance, 1e-6)
	})

	t.Run("wrong_contract_and_wrong_recipient_are_rejected", func(t *testing.T) {
		f := gc320T04Setup(t)
		// Point the receipt at a contract that is not this network's USDT: the
		// adapter's Transfer filter rejects it before the matcher sees anything.
		f.node.mu.Lock()
		f.node.logs[0]["address"] = "0x000000000000000000000000000000000000dead"
		f.node.receipt["logs"] = f.node.logs
		f.node.mu.Unlock()

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("wrong contract verify: %+v", *res)
		require.False(t, res.Matched)
		require.False(t, res.Credited)
		require.Contains(t, []string{"evm_no_usdt_transfer", "wrong_asset", "no_matching_transfer"}, res.Reason)
		require.Zero(t, countClaims(t, f))
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6)
	})

	t.Run("wrong_recipient_does_not_credit", func(t *testing.T) {
		f := gc320T04Setup(t)
		// A real USDT transfer of the exact amount, but to somebody else.
		f.node.mu.Lock()
		f.node.logs[0]["topics"] = []string{gc320TransferTopic,
			gc320PadTopic("0x3333333333333333333333333333333333333333"),
			gc320PadTopic("0x9999999999999999999999999999999999999999")}
		f.node.receipt["logs"] = f.node.logs
		f.node.mu.Unlock()

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("wrong recipient verify: %+v", *res)
		require.False(t, res.Credited)
		require.Equal(t, "wrong_recipient", res.Reason)
		require.Zero(t, countClaims(t, f))
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6)
	})

	t.Run("wrong_amount_does_not_credit", func(t *testing.T) {
		f := gc320T04Setup(t)
		f.node.mu.Lock()
		// 100 raw units, padded to the 32-byte word the log data must be.
		f.node.logs[0]["data"] = "0x" + strings.Repeat("0", 62) + "64"
		f.node.receipt["logs"] = f.node.logs
		f.node.mu.Unlock()

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("wrong amount verify: %+v", *res)
		require.False(t, res.Credited)
		require.Equal(t, "under_amount", res.Reason)
		require.Zero(t, countClaims(t, f))
	})

	t.Run("repeated_lookup_is_stable", func(t *testing.T) {
		f := gc320T04Setup(t)
		first, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		require.True(t, first.Credited)
		f.assertCreditedOnce(t)

		for i := 0; i < 3; i++ {
			again, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
			require.NoError(t, err)
			require.Equal(t, OrderStatusCompleted, again.Status)
			require.False(t, again.Credited)
			require.True(t, again.AlreadyCredited)
			require.Equal(t, "order_already_paid", again.Reason)
		}
		f.assertCreditedOnce(t)
	})
}

// gc320SeedSecondOrder creates a second native_usdt order owned by a second
// user, so a cross-order hash binding can be attempted for real.
func gc320SeedSecondOrder(t *testing.T, f *gc320T04Fixture) int64 {
	t.Helper()
	res, err := f.svcScan.CreateNativeUsdtOrder(f.ctx, NativeUsdtCreateOrderRequest{
		UserID:         gc320SecondUserID(t, f),
		Amount:         70,
		NetworkKey:     "binance",
		IdempotencyKey: "t03-second",
	})
	require.NoError(t, err)
	return res.OrderID
}

// gc320SecondUserID inserts (once) an unrelated active user and returns its id.
func gc320SecondUserID(t *testing.T, f *gc320T04Fixture) int64 {
	t.Helper()
	var id int64
	err := f.db.QueryRowContext(f.ctx, `SELECT id FROM users WHERE email='gc320-other@example.test'`).Scan(&id)
	if err == nil {
		return id
	}
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`INSERT INTO users (username,email,password_hash,status,balance,created_at,updated_at)
		 VALUES ('gc320-other','gc320-other@example.test','x','active',100,NOW(),NOW()) RETURNING id`).Scan(&id))
	return id
}

func countClaims(t *testing.T, f *gc320T04Fixture) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, f.txHash).Scan(&n))
	return n
}

func balanceOf(t *testing.T, f *gc320T04Fixture, userID int64) float64 {
	t.Helper()
	var v float64
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT balance FROM users WHERE id=$1`, userID).Scan(&v))
	return v
}

func TestGC320T03SolanaMixedCaseSignature(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	gc320ApplyExtraMigrations(t, db, ctx)
	userID := gc320SeedUser(t, db, ctx)
	const signature = "3LgGSdMLhDYZxi99Ef7dgkGhVipMvHQBP7TZM1apYYZ5qMfZjzVvK3M6mJuBU9C2AzAWodhtu4MdGhN5w2WXyNh9"
	const mint = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	const owner = "Asq1XwemWJkh7coEbHCWYLH8tn8JRMbnSXe7PxB4CfdV"
	const slot = 100
	now := time.Now().UTC().Truncate(time.Second)
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var result json.RawMessage
		switch req.Method {
		case "getGenesisHash":
			result = json.RawMessage(`"5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d"`)
		case "getTransaction":
			var requested string
			if len(req.Params) == 0 || json.Unmarshal(req.Params[0], &requested) != nil || requested != signature {
				break
			}
			result = json.RawMessage(fmt.Sprintf(`{"slot":%d,"blockTime":%d,
				"transaction":{"signatures":[%q],"message":{"accountKeys":[{"pubkey":"to-token-account"}],
				"instructions":[{"program":"spl-token","programId":"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
				"parsed":{"type":"transferChecked","info":{"destination":"to-token-account","authority":"Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB","mint":%q,"tokenAmount":{"amount":"10000000","decimals":6}}}}]}},
				"meta":{"err":null,"postTokenBalances":[{"accountIndex":0,"mint":%q,"owner":%q,"uiTokenAmount":{"amount":"10000000","decimals":6}}]}}`,
				slot, now.Unix(), signature, mint, mint, owner))
		case "getSignatureStatuses":
			result = json.RawMessage(`{"value":[{"slot":100,"confirmationStatus":"finalized","err":null}]}`)
		case "getSlot":
			result = json.RawMessage(`100`)
		case "getBlock":
			result = json.RawMessage(`{"blockhash":"Asq1XwemWJkh7coEbHCWYLH8tn8JRMbnSXe7PxB4CfdV"}`)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	defer rpc.Close()
	settings := gc320NativeSettings("solana", owner)
	settings[SettingNativeUsdtRPC] = rpc.URL
	svc, cfg, _ := gc320CreditService(t, client, db, settings)
	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	order, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "solana", IdempotencyKey: "mixed-case", Now: now.Add(-time.Second),
	})
	require.NoError(t, err)
	require.Equal(t, "10000000", order.PayableRawUnits)
	current, err := cfg.GetNativeUsdtConfig(ctx)
	require.NoError(t, err)
	require.Contains(t, svc.nativeUsdtWatchAddresses(ctx, current, "solana"), owner)
	verified, err := svc.VerifyNativeUsdtTx(ctx, userID, order.OrderID, " "+signature+" ")
	require.NoError(t, err)
	require.True(t, verified.Credited, "%+v", verified)
	require.Equal(t, signature, verified.TxHash)
	replayed, err := svc.VerifyNativeUsdtTx(ctx, userID, order.OrderID, signature)
	require.NoError(t, err)
	require.True(t, replayed.AlreadyCredited)
	view, err := svc.NativeUsdtOrderEvidence(ctx, order.OrderID)
	require.NoError(t, err)
	require.Len(t, view.Claims, 1)
	require.Equal(t, signature, view.Claims[0].TxHash)
	wrongCaseOwner, err := nativeUsdtClaimConflict(ctx, client, strings.ToLower(signature), order.OrderID+1)
	require.NoError(t, err)
	require.Zero(t, wrongCaseOwner)
	ownerOrder, err := nativeUsdtClaimConflict(ctx, client, signature, order.OrderID+1)
	require.NoError(t, err)
	require.Equal(t, order.OrderID, ownerOrder)
}

func TestGC320T03WholeReceipt(t *testing.T) {
	for _, via := range []string{"manual_hash", "scanner", "operator"} {
		for _, ambiguous := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ambiguous=%t", via, ambiguous), func(t *testing.T) {
				f := gc320T04Setup(t)
				f.node.mu.Lock()
				second := make(map[string]any, len(f.node.logs[0]))
				for key, value := range f.node.logs[0] {
					second[key] = value
				}
				second["logIndex"] = "0x2"
				if !ambiguous {
					f.node.logs[0]["data"] = "0x" + strings.Repeat("0", 63) + "1"
				}
				f.node.logs = append(f.node.logs, second)
				f.node.receipt["logs"] = f.node.logs
				f.node.mu.Unlock()

				switch via {
				case "manual_hash":
					result, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
					require.NoError(t, err)
					require.Equal(t, !ambiguous, result.Credited)
					if ambiguous {
						require.Equal(t, usdt.ReasonAmbiguousEvents, result.Reason)
					}
				case "scanner":
					result, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "whole-receipt")
					require.NoError(t, err)
					require.Equal(t, 2, result.EventsStored)
					if ambiguous {
						require.Zero(t, result.Credits)
						require.Positive(t, result.Reviews)
					} else {
						require.Equal(t, 1, result.Credits)
					}
				case "operator":
					gc320MakeDisputed(t, f)
					err := f.svcScan.ApprovePaymentManualReview(f.ctx, f.order.OrderID, "review@example.test", "checked full receipt")
					if ambiguous {
						require.ErrorContains(t, err, usdt.ReasonAmbiguousEvents)
					} else {
						require.NoError(t, err)
					}
				}
				view, err := f.svcScan.NativeUsdtOrderEvidence(f.ctx, f.order.OrderID)
				require.NoError(t, err)
				if ambiguous {
					require.Equal(t, usdt.ReasonAmbiguousEvents, view.ReviewReason)
					require.Empty(t, view.Claims)
					require.Equal(t, 100.0, balanceOf(t, f, f.userID))
					return
				}
				f.assertReceiptCreditedOnce(t, 2)
				require.Len(t, view.Claims, 1)
				require.Equal(t, 2, view.Claims[0].EventIndex)
			})
		}
	}
}
