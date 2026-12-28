//go:build integration

package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	_ "github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// gc320Postgres opens an isolated PostgreSQL schema for the native_usdt
// integration tests. It reads GC320_TEST_DATABASE_URL and fails (never skips)
// when the variable is missing: zero selected tests are never treated as green.
func gc320Postgres(t *testing.T) (*dbent.Client, *sql.DB, context.Context) {
	t.Helper()
	raw := os.Getenv("GC320_TEST_DATABASE_URL")
	if raw == "" {
		t.Fatal("GC320_TEST_DATABASE_URL is not set: refusing to run native_usdt integration tests")
	}
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, parsed.Scheme)

	root, err := sql.Open("postgres", raw)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, root.PingContext(ctx))

	schema := fmt.Sprintf("gc320_usdt_%d", time.Now().UnixNano())
	_, err = root.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		_, _ = root.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		_ = root.Close()
	})
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	gc320SchemaDSN = parsed.String()
	db, err := sql.Open("postgres", parsed.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(15)
	t.Cleanup(func() { _ = db.Close() })

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := dbent.NewClient(dbent.Driver(drv))
	t.Cleanup(func() { _ = client.Close() })

	// Ent-owned tables come from the generated schema so queries line up with
	// the real columns; the raw-SQL native_usdt tables come from migration 936.
	require.NoError(t, client.Schema.Create(ctx))

	ddl, err := os.ReadFile("../../migrations/936_native_usdt.sql")
	require.NoError(t, err)
	// twice: idempotent re-entry is part of the contract (R01)
	for range 2 {
		_, err = db.ExecContext(ctx, string(ddl))
		require.NoError(t, err, "936_native_usdt.sql must be re-runnable")
	}
	return client, db, ctx
}

// gc320UserRepo is a minimal UserRepository that reads the user from the
// isolated schema, so the order path uses a real user id/status.
type gc320UserRepo struct {
	UserRepository
	db *sql.DB
}

func (r *gc320UserRepo) GetByID(ctx context.Context, id int64) (*User, error) {
	u := &User{}
	err := r.db.QueryRowContext(ctx,
		`SELECT id, email, username, COALESCE(notes,''), balance, status FROM users WHERE id = $1`, id).
		Scan(&u.ID, &u.Email, &u.Username, &u.Notes, &u.Balance, &u.Status)
	if err != nil {
		return nil, err
	}
	return u, nil
}

type gc320SettingRepo struct {
	SettingRepository
	values map[string]string
	writes map[string]string
}

func (s *gc320SettingRepo) Get(context.Context, string) (*Setting, error) { return nil, nil }
func (s *gc320SettingRepo) GetValue(_ context.Context, key string) (string, error) {
	return s.values[key], nil
}
func (s *gc320SettingRepo) Set(_ context.Context, key, value string) error {
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[key] = value
	if s.writes == nil {
		s.writes = map[string]string{}
	}
	s.writes[key] = value
	return nil
}
func (s *gc320SettingRepo) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k] = s.values[k]
	}
	return out, nil
}
func (s *gc320SettingRepo) SetMultiple(_ context.Context, values map[string]string) error {
	for k, v := range values {
		_ = s.Set(context.Background(), k, v)
	}
	return nil
}
func (s *gc320SettingRepo) GetAll(context.Context) (map[string]string, error) { return s.values, nil }
func (s *gc320SettingRepo) Delete(context.Context, string) error              { return nil }

func gc320SeedUser(t *testing.T, db *sql.DB, ctx context.Context) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO users (username,email,password_hash,status,balance,created_at,updated_at) VALUES ('gc320','gc320@example.test','x','active',100,NOW(),NOW()) RETURNING id`).Scan(&id))
	return id
}

func gc320NativeSettings(networkKey, address string) map[string]string {
	return map[string]string{
		// The real site has payments enabled; the in-site channel is a payment
		// method and is subject to the same global switch.
		SettingPaymentEnabled:              "true",
		SettingNativeUsdtEnabled:           "true",
		SettingNativeUsdtBalanceMultiplier: "1",
		SettingNativeUsdtFeeRate:           "0",
		SettingMinRechargeAmount:           "0",
		SettingNativeUsdtStep:              "0.0001",
		SettingNativeUsdtMaxTailSteps:      "100",
		SettingNativeUsdtCooldownMinutes:   "15",
		SettingNativeUsdtQuoteTTLSeconds:   "60",
		SettingNativeUsdtRPC:               "https://rpc.example.invalid",
		SettingOrderTimeoutMinutes:         "30",
		SettingMaxPendingOrders:            "10",
		SettingNativeUsdtNetworks: fmt.Sprintf(
			`{"schema_version":1,"version":7,"networks":[{"key":%q,"enabled":true,"receive_address":%q}]}`,
			networkKey, address),
	}
}

// gc320SchemaDSN is the point-2 DSN of the last isolated schema opened by
// gc320Postgres; gc320SecondClient reuses it so a second pool lands in the same
// schema instead of the default search_path.
var gc320SchemaDSN string

// gc320SecondClient opens a completely independent ent client and connection
// pool on the same isolated schema, so two PaymentService instances can race
// like two server processes instead of sharing one pool.
func gc320SecondClient(t *testing.T) (*dbent.Client, *sql.DB) {
	t.Helper()
	require.NotEmpty(t, gc320SchemaDSN, "gc320Postgres must have run first")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	db, err := sql.Open("postgres", gc320SchemaDSN)
	require.NoError(t, err)
	db.SetMaxOpenConns(15)
	require.NoError(t, db.PingContext(ctx))
	t.Cleanup(func() { _ = db.Close() })
	drv := entsql.OpenDB(dialect.Postgres, db)
	client := dbent.NewClient(dbent.Driver(drv))
	t.Cleanup(func() { _ = client.Close() })
	return client, db
}

// gc320CountingLoadBalancer is a countable isolated counterpart: it records
// every SelectInstance call per payment type and never touches a real gateway,
// so a test can prove which entries reached provider selection.
type gc320CountingLoadBalancer struct {
	mu    sync.Mutex
	calls map[string]int
	sel   *payment.InstanceSelection
}

func (lb *gc320CountingLoadBalancer) GetInstanceConfig(context.Context, int64) (map[string]string, error) {
	return nil, fmt.Errorf("no instance config in this fixture")
}

func (lb *gc320CountingLoadBalancer) SelectInstance(_ context.Context, _ string, paymentType payment.PaymentType, _ payment.Strategy, _ float64) (*payment.InstanceSelection, error) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	if lb.calls == nil {
		lb.calls = map[string]int{}
	}
	lb.calls[string(paymentType)]++
	if lb.sel == nil {
		return nil, fmt.Errorf("no instance configured for this fixture")
	}
	return lb.sel, nil
}

func (lb *gc320CountingLoadBalancer) countOf(paymentType string) int {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.calls[paymentType]
}

func (lb *gc320CountingLoadBalancer) total() int {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	n := 0
	for _, c := range lb.calls {
		n += c
	}
	return n
}

// gc320EvidenceDump writes a sanitized snapshot of one isolated schema to the
// path in GC320_EVIDENCE_OUT. Addresses are truncated, no email/trade-no/idem
// key is emitted, and it runs before the harness cleanup drops the schema.
func gc320EvidenceDump(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	out := os.Getenv("GC320_EVIDENCE_OUT")
	if strings.TrimSpace(out) == "" {
		return
	}
	var b strings.Builder
	var schema string
	if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err == nil {
		b.WriteString("schema=" + schema + "\n")
	}
	for _, q := range []struct{ name, sql string }{
		{"usdt_intents", `SELECT status||' | network='||network_key||' | chain='||chain_identity||
			' | base='||base_amount||' | payable='||payable_amount||' | raw='||payable_raw_units::text||
			' | decimals='||asset_decimals||' | cfg_ver='||config_version
			FROM usdt_intents ORDER BY id`},
		{"usdt_amount_slots", `SELECT status||' | offset='||slot_offset||' | base_raw='||base_raw_units::text||
			' | payable_raw='||payable_raw_units::text||' | step='||slot_step::text
			FROM usdt_amount_slots ORDER BY id`},
		{"usdt_idempotency_binds", `SELECT 'binds='||count(*) FROM usdt_idempotency_binds`},
		{"payment_orders", `SELECT status||' | payment_type='||payment_type||' | amount='||amount::text||
			' | pay_amount='||pay_amount::text||' | provider_instance_null='||(provider_instance_id IS NULL)::text
			FROM payment_orders ORDER BY id`},
	} {
		rows, err := db.QueryContext(ctx, q.sql)
		if err != nil {
			b.WriteString(q.name + " ERR " + err.Error() + "\n")
			continue
		}
		i := 0
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				break
			}
			i++
			b.WriteString(fmt.Sprintf("%s[%d] %s\n", q.name, i, s))
		}
		_ = rows.Close()
		if i == 0 {
			b.WriteString(q.name + ": <empty>\n")
		}
	}
	// constraints that arbitrate concurrency, read back from the catalog
	rows, err := db.QueryContext(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND tablename LIKE 'usdt_%' ORDER BY indexname`)
	if err == nil {
		var names []string
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				names = append(names, n)
			}
		}
		_ = rows.Close()
		b.WriteString("indexes=" + strings.Join(names, ",") + "\n")
	}
	require.NoError(t, os.WriteFile(out, []byte(b.String()), 0o644))
}

func gc320NativeService(t *testing.T, client *dbent.Client, db *sql.DB, settings map[string]string) (*PaymentService, *PaymentConfigService, *gc320SettingRepo) {
	t.Helper()
	repo := &gc320SettingRepo{values: settings}
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	return svc, cfgSvc, repo
}

func gc320Dec(t *testing.T, raw string) decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(strings.TrimSpace(raw))
	require.NoError(t, err)
	return d
}

var _ = payment.TypeNativeUsdt
