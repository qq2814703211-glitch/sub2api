//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/redeemcode"
	"github.com/Wei-Shaw/sub2api/ent/user"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

// ---------- credit test harness (fills the gaps left by the order-only harness) ----------

// gc320ApplyExtraMigrations adds cursor retry and finalized slot state
// (939/945) and the EPUSDT-era claim tables (247/248) the
// bidirectional interlock queries. They are applied verbatim so the test schema
// matches production, never stubbed.
func gc320ApplyExtraMigrations(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	for _, f := range []string{
		"../../migrations/939_native_usdt_scan_state.sql",
		"../../migrations/945_native_usdt_finalized_slots.sql",
		"../../migrations/247_epusdt_payment_block_claims.sql",
		"../../migrations/248_epusdt_payment_trade_claims.sql",
	} {
		ddl, err := os.ReadFile(f)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, string(ddl))
		require.NoError(t, err, "%s must apply on the isolated schema", f)
	}
}

// gc320RedeemRepo is a minimal RedeemCodeRepository backed by the real ent
// client of the isolated schema. It honours dbent.TxFromContext so Use() runs
// inside RedeemService.redeem's transaction.
type gc320RedeemRepo struct {
	RedeemCodeRepository
	client *dbent.Client
}

func (r *gc320RedeemRepo) c(ctx context.Context) *dbent.Client {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return r.client
}

func gc320RedeemCodeFromEnt(m *dbent.RedeemCode) *RedeemCode {
	if m == nil {
		return nil
	}
	out := &RedeemCode{
		ID:           m.ID,
		Code:         m.Code,
		Type:         m.Type,
		Value:        m.Value,
		Status:       m.Status,
		UsedBy:       m.UsedBy,
		UsedAt:       m.UsedAt,
		CreatedAt:    m.CreatedAt,
		ExpiresAt:    m.ExpiresAt,
		GroupID:      m.GroupID,
		ValidityDays: m.ValidityDays,
	}
	if m.Notes != nil {
		out.Notes = *m.Notes
	}
	return out
}

func (r *gc320RedeemRepo) Create(ctx context.Context, code *RedeemCode) error {
	created, err := r.c(ctx).RedeemCode.Create().
		SetCode(code.Code).
		SetType(code.Type).
		SetValue(code.Value).
		SetStatus(code.Status).
		SetNotes(code.Notes).
		SetValidityDays(code.ValidityDays).
		Save(ctx)
	if err != nil {
		return err
	}
	code.ID = created.ID
	code.CreatedAt = created.CreatedAt
	return nil
}

func (r *gc320RedeemRepo) GetByCode(ctx context.Context, code string) (*RedeemCode, error) {
	m, err := r.c(ctx).RedeemCode.Query().Where(redeemcode.CodeEQ(code)).Only(ctx)
	if err != nil {
		if dbent.IsNotFound(err) {
			return nil, ErrRedeemCodeNotFound
		}
		return nil, err
	}
	return gc320RedeemCodeFromEnt(m), nil
}

func (r *gc320RedeemRepo) GetByID(ctx context.Context, id int64) (*RedeemCode, error) {
	m, err := r.c(ctx).RedeemCode.Query().Where(redeemcode.IDEQ(id)).Only(ctx)
	if err != nil {
		if dbent.IsNotFound(err) {
			return nil, ErrRedeemCodeNotFound
		}
		return nil, err
	}
	return gc320RedeemCodeFromEnt(m), nil
}

func (r *gc320RedeemRepo) Use(ctx context.Context, id, userID int64) error {
	n, err := r.c(ctx).RedeemCode.Update().
		Where(redeemcode.IDEQ(id), redeemcode.StatusEQ(StatusUnused)).
		SetStatus(StatusUsed).
		SetUsedBy(userID).
		SetUsedAt(time.Now()).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrRedeemCodeUsed
	}
	return nil
}

// gc320CreditUserRepo is a real UserRepository subset on the isolated schema:
// GetByID and the atomic balance credit the redeem path needs.
type gc320CreditUserRepo struct {
	UserRepository
	client *dbent.Client
	db     *sql.DB
}

func (r *gc320CreditUserRepo) c(ctx context.Context) *dbent.Client {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return r.client
}

func (r *gc320CreditUserRepo) GetByID(ctx context.Context, id int64) (*User, error) {
	u := &User{}
	err := r.db.QueryRowContext(ctx,
		`SELECT id, email, username, COALESCE(notes,''), balance, status FROM users WHERE id = $1`, id).
		Scan(&u.ID, &u.Email, &u.Username, &u.Notes, &u.Balance, &u.Status)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return u, nil
}

func (r *gc320CreditUserRepo) UpdateBalance(ctx context.Context, id int64, amount float64) error {
	up := r.c(ctx).User.Update().Where(user.IDEQ(id)).AddBalance(amount)
	if amount > 0 {
		up = up.AddTotalRecharged(amount)
	}
	n, err := up.Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// gc320CreditService builds a PaymentService with the redeem/fulfillment
// dependencies (redeemService + user repo) wired to the isolated schema, so
// claimAndCredit -> executeFulfillment -> doBalance runs for real.
func gc320CreditService(t *testing.T, client *dbent.Client, db *sql.DB, settings map[string]string) (*PaymentService, *PaymentConfigService, *gc320SettingRepo) {
	t.Helper()
	repo := &gc320SettingRepo{values: settings}
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	userRepo := &gc320CreditUserRepo{client: client, db: db}
	redeemSvc := &RedeemService{
		redeemRepo: &gc320RedeemRepo{client: client},
		userRepo:   userRepo,
		entClient:  client,
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: userRepo, redeemService: redeemSvc}
	return svc, cfgSvc, repo
}

// ---------- local EVM JSON-RPC node replaying one real-shaped receipt ----------

type gc320EVMNode struct {
	mu          sync.Mutex
	chainID     string
	head        uint64
	finalized   uint64
	blockNum    uint64
	blockHash   string
	headerHash  string // canonical header hash; differs from blockHash after a reorg
	blockTime   uint64
	txHash      string
	receipt     map[string]any
	logs        []map[string]any
	chainCalls  int
	receiptCall int
	logsCalls   int
	dropReceipt bool
	reorged     bool
}

const gc320TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

func gc320Hex(v uint64) string { return fmt.Sprintf("0x%x", v) }

func gc320PadTopic(addr string) string {
	return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(addr), "0x")
}

func newGC320Node(t *testing.T, txHash, contract, from, to string, amountRaw *big.Int, blockNum uint64, blockTime time.Time) *gc320EVMNode {
	t.Helper()
	n := &gc320EVMNode{
		chainID:    "0x38", // binance
		head:       blockNum + 10,
		finalized:  blockNum,
		blockNum:   blockNum,
		blockHash:  "0x" + strings.Repeat("a", 64),
		headerHash: "0x" + strings.Repeat("a", 64),
		blockTime:  uint64(blockTime.Unix()),
		txHash:     strings.ToLower(txHash),
	}
	data := "0x" + fmt.Sprintf("%064x", amountRaw)
	log := map[string]any{
		"address":         strings.ToLower(contract),
		"topics":          []string{gc320TransferTopic, gc320PadTopic(from), gc320PadTopic(to)},
		"data":            data,
		"blockNumber":     gc320Hex(blockNum),
		"blockHash":       n.blockHash,
		"transactionHash": n.txHash,
		"logIndex":        "0x1",
		"removed":         false,
	}
	n.logs = []map[string]any{log}
	n.receipt = map[string]any{
		"transactionHash": n.txHash,
		"blockNumber":     gc320Hex(blockNum),
		"blockHash":       n.blockHash,
		"status":          "0x1",
		"logs":            n.logs,
	}
	return n
}

// setReorged makes the block non-canonical: the receipt still claims its
// original blockHash while the canonical header for that number now carries a
// different hash, which is exactly what a reorg looks like to the adapter.
func (n *gc320EVMNode) setReorged(reorged bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.reorged = reorged
	if reorged {
		n.headerHash = "0x" + strings.Repeat("b", 64)
	} else {
		n.headerHash = "0x" + strings.Repeat("a", 64)
	}
}

func (n *gc320EVMNode) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		write := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		fail := func(code int, msg string) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": msg}})
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		switch req.Method {
		case "eth_chainId":
			n.chainCalls++
			write(n.chainID)
		case "eth_blockNumber":
			write(gc320Hex(n.head))
		case "eth_getTransactionReceipt":
			n.receiptCall++
			if n.dropReceipt {
				write(nil)
				return
			}
			var params []string
			_ = json.Unmarshal(req.Params, &params)
			if len(params) > 0 && strings.EqualFold(params[0], n.txHash) {
				write(n.receipt)
				return
			}
			write(nil)
		case "eth_getBlockByNumber":
			var params []json.RawMessage
			if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
				fail(-32602, "bad params")
				return
			}
			var tag string
			_ = json.Unmarshal(params[0], &tag)
			switch tag {
			case "finalized":
				write(map[string]string{"number": gc320Hex(n.finalized), "hash": "0x" + strings.Repeat("f", 64), "timestamp": gc320Hex(n.blockTime)})
			case "safe":
				fail(-32000, "safe block not found")
			default:
				var num uint64
				_, _ = fmt.Sscanf(tag, "0x%x", &num)
				if num != n.blockNum {
					write(nil)
					return
				}
				write(map[string]string{"number": gc320Hex(n.blockNum), "hash": n.headerHash, "timestamp": gc320Hex(n.blockTime)})
			}
		case "eth_getLogs":
			n.logsCalls++
			var filters []struct {
				FromBlock string `json:"fromBlock"`
				ToBlock   string `json:"toBlock"`
			}
			_ = json.Unmarshal(req.Params, &filters)
			if len(filters) == 0 {
				write([]any{})
				return
			}
			var lo, hi uint64
			_, _ = fmt.Sscanf(filters[0].FromBlock, "0x%x", &lo)
			_, _ = fmt.Sscanf(filters[0].ToBlock, "0x%x", &hi)
			if lo <= n.blockNum && n.blockNum <= hi {
				write(n.logs)
				return
			}
			write([]any{})
		default:
			fail(-32601, "method not found")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func gc320MustBig(t *testing.T, raw string) *big.Int {
	t.Helper()
	v, ok := new(big.Int).SetString(strings.TrimSpace(raw), 10)
	require.True(t, ok, "bad raw units %q", raw)
	return v
}

// gc320T04Fixture builds one isolated schema with one order and one chain
// receipt whose amount equals that order's payable raw units. Two independent
// service instances (separate pools, like two server processes) share the
// schema, so the scanner and the owner's manual lookup can race for real.
type gc320T04Fixture struct {
	db      *sql.DB
	ctx     context.Context
	svcScan *PaymentService
	svcUser *PaymentService
	userID  int64
	order   *NativeUsdtOrderResult
	txHash  string
	node    *gc320EVMNode
}

func gc320T04Setup(t *testing.T) *gc320T04Fixture {
	t.Helper()
	client, db, ctx := gc320Postgres(t)
	gc320ApplyExtraMigrations(t, db, ctx)
	userID := gc320SeedUser(t, db, ctx)
	now := time.Now().UTC()
	settings := gc320NativeSettings("binance", gc320BinanceAddress)

	txHash := "0x" + strings.Repeat("c", 64)
	// The scanner starts at cursor+1 and walks at most nativeUsdtScanWindowPages
	// blocks, so the receipt must live inside that window for the two entry
	// points to actually race for the same transfer.
	blockNum := uint64(100)
	node := newGC320Node(t, txHash, "0x55d398326f99059ff775485246999027b3197955",
		"0x"+"3333333333333333333333333333333333333333", gc320BinanceAddress, big.NewInt(1), blockNum, now)
	srv := node.server(t)
	settings[SettingNativeUsdtRPC] = srv.URL

	svcScan, cfgA, _ := gc320CreditService(t, client, db, settings)
	cfgA.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	clientB, dbB := gc320SecondClient(t)
	svcUser, cfgB, _ := gc320CreditService(t, clientB, dbB, settings)
	cfgB.nativeUsdtQuoteFunc = cfgA.nativeUsdtQuoteFunc

	res, err := svcScan.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "t04-1", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10.0001", res.PayableUSDT)
	raw := gc320MustBig(t, res.PayableRawUnits)

	// Rebuild the node receipt with the real payable raw units of this order.
	node.mu.Lock()
	// Use a full EVM second after the intent exists, including when setup
	// crossed the second boundary while writing the order to PostgreSQL.
	node.blockTime = uint64(time.Now().UTC().Unix() + 1)
	node.logs[0]["data"] = "0x" + fmt.Sprintf("%064x", raw)
	node.logs[0]["topics"] = []string{gc320TransferTopic, gc320PadTopic("0x3333333333333333333333333333333333333333"), gc320PadTopic(gc320BinanceAddress)}
	node.receipt["logs"] = node.logs
	node.mu.Unlock()

	return &gc320T04Fixture{db: db, ctx: ctx, svcScan: svcScan, svcUser: svcUser, userID: userID, order: res, txHash: txHash, node: node}
}

// GC320RecoveryFixture exposes the existing isolated chain and schema to the
// external test package. Workers reconstruct all payment state from PostgreSQL.
func GC320RecoveryFixture(t *testing.T) (string, *sql.DB, map[string]string) {
	t.Helper()
	f := gc320T04Setup(t)
	settings, err := f.svcScan.configService.settingRepo.GetAll(f.ctx)
	require.NoError(t, err)
	return gc320SchemaDSN, f.db, settings
}

// gc320SeedEpusdtOrder inserts a PENDING EPUSDT-era order for the same user, so
// the interlock has a real "other order" to compete with. It is a real row in
// payment_orders, not a fake: the claim tables reference order ids.
func gc320SeedEpusdtOrder(t *testing.T, db *sql.DB, ctx context.Context, userID int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO payment_orders (user_id, user_email, user_name, amount, pay_amount, recharge_code,
			out_trade_no, payment_type, payment_trade_no, status, order_type, client_ip, src_host, expires_at, created_at, updated_at)
		 VALUES ($1,'gc320@example.test','gc320',70,70,'EPUSDTCODE1','epusdt_out_1','epusdt','epusdt_trade_1','PENDING','balance','127.0.0.1','localhost',NOW() + interval '1 hour',NOW(),NOW())
		 RETURNING id`, userID).Scan(&id))
	return id
}

// dumpCreditState logs the raw rows the matcher reads, so a non-match is
// diagnosable instead of a silent zero.
func (f *gc320T04Fixture) dumpCreditState(t *testing.T, label string) {
	t.Helper()
	for _, q := range []struct{ name, sql string }{
		{"intent", `SELECT 'chain='||chain_identity||' contract='||asset_contract||' addr='||receive_address_canonical||' decimals='||asset_decimals::text||' payable_raw='||payable_raw_units::text||' status='||status FROM usdt_intents ORDER BY id`},
		{"slot", `SELECT 'status='||status||' payable_raw='||payable_raw_units::text||' base_raw='||base_raw_units::text||' offset='||slot_offset::text FROM usdt_amount_slots ORDER BY id`},
		{"order", `SELECT 'status='||status||' type='||payment_type||' amount='||amount::text FROM payment_orders ORDER BY id`},
		{"event", `SELECT 'chain='||chain_identity||' contract='||asset_contract||' to='||to_address_canonical||' raw='||amount_raw_units::text||' finality='||finality FROM usdt_events ORDER BY id`},
	} {
		rows, err := f.db.QueryContext(f.ctx, q.sql)
		if err != nil {
			t.Logf("[%s] %s ERR %v", label, q.name, err)
			continue
		}
		n := 0
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				n++
				t.Logf("[%s] %s[%d] %s", label, q.name, n, s)
			}
		}
		_ = rows.Close()
		if n == 0 {
			t.Logf("[%s] %s: <empty>", label, q.name)
		}
	}
}

// assertCreditedOnce reads the persisted state and proves the transfer funded
// the order exactly once, no matter which entry point won.
func (f *gc320T04Fixture) assertCreditedOnce(t *testing.T) {
	t.Helper()
	f.assertReceiptCreditedOnce(t, 1)
}

func (f *gc320T04Fixture) assertReceiptCreditedOnce(t *testing.T, events int) {
	t.Helper()
	db, ctx, txHash, userID := f.db, f.ctx, f.txHash, f.userID
	orderID := f.order.OrderID

	var eventCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_events WHERE tx_hash=$1`, txHash).Scan(&eventCount))
	require.Equal(t, events, eventCount, "persisted events must match the chain receipt")

	var claimCount int
	var claimOrderID int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(order_id),0) FROM usdt_claims WHERE tx_hash=$1 AND status='active'`, txHash).Scan(&claimCount, &claimOrderID))
	require.Equal(t, 1, claimCount, "the event may be claimed exactly once")
	require.Equal(t, orderID, claimOrderID)

	var orderStatus, orderTradeNo string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, payment_trade_no FROM payment_orders WHERE id=$1`, orderID).Scan(&orderStatus, &orderTradeNo))
	require.Equal(t, OrderStatusCompleted, orderStatus)
	require.Equal(t, txHash, strings.ToLower(orderTradeNo))

	var intentStatus string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, orderID).Scan(&intentStatus))
	require.Equal(t, "verified", intentStatus)

	var redeemCount int
	var redeemStatus string
	var redeemValue float64
	var usedBy int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM redeem_codes WHERE used_by=$1`, userID).Scan(&redeemCount))
	require.Equal(t, 1, redeemCount, "balance must be granted through exactly one redeem code")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, value, used_by FROM redeem_codes WHERE used_by=$1`, userID).Scan(&redeemStatus, &redeemValue, &usedBy))
	require.Equal(t, StatusUsed, redeemStatus)
	require.InDelta(t, 70.0, redeemValue, 1e-8)
	require.Equal(t, userID, usedBy)

	var successAudits, paidAudits int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action='RECHARGE_SUCCESS'`, fmt.Sprintf("%d", orderID)).Scan(&successAudits))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action='ORDER_PAID'`, fmt.Sprintf("%d", orderID)).Scan(&paidAudits))
	require.Equal(t, 1, successAudits, "fulfillment must succeed exactly once")
	require.Equal(t, 1, paidAudits)

	var balance, totalRecharged float64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT balance, total_recharged FROM users WHERE id=$1`, userID).Scan(&balance, &totalRecharged))
	require.InDelta(t, 170.0, balance, 1e-6, "one 70 CNY credit on top of the seeded 100")
	require.InDelta(t, 70.0, totalRecharged, 1e-6)
}

// TestGC320T04 is the first credit proof. The scanner and the owner's manual
// lookup are two doors into the SAME observation + claim path: one receipt, one
// claim, one Paid transition, one successful fulfillment, one balance credit.
// Each subtest proves one deterministic ordering plus the concurrent race.
func TestGC320T04(t *testing.T) {
	t.Run("scan_first", func(t *testing.T) {
		f := gc320T04Setup(t)
		scanRes, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "t04-scan")
		require.NoError(t, err)
		t.Logf("scan result: %+v", *scanRes)
		f.dumpCreditState(t, "after-scan")
		require.Equal(t, 1, scanRes.EventsStored)
		require.Equal(t, 1, scanRes.Credits, "the scanner must credit the matched transfer")

		verifyRes, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify after scan: %+v", *verifyRes)
		require.False(t, verifyRes.Credited, "the manual lookup must not credit twice")
		require.Equal(t, OrderStatusCompleted, verifyRes.Status)
		require.Equal(t, "order_already_paid", verifyRes.Reason)

		f.assertCreditedOnce(t)
	})

	t.Run("verify_first", func(t *testing.T) {
		f := gc320T04Setup(t)
		verifyRes, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify result: %+v", *verifyRes)
		require.True(t, verifyRes.Credited, "the owner's lookup must credit a unique final transfer")
		require.Equal(t, "matched_unique", verifyRes.Reason)

		scanRes, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "t04-scan")
		require.NoError(t, err)
		t.Logf("scan after verify: %+v", *scanRes)
		require.Equal(t, 1, scanRes.EventsStored, "the scanner still records the event it sees")
		require.Equal(t, 0, scanRes.Credits, "an already-claimed event must never credit again")

		f.assertCreditedOnce(t)
	})

	t.Run("concurrent", func(t *testing.T) {
		f := gc320T04Setup(t)
		var wg sync.WaitGroup
		var scanRes *NativeUsdtScanResult
		var scanErr error
		var verifyRes *NativeUsdtVerifyResult
		var verifyErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			scanRes, scanErr = f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "t04-scan")
		}()
		go func() {
			defer wg.Done()
			verifyRes, verifyErr = f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		}()
		wg.Wait()

		require.NoError(t, scanErr)
		require.NoError(t, verifyErr)
		require.NotNil(t, scanRes)
		require.NotNil(t, verifyRes)
		t.Logf("scan result: %+v", *scanRes)
		t.Logf("verify result: %+v", *verifyRes)
		creditedPaths := 0
		if scanRes.Credits == 1 {
			creditedPaths++
		}
		if verifyRes.Credited {
			creditedPaths++
		}
		require.Equal(t, 1, creditedPaths, "exactly one entry path may credit: scan=%+v verify=%+v", *scanRes, *verifyRes)

		f.assertCreditedOnce(t)

		// A repeated manual lookup reports the persisted state and credits nothing.
		again, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		require.Equal(t, OrderStatusCompleted, again.Status)
		require.Equal(t, "order_already_paid", again.Reason)
		require.False(t, again.Credited)
		f.assertCreditedOnce(t)
	})
}

var _ = payment.TypeNativeUsdt
