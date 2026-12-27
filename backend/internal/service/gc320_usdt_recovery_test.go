//go:build integration

package service_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/hook"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const gc320LeaderKey = "leader:lock:payment:native:usdt:scan:leader"

// Pause immediately before the claim INSERT. The event and cursor lease have
// already committed. The parent terminates the process while the transaction
// is open, so PostgreSQL itself must roll it back on disconnect.
type gc320ClaimDriver struct{ *entsql.Driver }
type gc320ClaimTx struct{ *entsql.Tx }

func (d gc320ClaimDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return gc320ClaimTx{tx.(*entsql.Tx)}, nil
}

func (tx gc320ClaimTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(strings.TrimSpace(query), "INSERT INTO usdt_claims ") {
		gc320Pause("before_claim")
	}
	return tx.Tx.QueryContext(ctx, query, args...)
}

// FD 3 is a one-way barrier inherited from the parent, separate from test logs.
func gc320Pause(point string) {
	barrier := os.NewFile(3, "gc320-crash-point")
	if _, err := fmt.Fprintln(barrier, point); err != nil {
		panic(err)
	}
	select {}
}

func gc320Redis(t *testing.T, db int) *redis.Client {
	t.Helper()
	addr := os.Getenv("GC320_TEST_REDIS_ADDR")
	require.NotEmpty(t, addr, "set GC320_TEST_REDIS_ADDR to the isolated Redis instance")
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: db})
	t.Cleanup(func() { _ = rdb.Close() })
	require.NoError(t, rdb.Ping(t.Context()).Err())
	return rdb
}

func gc320Worker(t *testing.T, mode, point string) {
	t.Helper()
	ctx := t.Context()
	redisDB, err := strconv.Atoi(os.Getenv("GC320_REDIS_DB"))
	require.NoError(t, err)
	rdb := gc320Redis(t, redisDB)
	db, err := sql.Open("postgres", os.Getenv("GC320_SCHEMA_DSN"))
	require.NoError(t, err)
	driver := entsql.OpenDB(dialect.Postgres, db)
	var drv dialect.Driver = driver
	if mode == "crash" && point == "before_claim" {
		drv = gc320ClaimDriver{driver}
	}
	client := dbent.NewClient(dbent.Driver(drv))
	defer client.Close()
	if mode == "crash" {
		// Stop before the next durable write, never before the previous commit.
		client.PaymentOrder.Use(func(next dbent.Mutator) dbent.Mutator {
			return hook.PaymentOrderFunc(func(ctx context.Context, m *dbent.PaymentOrderMutation) (dbent.Value, error) {
				status, _ := m.Status()
				if point == "after_paid" && status == service.OrderStatusRecharging {
					gc320Pause(point)
				}
				if point == "after_wallet" && status == service.OrderStatusCompleted {
					gc320Pause(point)
				}
				return next.Mutate(ctx, m)
			})
		})
	}
	users := repository.NewUserRepository(client, db)
	cfg := service.NewPaymentConfigService(client, repository.NewSettingRepository(client), nil)
	redeem := service.NewRedeemService(repository.NewRedeemCodeRepository(client), users, nil, repository.NewRedeemCache(rdb), nil, client, nil, nil)
	svc := service.NewPaymentService(client, payment.NewRegistry(), nil, redeem, nil, cfg, users, nil, nil)
	runner := service.NewNativeUsdtScanRunner(svc, time.Second)
	runner.SetLeaderLock(repository.NewLeaderLockCache(rdb), db)
	if mode == "crash" {
		runner.Start()
		<-ctx.Done()
		return
	}
	// Reconstruct identity only from the persisted order and idempotency bind.
	var userID, orderID int64
	var updated time.Time
	var key, status, txHash string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT o.user_id,o.id,o.updated_at,b.idempotency_key,o.status,e.tx_hash
        FROM payment_orders o JOIN usdt_idempotency_binds b USING (user_id,out_trade_no)
        JOIN usdt_intents i ON i.order_id=o.id JOIN usdt_events e ON e.chain_identity=i.chain_identity
            AND e.amount_raw_units=i.payable_raw_units AND e.to_address_canonical=i.receive_address_canonical`).Scan(&userID, &orderID, &updated, &key, &status, &txHash))
	ttl, err := rdb.PTTL(ctx, gc320LeaderKey).Result()
	require.NoError(t, err)
	require.Positive(t, ttl)
	t.Logf("restart pid=%d order=%d status=%s lease_version=%s Redis leader TTL=%s", os.Getpid(), orderID, status, updated.UTC(), ttl)
	runner.Start()
	defer runner.Stop()
	if status == service.OrderStatusRecharging {
		err := svc.RetryFulfillment(ctx, orderID)
		require.ErrorContains(t, err, "being processed")
		t.Log("fresh fulfillment lease refused immediate retry")
	}
	if status == service.OrderStatusPaid {
		require.NoError(t, svc.RetryFulfillment(ctx, orderID))
	}
	// Let Redis leadership and PG cursor leases expire naturally. The original
	// scan died before advancing its cursor, so recovery must see the same log.
	require.Eventually(t, func() bool {
		var cursor int64
		return db.QueryRowContext(ctx, `SELECT last_block_number FROM usdt_cursors WHERE network_key='binance'`).Scan(&cursor) == nil && cursor >= 100
	}, 140*time.Second, 500*time.Millisecond)
	runner.Stop()
	require.Equal(t, int64(0), rdb.Exists(ctx, gc320LeaderKey).Val())
	if status == service.OrderStatusRecharging {
		// A used redeem code survives the wallet transaction. Let the real
		// lease expire and use the operator's normal retry path to finish it.
		require.Eventually(t, func() bool {
			err := svc.RetryFulfillment(ctx, orderID)
			if err != nil {
				require.ErrorContains(t, err, "being processed")
			}
			return err == nil
		}, 200*time.Second, 5*time.Second)
	}
	for replay := 1; replay <= 2; replay++ {
		order, err := svc.CreateOrder(ctx, service.CreateOrderRequest{UserID: userID, PaymentType: payment.TypeNativeUsdt, RequestedNetwork: "binance", Amount: 70, IdempotencyKey: key})
		require.NoError(t, err)
		require.Equal(t, orderID, order.OrderID)
		require.True(t, order.NativeUsdt.IdempotencyReplayed)
		require.Equal(t, service.OrderStatusCompleted, order.Status)
		verify, err := svc.VerifyNativeUsdtTx(ctx, userID, orderID, txHash)
		require.NoError(t, err)
		require.Equal(t, orderID, verify.OrderID)
		require.Equal(t, service.OrderStatusCompleted, verify.Status)
		require.True(t, verify.AlreadyCredited)
		require.False(t, verify.Credited)
		t.Logf("replay=%d order=%d status=%s already_credited=%t credited=%t", replay, orderID, verify.Status, verify.AlreadyCredited, verify.Credited)
	}
}

// TestGC320T06 runs independent processes against the same isolated PG schema
// and Redis DB. The parent supplies the RPC fixture, observes each crash and
// checks the wallet. No status, lease, claim or redeem row is rewritten.
func TestGC320T06(t *testing.T) {
	if mode := os.Getenv("GC320_WORKER_MODE"); mode != "" {
		gc320Worker(t, mode, os.Getenv("GC320_POINT"))
		return
	}
	for i, point := range []string{"before_claim", "after_paid", "after_wallet"} {
		t.Run(point, func(t *testing.T) {
			dsn, db, settings := service.GC320RecoveryFixture(t)
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
			defer cancel()
			rdb := gc320Redis(t, 12+i)
			require.Equal(t, int64(0), rdb.Exists(ctx, gc320LeaderKey).Val())
			for k, v := range settings {
				_, err := db.ExecContext(ctx, `INSERT INTO settings(key,value,updated_at) VALUES($1,$2,NOW())`, k, v)
				require.NoError(t, err)
			}
			// Record every committed wallet change, including any accidental
			// second credit followed by a compensating debit.
			_, err := db.ExecContext(ctx, `CREATE TABLE wallet_changes (before_balance numeric,after_balance numeric);
                CREATE FUNCTION observe_wallet() RETURNS trigger LANGUAGE plpgsql AS $$
                BEGIN INSERT INTO wallet_changes VALUES(OLD.balance,NEW.balance); RETURN NEW; END $$;
                CREATE TRIGGER wallet_audit AFTER UPDATE OF balance ON users FOR EACH ROW
                WHEN (OLD.balance IS DISTINCT FROM NEW.balance) EXECUTE FUNCTION observe_wallet()`)
			require.NoError(t, err)
			worker := func(mode string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGC320T06$", "-test.v", "-test.timeout=6m")
				cmd.Env = append(os.Environ(), "GC320_WORKER_MODE="+mode, "GC320_POINT="+point, "GC320_SCHEMA_DSN="+dsn, "GC320_REDIS_DB="+strconv.Itoa(12+i))
				return cmd
			}
			var out bytes.Buffer
			cmd := worker("crash")
			reader, writer, err := os.Pipe()
			require.NoError(t, err)
			defer reader.Close()
			cmd.ExtraFiles = []*os.File{writer}
			cmd.Stdout, cmd.Stderr = &out, &out
			require.NoError(t, cmd.Start())
			_ = writer.Close()
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			require.NoError(t, reader.SetReadDeadline(time.Now().Add(20*time.Second)))
			stage, readErr := bufio.NewReader(reader).ReadString('\n')
			require.NoError(t, cmd.Process.Kill())
			waitErr := cmd.Wait()
			require.NoError(t, readErr, out.String())
			require.Equal(t, point, strings.TrimSpace(stage))
			require.Error(t, waitErr)
			require.Equal(t, syscall.SIGKILL, cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
			t.Logf("SIGKILL pid=%d boundary=%s", cmd.Process.Pid, point)
			var owner string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT lease_owner FROM usdt_cursors WHERE lease_until>NOW() AND last_block_number=0`).Scan(&owner))
			leader, err := rdb.Get(ctx, gc320LeaderKey).Result()
			require.NoError(t, err)
			require.Equal(t, "runner:"+leader, owner)
			check := func(want string, claims, changes, successes int) {
				t.Helper()
				var status string
				var balance, total float64
				var active, redeemed, paid, success, writes, events, binds int
				require.NoError(t, db.QueryRowContext(ctx, `SELECT o.status,u.balance,u.total_recharged,
                   (SELECT count(*) FROM usdt_claims WHERE status='active'),
                   (SELECT count(*) FROM redeem_codes WHERE status='used' AND used_by=u.id AND code=o.recharge_code),
                   (SELECT count(*) FROM payment_audit_logs WHERE action='ORDER_PAID'),
                   (SELECT count(*) FROM payment_audit_logs WHERE action='RECHARGE_SUCCESS'),
                   (SELECT count(*) FROM wallet_changes),(SELECT count(*) FROM usdt_events),
                   (SELECT count(*) FROM usdt_idempotency_binds) FROM users u JOIN payment_orders o ON o.user_id=u.id`).Scan(&status, &balance, &total, &active, &redeemed, &paid, &success, &writes, &events, &binds))
				t.Logf("PG status=%s balance=%g total=%g claims=%d paid=%d redeemed=%d changes=%d receipts=%d events=%d binds=%d", status, balance, total, active, paid, redeemed, writes, success, events, binds)
				require.Equal(t, want, status)
				require.Equal(t, claims, active)
				require.Equal(t, claims, paid)
				require.Equal(t, changes, writes)
				require.Equal(t, changes, redeemed)
				require.Equal(t, successes, success)
				require.Equal(t, 1, events)
				require.Equal(t, 1, binds)
				require.Equal(t, float64(100+changes*70), balance)
				require.Equal(t, float64(changes*70), total)
			}
			switch point {
			case "before_claim":
				check("PENDING", 0, 0, 0)
			case "after_paid":
				check("PAID", 1, 0, 0)
			case "after_wallet":
				check("RECHARGING", 1, 1, 0)
			}
			restart := worker("restart")
			log, err := restart.CombinedOutput()
			t.Logf("restart:\n%s", log)
			require.NoError(t, err)
			require.NotEqual(t, cmd.Process.Pid, restart.Process.Pid)
			check("COMPLETED", 1, 1, 1)
		})
	}
}
