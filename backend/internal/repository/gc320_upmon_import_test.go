//go:build integration

package repository

// J-segment acceptance for the upstream-monitor data model and controlled
// migration (GloryCode 0.3.20, lane up-store).
//
// Run:
//   SUB2API_TEST_POSTGRES_DSN=... SUB2API_TEST_REDIS_ADDR=... \
//   go test -tags=integration -count=1 -v -run '^TestGC320J[0-9]+$' ./internal/repository

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// ---------------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------------

const upmonTestSourceSecret = "gc320-test-app-secret"

type upmonFixture struct {
	t    *testing.T
	Path string
	DB   *sql.DB
}

// sourceCipher mirrors gc320-ref-ops/backend/crypto/cipher.go so the importer's
// re-wrap path is exercised against real upstream-ops ciphertext.
func sourceCipher(t *testing.T, appSecret, plain string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(appSecret))
	block, err := aes.NewCipher(sum[:])
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := make([]byte, gcm.NonceSize())
	_, err = io.ReadFull(rand.Reader, nonce)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil))
}

func sourceDecipher(t *testing.T, appSecret, cipherText string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(appSecret))
	block, err := aes.NewCipher(sum[:])
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(cipherText)
	require.NoError(t, err)
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	require.NoError(t, err)
	return string(plain)
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// newUpstreamOpsFixture builds an isolated SQLite source that matches the real
// upstream-ops v0.0.12 column layout for the tables the importer reads.
//
// Data shape (from the production read-only inventory):
//   - channel 1 and channel 2: same site_url, two different logins
//   - channel 1 (sub2api): two groups WITHOUT remote_group_id + one with id 42
//   - channel 3 (newapi): a group with the SAME name as channel 1's, no id
//   - channel 3: no balance and no cost snapshots at all (unknown != 0)
func newUpstreamOpsFixture(t *testing.T) *upmonFixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "upstream.db")
	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	ddl := []string{
		`CREATE TABLE channels (
			id INTEGER PRIMARY KEY, name TEXT, type TEXT, site_url TEXT, username TEXT, sort_order INTEGER,
			password_cipher TEXT, credential_mode TEXT, login_extra_params TEXT, turnstile_enabled numeric,
			ignore_announcements numeric, subscription_enabled numeric, proxy_enabled numeric, captcha_config_id INTEGER,
			balance_threshold REAL, recharge_multiplier REAL, recharge_multiplier_mode TEXT, monitor_enabled numeric,
			only_created_key_groups_enabled numeric, tags TEXT, notes TEXT, last_balance REAL, last_balance_at datetime,
			today_cost REAL, today_cost_at datetime, total_cost REAL, last_error TEXT, created_at datetime, updated_at datetime)`,
		`CREATE TABLE rate_snapshots (
			id INTEGER PRIMARY KEY, channel_id INTEGER, remote_group_id INTEGER, model_name TEXT, description TEXT,
			ratio REAL, completion_ratio REAL, first_seen_at datetime, last_seen_at datetime)`,
		`CREATE TABLE rate_change_logs (
			id INTEGER PRIMARY KEY, channel_id INTEGER, model_name TEXT, old_ratio REAL, new_ratio REAL,
			old_completion_ratio REAL, new_completion_ratio REAL, changed_at datetime)`,
		`CREATE TABLE balance_snapshots (id INTEGER PRIMARY KEY, channel_id INTEGER, balance REAL, sampled_at datetime)`,
		`CREATE TABLE cost_snapshots (id INTEGER PRIMARY KEY, channel_id INTEGER, today_cost REAL, sampled_at datetime)`,
		`CREATE TABLE upstream_announcements (
			id INTEGER PRIMARY KEY, channel_id INTEGER, source_key TEXT, title TEXT, content TEXT, type TEXT, link TEXT,
			published_at datetime, source_updated_at datetime, first_seen_at datetime, created_at datetime, updated_at datetime)`,
		`CREATE TABLE notification_channels (
			id INTEGER PRIMARY KEY, name TEXT, type TEXT, config_cipher TEXT, subscriptions TEXT, enabled numeric,
			proxy_enabled numeric, created_at datetime, updated_at datetime)`,
		`CREATE TABLE auth_sessions (
			channel_id INTEGER, user_id TEXT, access_token_cipher TEXT, refresh_token_cipher TEXT, cookie_cipher TEXT,
			csrf_token_cipher TEXT, expires_at datetime, last_login_at datetime, updated_at datetime)`,
		`CREATE TABLE model_eval_cases (id INTEGER PRIMARY KEY, key TEXT, name TEXT)`,
		`CREATE TABLE gateway_usage_logs (id INTEGER PRIMARY KEY, channel_id INTEGER, total_cost REAL)`,
	}
	for _, stmt := range ddl {
		_, err := db.Exec(stmt)
		require.NoError(t, err, stmt)
	}

	pwCipher := sourceCipher(t, upmonTestSourceSecret, "alice-source-password")
	tokCipher := sourceCipher(t, upmonTestSourceSecret, `{"access_token":"tok","refresh_token":"ref"}`)
	emailCfg := sourceCipher(t, upmonTestSourceSecret, `{"to":["ops@example.com"],"host":"smtp.example.com"}`)

	inserts := []struct {
		stmt string
		args []any
	}{
		{`INSERT INTO channels VALUES (1,'Apex','sub2api','https://same-site.example','alice',2,?, 'password','',
			0,0,0,0,NULL,10.5,1.2,'divide',1,0,'prod,cn','primary login',123.45,
			'2026-12-23 10:00:00.500000000+08:00',7.5,'2026-12-23 10:00:01.250000000+08:00',100.25,'',
			'2026-11-01 09:00:00.000000000+08:00','2026-12-23 10:00:01.250000000+08:00')`,
			[]any{pwCipher}},
		{`INSERT INTO channels VALUES (2,'Apex-2','sub2api','https://same-site.example','bob',1,?,'token','',
			0,0,1,0,NULL,NULL,NULL,'divide',1,1,'','second login same site',NULL,NULL,NULL,NULL,NULL,'',
			'2026-11-02 09:00:00.000000000+08:00','2026-12-23 09:00:00.000000000+08:00')`,
			[]any{tokCipher}},
		{`INSERT INTO channels VALUES (3,'77code','newapi','https://newapi.example','carol',1,'','password','',
			0,0,0,0,NULL,NULL,NULL,'divide',1,0,'','newapi has no balance',NULL,NULL,NULL,NULL,NULL,'',
			'2026-11-03 09:00:00.000000000+08:00','2026-12-23 09:00:00.000000000+08:00')`,
			nil},
		// channel 1: two groups without a remote id + one with id 42
		{`INSERT INTO rate_snapshots VALUES (1,1,NULL,'g-alpha','alpha group',0.8,0.9,'2026-11-05 00:00:00.000000000+08:00','2026-12-23 10:00:00.000000000+08:00')`, nil},
		{`INSERT INTO rate_snapshots VALUES (2,1,NULL,'g-beta','beta group',0.6,0.75,'2026-11-05 00:00:00.000000000+08:00','2026-12-23 10:00:00.000000000+08:00')`, nil},
		{`INSERT INTO rate_snapshots VALUES (3,1,42,'g-rid','id group',0.5,NULL,'2026-11-05 00:00:00.000000000+08:00','2026-12-23 10:00:00.000000000+08:00')`, nil},
		// channel 3: same group name as channel 1, no remote id (NewAPI shape)
		{`INSERT INTO rate_snapshots VALUES (4,3,NULL,'g-alpha','alpha group in another channel',0.7,NULL,'2026-11-06 00:00:00.000000000+08:00','2026-12-23 10:00:00.000000000+08:00')`, nil},
		{`INSERT INTO rate_change_logs VALUES (1,1,'g-alpha',0.9,0.8,0.95,0.9,'2026-12-22 12:00:00.000000000+08:00')`, nil},
		// channel 1: two balance + two cost samples on the same business day
		{`INSERT INTO balance_snapshots VALUES (1,1,200.50,'2026-12-22 09:00:00.000000000+08:00')`, nil},
		{`INSERT INTO balance_snapshots VALUES (2,1,123.45,'2026-12-22 21:00:00.000000000+08:00')`, nil},
		{`INSERT INTO cost_snapshots VALUES (1,1,3.25,'2026-12-22 09:00:00.000000000+08:00')`, nil},
		{`INSERT INTO cost_snapshots VALUES (2,1,7.50,'2026-12-22 21:00:00.000000000+08:00')`, nil},
		{`INSERT INTO upstream_announcements VALUES (1,1,'ann-1','Maintenance','planned','info','https://same-site.example/n/1',
			'2026-12-20 08:00:00.000000000+08:00','2026-12-20 08:00:00.000000000+08:00','2026-12-20 08:05:00.000000000+08:00',
			'2026-12-20 08:05:00.000000000+08:00','2026-12-20 08:05:00.000000000+08:00')`, nil},
		{`INSERT INTO notification_channels VALUES (1,'tg-main','telegram','','[]',1,0,
			'2026-11-01 00:00:00.000000000+08:00','2026-12-01 00:00:00.000000000+08:00')`, nil},
		{`INSERT INTO notification_channels VALUES (2,'mail-ops','email',?,'[{"events":["rate_changed"],"mode":"all","channel_ids":[1]}]',1,0,
			'2026-11-01 00:00:00.000000000+08:00','2026-12-01 00:00:00.000000000+08:00')`, []any{emailCfg}},
		{`INSERT INTO auth_sessions VALUES (1,'u1','a','b','c','d',NULL,NULL,NULL)`, nil},
		{`INSERT INTO model_eval_cases VALUES (1,'case-1','Case one')`, nil},
		{`INSERT INTO gateway_usage_logs VALUES (1,1,9.99)`, nil},
	}
	for _, ins := range inserts {
		_, err := db.Exec(ins.stmt, ins.args...)
		require.NoError(t, err, ins.stmt)
	}
	require.NoError(t, db.Close())
	return &upmonFixture{t: t, Path: path, DB: db}
}

// reopen lets a test change the source between import runs (the importer only
// ever opens it read-only).
func (f *upmonFixture) queryString(t *testing.T, query string, args ...any) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.Path)
	require.NoError(t, err)
	defer db.Close()
	var out string
	require.NoError(t, db.QueryRow(query, args...).Scan(&out))
	return out
}

func (f *upmonFixture) exec(t *testing.T, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.Path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(stmt, args...)
	require.NoError(t, err, stmt)
}

// ---------------------------------------------------------------------------
// target helpers
// ---------------------------------------------------------------------------

var upmonTables = []string{
	"upmon_import_map", "upmon_import_batches", "upmon_mail_outbox", "upmon_events",
	"upmon_daily", "upmon_samples", "upmon_refresh_leases", "upmon_bindings",
	"upmon_remote_keys", "upmon_groups", "upmon_credentials", "upmon_email_rules",
	"upmon_channels",
}

func upmonReset(t *testing.T) {
	t.Helper()
	require.NotNil(t, integrationDB, "integration harness DB must be initialized")
	_, err := integrationDB.ExecContext(context.Background(),
		`TRUNCATE `+strings.Join(upmonTables, ", ")+` RESTART IDENTITY CASCADE`)
	require.NoError(t, err, "truncate upmon tables")
	_, err = integrationDB.ExecContext(context.Background(), `DELETE FROM settings WHERE key='account_quota_notify_emails'`)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(context.Background(), `DELETE FROM accounts WHERE name LIKE 'gc320-upmon-%'`)
	require.NoError(t, err)
}

func upmonRepo(t *testing.T) *UpstreamMonitorRepository {
	t.Helper()
	return NewUpstreamMonitorRepository(integrationDB)
}

func upmonCount(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM `+table).Scan(&n), table)
	return n
}

type upmonSnapshot struct {
	Rows  map[string]int64
	Stamp map[string]string
}

func upmonSnapshotTake(t *testing.T) upmonSnapshot {
	t.Helper()
	s := upmonSnapshot{Rows: map[string]int64{}, Stamp: map[string]string{}}
	for _, tbl := range upmonTables {
		s.Rows[tbl] = upmonCount(t, tbl)
		var stamp sql.NullString
		_ = integrationDB.QueryRowContext(context.Background(),
			`SELECT MAX(updated_at)::text FROM `+tbl).Scan(&stamp)
		s.Stamp[tbl] = stamp.String
	}
	return s
}

func upmonSnapshotEqual(t *testing.T, before, after upmonSnapshot, msg string) {
	t.Helper()
	for _, tbl := range upmonTables {
		require.Equal(t, before.Rows[tbl], after.Rows[tbl], "%s: row count changed for %s", msg, tbl)
		require.Equal(t, before.Stamp[tbl], after.Stamp[tbl], "%s: updated_at changed for %s", msg, tbl)
	}
}

func upmonNewEncryptor(t *testing.T) SecretCipher {
	t.Helper()
	keyRaw := make([]byte, 32)
	_, err := io.ReadFull(rand.Reader, keyRaw)
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Totp.EncryptionKey = hex.EncodeToString(keyRaw)
	enc, err := NewAESEncryptor(cfg)
	require.NoError(t, err)
	return enc
}

func upmonImportOptions(t *testing.T, f *upmonFixture, apply bool) UpstreamOpsImportOptions {
	t.Helper()
	return UpstreamOpsImportOptions{
		SourcePath:      f.Path,
		Apply:           apply,
		SourceAppSecret: upmonTestSourceSecret,
		Encryptor:       upmonNewEncryptor(t),
		Now:             time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC),
	}
}

// requirePGCode asserts a PostgreSQL SQLSTATE on a driver error so the
// constraint actually enforced by the server is checked, not a message substring.
func requirePGCode(t *testing.T, err error, code string, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	var pqErr *pq.Error
	if errorsAs(err, &pqErr) {
		require.Equal(t, pq.ErrorCode(code), pqErr.Code, "%s (full error: %v)", msg, err)
		return
	}
	require.Contains(t, err.Error(), code, msg)
}

func errorsAs(err error, target **pq.Error) bool {
	for err != nil {
		if pe, ok := err.(*pq.Error); ok {
			*target = pe
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func upmonCreateAccount(t *testing.T, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`INSERT INTO accounts (name, platform, type, credentials, extra)
		 VALUES ($1,'anthropic','apikey','{}'::jsonb,'{}'::jsonb) RETURNING id`, name).Scan(&id))
	return id
}

// ---------------------------------------------------------------------------
// J01: channel/group stable keys, ownership, re-import keeps local ids
// ---------------------------------------------------------------------------

func TestGC320J01(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	srcHash := fileSHA256(t, f.Path)

	require.EqualValues(t, 0, upmonCount(t, "upmon_channels"), "target must start empty before the import")

	rep, err := upmonRepo(t).ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.Equal(t, "apply", rep.Mode)
	require.Equal(t, srcHash, rep.SourceFingerprint, "source fingerprint is the read-only copy's sha256")
	require.True(t, rep.LedgerComplete, "every enumerated source row needs a ledger outcome: %v", rep.LedgerMissing)

	// --- same site, two logins -> two distinct channels ---
	var chA, chB, chC UpmonChannel
	for _, row := range []struct {
		dst *UpmonChannel
		src string
	}{{&chA, "1"}, {&chB, "2"}, {&chC, "3"}} {
		c, err := upmonRepo(t).GetChannelBySource(ctx, UpmonSourceUpstreamOps, row.src)
		require.NoError(t, err, "source channel %s", row.src)
		*row.dst = *c
	}
	require.Equal(t, "https://same-site.example", chA.SiteURL)
	require.Equal(t, chA.SiteURL, chB.SiteURL, "both logins point at the same site")
	require.Equal(t, "alice", chA.Username)
	require.Equal(t, "bob", chB.Username)
	require.NotEqual(t, chA.ID, chB.ID, "same site with two logins must be two rows")
	require.NotEqual(t, chA.StableKey, chB.StableKey)
	require.Equal(t, "upstream_ops:1", chA.StableKey)
	require.Equal(t, "upstream_ops:2", chB.StableKey)
	require.EqualValues(t, 3, upmonCount(t, "upmon_channels"))

	// --- stable_key is UNIQUE ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_channels (stable_key, source_system, source_id, name, type, site_url)
		VALUES ('upstream_ops:1','local','1','dup','sub2api','https://dup.example')`)
	requirePGCode(t, err, "23505", "duplicate stable_key must be rejected")

	// --- groups: two name-keyed rows in one channel + one id-keyed row ---
	groupsA, err := upmonRepo(t).ListGroupsByChannel(ctx, chA.ID)
	require.NoError(t, err)
	require.Len(t, groupsA, 3, "channel 1 has g-alpha, g-beta (no remote id) and rid:42")
	byKey := map[string]UpmonGroup{}
	for _, g := range groupsA {
		byKey[g.StableKey] = g
		require.Equal(t, chA.ID, g.ChannelID)
	}
	require.Contains(t, byKey, "name:g-alpha")
	require.Contains(t, byKey, "name:g-beta")
	require.Contains(t, byKey, "rid:42")
	require.Nil(t, byKey["name:g-alpha"].RemoteGroupID)
	require.NotNil(t, byKey["rid:42"].RemoteGroupID)
	require.EqualValues(t, 42, *byKey["rid:42"].RemoteGroupID)
	require.Equal(t, UpmonPinnedSourceNone, byKey["name:g-alpha"].PinnedSource, "pins did not exist in the source")
	require.False(t, byKey["name:g-alpha"].Pinned)

	// --- same group name in another channel is a different row ---
	groupsC, err := upmonRepo(t).ListGroupsByChannel(ctx, chC.ID)
	require.NoError(t, err)
	require.Len(t, groupsC, 1)
	require.Equal(t, "name:g-alpha", groupsC[0].StableKey, "same stable key text is fine across channels")
	require.NotEqual(t, byKey["name:g-alpha"].ID, groupsC[0].ID, "same-name groups must never share a row across channels")
	require.Equal(t, chC.ID, groupsC[0].ChannelID)

	// --- (channel_id, stable_key) uniqueness ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_groups (channel_id, remote_group_id, stable_key, name)
		VALUES ($1, NULL, 'name:g-alpha', 'dup')`, chA.ID)
	requirePGCode(t, err, "23505", "duplicate (channel_id, stable_key) must be rejected")

	// --- groups cannot be re-parented to another channel (composite FK) ---
	acctID := upmonCreateAccount(t, "gc320-upmon-j01")
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at)
		VALUES ($1, $2, $3, NOW())`, acctID, chC.ID, byKey["name:g-alpha"].ID)
	requirePGCode(t, err, "23503", "binding a channel-1 group into channel 3 must violate the composite FK")

	// --- revision is a real optimistic-lock counter ---
	require.EqualValues(t, 1, chA.Revision, "freshly imported channel starts at revision 1")

	// --- re-import keeps every local id and adds no rows ---
	before := upmonSnapshotTake(t)
	rep2, err := upmonRepo(t).ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep2.LedgerComplete)
	require.EqualValues(t, 3, upmonCount(t, "upmon_channels"), "re-import must not duplicate channels")
	require.EqualValues(t, 4, upmonCount(t, "upmon_groups"), "re-import must not duplicate groups")

	var againA UpmonChannel
	c, err := upmonRepo(t).GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	againA = *c
	require.Equal(t, chA.ID, againA.ID, "re-import must preserve the local channel id")
	groupsAgain, err := upmonRepo(t).ListGroupsByChannel(ctx, chA.ID)
	require.NoError(t, err)
	require.Len(t, groupsAgain, 3)
	for _, g := range groupsAgain {
		require.Equal(t, byKey[g.StableKey].ID, g.ID, "re-import must preserve the local group id for %s", g.StableKey)
	}
	require.EqualValues(t, before.Rows["upmon_groups"], upmonCount(t, "upmon_groups"))
	require.EqualValues(t, before.Rows["upmon_channels"], upmonCount(t, "upmon_channels"))

	// --- source copy is untouched by the import ---
	require.Equal(t, srcHash, fileSHA256(t, f.Path), "the importer must never write to the source copy")
	st, err := os.Stat(f.Path)
	require.NoError(t, err)
	require.Contains(t, rep.DeployDiffs[0], "opened read-only", "read-only open must be recorded: %v", rep.DeployDiffs)
	_ = st
}

// ---------------------------------------------------------------------------
// J02: binding intervals, active uniqueness, concurrent bind keeps one current
// ---------------------------------------------------------------------------

func TestGC320J02(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)

	_, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)

	ch, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	groups, err := repo.ListGroupsByChannel(ctx, ch.ID)
	require.NoError(t, err)
	require.Len(t, groups, 3)
	byKey := map[string]UpmonGroup{}
	for _, g := range groups {
		byKey[g.StableKey] = g
	}
	alpha := byKey["name:g-alpha"]
	beta := byKey["name:g-beta"]
	rid := byKey["rid:42"]

	// A group must be pinned before it can be bound.
	_, err = repo.BindAccount(ctx, UpmonBindInput{AccountID: upmonCreateAccount(t, "gc320-upmon-j02-early"), GroupID: alpha.ID, BoundBy: "test"})
	require.ErrorIs(t, err, ErrUpmonGroupNotBindable, "unpinned group must not be bindable")
	for _, g := range []UpmonGroup{alpha, beta, rid} {
		_, err := repo.SetGroupPinned(ctx, g.ID, true, nil)
		require.NoError(t, err)
	}
	pinnedAlpha, err := repo.GetGroup(ctx, alpha.ID)
	require.NoError(t, err)
	alpha = *pinnedAlpha
	pinnedBeta, err := repo.GetGroup(ctx, beta.ID)
	require.NoError(t, err)
	beta = *pinnedBeta
	require.True(t, alpha.Pinned)
	require.Equal(t, UpmonPinnedSourceLocal, alpha.PinnedSource)

	acct := upmonCreateAccount(t, "gc320-upmon-j02")

	// --- first bind: exactly one active interval, no history yet ---
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	b1, err := repo.BindAccount(ctx, UpmonBindInput{AccountID: acct, GroupID: alpha.ID, BoundBy: "test", Now: t0})
	require.NoError(t, err)
	require.Equal(t, alpha.ID, b1.GroupID)
	require.Equal(t, ch.ID, b1.ChannelID)
	require.Nil(t, b1.EndedAt, "the active binding has an open interval")
	require.True(t, b1.StartedAt.Equal(t0))

	active, err := repo.GetActiveBinding(ctx, acct)
	require.NoError(t, err)
	require.Equal(t, b1.ID, active.ID)

	// --- rebinding closes the previous interval and opens a new one ---
	t1 := t0.Add(time.Hour)
	b2, err := repo.BindAccount(ctx, UpmonBindInput{AccountID: acct, GroupID: beta.ID, BoundBy: "test", Now: t1})
	require.NoError(t, err)
	require.NotEqual(t, b1.ID, b2.ID)
	require.Nil(t, b2.EndedAt)

	hist, err := repo.ListBindingHistory(ctx, acct)
	require.NoError(t, err)
	require.Len(t, hist, 2)
	// newest first
	require.Equal(t, b2.ID, hist[0].ID)
	require.Equal(t, b1.ID, hist[1].ID)
	require.NotNil(t, hist[1].EndedAt, "the superseded interval must be closed")
	require.True(t, hist[1].EndedAt.Equal(t1), "closed exactly at the new interval's start: %v", hist[1].EndedAt)
	require.False(t, hist[1].EndedAt.Before(hist[1].StartedAt), "interval must never end before it starts")

	// --- at most one active binding per account: the partial unique index rejects a second one ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at)
		VALUES ($1,$2,$3,$4)`, acct, ch.ID, rid.ID, t1.Add(time.Minute))
	requirePGCode(t, err, "23505", "a second active binding for the same account must be rejected")

	// --- ended_at >= started_at is enforced by the table CHECK ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at, ended_at)
		VALUES ($1,$2,$3,$4,$5)`, acct, ch.ID, rid.ID, t1, t0)
	requirePGCode(t, err, "23514", "ended_at before started_at must be rejected")

	// --- concurrent binds: exactly one current group survives, history is contiguous ---
	acct2 := upmonCreateAccount(t, "gc320-upmon-j02-concurrent")
	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	base := t1.Add(24 * time.Hour)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			g := alpha
			if i%2 == 1 {
				g = beta
			}
			// Same wall-clock instant for all workers: the lock order is
			// arbitrary, so intervals must stay non-overlapping at one "now".
			_, errs[i] = repo.BindAccount(ctx, UpmonBindInput{
				AccountID: acct2, GroupID: g.ID, BoundBy: fmt.Sprintf("worker-%d", i),
				Now: base,
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "concurrent bind worker %d", i)
	}

	var activeCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_bindings WHERE account_id=$1 AND ended_at IS NULL`, acct2).Scan(&activeCount))
	require.Equal(t, 1, activeCount, "exactly one active binding must survive concurrent binds")

	hist2, err := repo.ListBindingHistory(ctx, acct2)
	require.NoError(t, err)
	require.Len(t, hist2, workers, "every bind keeps its own interval in history")
	require.Equal(t, 1, countOpen(hist2))

	sorted := make([]UpmonBinding, len(hist2))
	copy(sorted, hist2)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartedAt.Equal(sorted[j].StartedAt) {
			return sorted[i].ID < sorted[j].ID
		}
		return sorted[i].StartedAt.Before(sorted[j].StartedAt)
	})
	for i := 0; i+1 < len(sorted); i++ {
		require.NotNil(t, sorted[i].EndedAt, "every interval but the last must be closed (index %d)", i)
		require.False(t, sorted[i].EndedAt.Before(sorted[i].StartedAt), "interval %d must not end before it starts", i)
		require.True(t, !sorted[i].EndedAt.After(sorted[i+1].StartedAt),
			"interval %d must not overlap the next one (%v > %v)", i, sorted[i].EndedAt, sorted[i+1].StartedAt)
	}
	require.Nil(t, sorted[len(sorted)-1].EndedAt)

	// --- the active binding's group/remote key must belong to its channel (composite FK) ---
	otherCh, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)
	freshAcct := upmonCreateAccount(t, "gc320-upmon-j02-foreign")
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at)
		VALUES ($1,$2,$3,$4)`, freshAcct, otherCh.ID, alpha.ID, base)
	requirePGCode(t, err, "23503", "a group from another channel must not be bindable")

	// --- unbind closes the interval; the account has no active binding afterwards ---
	closed, err := repo.UnbindAccount(ctx, acct2, base.Add(96*time.Hour))
	require.NoError(t, err)
	require.NotNil(t, closed.EndedAt)
	_, err = repo.GetActiveBinding(ctx, acct2)
	require.ErrorIs(t, err, ErrUpmonNotFound)

	// --- time index backing history queries exists in the live catalog ---
	var idxCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pg_indexes WHERE tablename='upmon_bindings' AND indexname='idx_upmon_bindings_account_history'`).Scan(&idxCount))
	require.Equal(t, 1, idxCount, "history query must be backed by a real (account_id, started_at DESC) index")
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pg_indexes WHERE tablename='upmon_bindings' AND indexname='uq_upmon_bindings_active_account'`).Scan(&idxCount))
	require.Equal(t, 1, idxCount)
}

func countOpen(bs []UpmonBinding) int {
	n := 0
	for _, b := range bs {
		if b.EndedAt == nil {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// J03: daily records — per-channel / optional remote key / business day
// uniqueness, same-day update in place, channel totals never summed with key
// detail
// ---------------------------------------------------------------------------

func decPtr(t *testing.T, s string) *decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(s)
	require.NoError(t, err)
	return &d
}

func TestGC320J03(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)

	rep, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep.LedgerComplete)

	ch, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	chNoData, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)

	// --- channel-level day built from the two cost samples: final = latest
	// sample (7.50), never the sum of samples (3.25+7.50), closing balance = last
	// balance of that day (123.45), and the last data day is partial.
	days, err := repo.ListDailyByChannel(ctx, ch.ID, "2026-12-01", "2026-12-31", "Asia/Shanghai")
	require.NoError(t, err)
	require.Len(t, days, 1, "one business day for channel 1 (2026-12-22 in Asia/Shanghai)")
	day := days[0]
	require.Equal(t, "2026-12-22", day.BusinessDay)
	require.Equal(t, "channel", day.Scope)
	require.Nil(t, day.RemoteKeyID)
	require.Equal(t, "Asia/Shanghai", day.Timezone)
	require.NotNil(t, day.FinalValue)
	require.True(t, day.FinalValue.Equal(*decPtr(t, "7.5")), "final must be the last sample 7.5, got %s", *day.FinalValue)
	require.NotNil(t, day.LatestValue)
	require.True(t, day.LatestValue.Equal(*decPtr(t, "7.5")))
	require.NotNil(t, day.ClosingBalance)
	require.True(t, day.ClosingBalance.Equal(*decPtr(t, "123.45")), "closing balance must be the last balance sample, got %s", *day.ClosingBalance)
	require.Equal(t, UpmonDailyCompletenessPartial, day.Completeness)
	require.Equal(t, "upstream_ops_snapshots", day.Source)

	// --- channel with no snapshots produces no row (history gap, not 0) ---
	noDataDays, err := repo.ListDailyByChannel(ctx, chNoData.ID, "2026-11-01", "2026-12-31", "Asia/Shanghai")
	require.NoError(t, err)
	require.Empty(t, noDataDays, "no snapshots must not create a zero row")
	var zeroCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_daily WHERE channel_id=$1`, chNoData.ID).Scan(&zeroCount))
	require.Equal(t, 0, zeroCount)

	// --- same-day observation updates in place: no new row ---
	obsLater := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC) // 22:00 Asia/Shanghai
	d, err := repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: ch.ID, BusinessDay: "2026-12-22", Timezone: "Asia/Shanghai",
		LatestValue: decPtr(t, "9.10"), FinalValue: decPtr(t, "9.10"), ClosingBalance: decPtr(t, "111.00"),
		Completeness: UpmonDailyCompletenessPartial, ObservedThrough: &obsLater, Source: "test_obs",
	})
	require.NoError(t, err)
	require.Equal(t, day.ID, d.ID, "same channel/day must update the existing row in place")
	require.True(t, d.FinalValue.Equal(*decPtr(t, "9.1")))
	require.True(t, d.ClosingBalance.Equal(*decPtr(t, "111")))
	require.EqualValues(t, 2, d.Revision, "in-place update bumps revision once")

	var dayCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_daily WHERE channel_id=$1`, ch.ID).Scan(&dayCount))
	require.Equal(t, 1, dayCount, "updating the same day must not add a row")

	// --- an older observation must not overwrite a newer stored one ---
	obsOlder := time.Date(2026, 12, 22, 13, 0, 0, 0, time.UTC)
	d, err = repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: ch.ID, BusinessDay: "2026-12-22", Timezone: "Asia/Shanghai",
		LatestValue: decPtr(t, "1.00"), FinalValue: decPtr(t, "1.00"),
		Completeness: UpmonDailyCompletenessPartial, ObservedThrough: &obsOlder, Source: "test_obs",
	})
	require.NoError(t, err)
	require.Equal(t, day.ID, d.ID)
	require.True(t, d.FinalValue.Equal(*decPtr(t, "9.1")), "stale observation must not overwrite newer value, got %s", *d.FinalValue)

	// --- a newer observation with NULL keeps the known value (NULL never erases
	// and never becomes 0)
	obsNewest := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	d, err = repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: ch.ID, BusinessDay: "2026-12-22", Timezone: "Asia/Shanghai",
		LatestValue: nil, FinalValue: nil, Completeness: UpmonDailyCompletenessPartial,
		ObservedThrough: &obsNewest, Source: "test_obs",
	})
	require.NoError(t, err)
	require.True(t, d.FinalValue.Equal(*decPtr(t, "9.1")), "NULL observation must keep the known value")
	require.True(t, d.ClosingBalance.Equal(*decPtr(t, "111")))

	// --- optional remote key: separate scope row, never mixed with channel row ---
	rk, err := repo.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID: ch.ID, SourceKey: "key-1", RemoteKeyID: "901", Name: "key one", MaskedRef: "sk-...abc",
	})
	require.NoError(t, err)
	require.Equal(t, "active", rk.Status)

	keyDay, err := repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: ch.ID, RemoteKeyID: &rk.ID, BusinessDay: "2026-12-22", Timezone: "Asia/Shanghai",
		LatestValue: decPtr(t, "2.5"), FinalValue: decPtr(t, "2.5"), Completeness: UpmonDailyCompletenessPartial,
		ObservedThrough: &obsLater, Source: "test_key_obs",
	})
	require.NoError(t, err)
	require.Equal(t, "remote_key", keyDay.Scope)
	require.Equal(t, rk.ID, *keyDay.RemoteKeyID)
	require.NotEqual(t, day.ID, keyDay.ID, "key detail must be a different row from the channel total")

	// re-recording the same key day updates in place
	keyDay2, err := repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: ch.ID, RemoteKeyID: &rk.ID, BusinessDay: "2026-12-22", Timezone: "Asia/Shanghai",
		LatestValue: decPtr(t, "3.0"), FinalValue: decPtr(t, "3.0"), Completeness: UpmonDailyCompletenessPartial,
		ObservedThrough: &obsNewest, Source: "test_key_obs",
	})
	require.NoError(t, err)
	require.Equal(t, keyDay.ID, keyDay2.ID, "same channel+key+day updates in place")

	// one channel row + one key row for the day; the channel value stays 9.10
	// and is never 9.10 + 3.0
	all, err := repo.ListDailyByChannel(ctx, ch.ID, "2026-12-22", "2026-12-22", "Asia/Shanghai")
	require.NoError(t, err)
	require.Len(t, all, 2, "channel row and key row are separate")
	chanRow := all[0]
	if all[0].Scope == "remote_key" {
		chanRow = all[1]
	}
	require.Equal(t, "channel", chanRow.Scope)
	require.True(t, chanRow.FinalValue.Equal(*decPtr(t, "9.1")), "channel summary must not absorb key detail: %s", *chanRow.FinalValue)

	// --- DB-level uniqueness: duplicate channel-day row rejected ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_daily (channel_id, scope, business_day, timezone, source)
		VALUES ($1,'channel','2026-12-22','Asia/Shanghai','dup')`, ch.ID)
	requirePGCode(t, err, "23505", "duplicate channel-scope day must hit uq_upmon_daily_channel_day")

	// --- duplicate remote-key day rejected ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_daily (channel_id, scope, remote_key_id, business_day, timezone, source)
		VALUES ($1,'remote_key',$2,'2026-12-22','Asia/Shanghai','dup')`, ch.ID, rk.ID)
	requirePGCode(t, err, "23505", "duplicate key-scope day must hit uq_upmon_daily_remote_key_day")

	// --- scope/remote_key pairing CHECK ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_daily (channel_id, scope, remote_key_id, business_day, timezone)
		VALUES ($1,'channel',$2,'2026-12-23','Asia/Shanghai')`, ch.ID, rk.ID)
	requirePGCode(t, err, "23514", "channel scope with a remote key must violate the scope CHECK")

	// --- a remote key from another channel cannot be used (composite FK) ---
	otherCh, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_daily (channel_id, scope, remote_key_id, business_day, timezone)
		VALUES ($1,'remote_key',$2,'2026-12-23','Asia/Shanghai')`, otherCh.ID, rk.ID)
	requirePGCode(t, err, "23503", "remote key from channel 1 must not attach to channel 3")

	// --- both partial unique indexes exist in the catalog ---
	for _, idx := range []string{"uq_upmon_daily_channel_day", "uq_upmon_daily_remote_key_day"} {
		var n int
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE tablename='upmon_daily' AND indexname=$1`, idx).Scan(&n))
		require.Equal(t, 1, n, "missing index %s", idx)
	}
}

// ---------------------------------------------------------------------------
// J04: events, daily samples and mail outbox each carry an idempotency key and
// time indexes; retrying the same batch duplicates nothing; a failed delivery
// stays pending for the next round
// ---------------------------------------------------------------------------

func TestGC320J04(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)

	rep, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep.LedgerComplete)

	ch, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)

	// --- events: dedup key is (channel_id, dedup_key); re-running the same batch
	// inserts nothing twice ---
	evIn := UpmonEventInput{
		ChannelID: ch.ID, DedupKey: "test:event:1", EventType: "balance_low", SourceKey: "k1",
		OccurredAt: time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC), Summary: "balance low",
		Payload: map[string]any{"balance": "12.5"}, Severity: "warning", Source: "test_obs",
		SourceTable: "manual", SourceRowID: func() *int64 { v := int64(1); return &v }(),
	}
	id1, inserted, err := repo.UpsertEvent(ctx, evIn)
	require.NoError(t, err)
	require.True(t, inserted)
	id2, inserted2, err := repo.UpsertEvent(ctx, evIn)
	require.NoError(t, err)
	require.False(t, inserted2, "retrying the same event must be idempotent")
	require.Equal(t, id1, id2)

	var eventCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND dedup_key=$2`, ch.ID, evIn.DedupKey).Scan(&eventCount))
	require.Equal(t, 1, eventCount)

	// raw duplicate bypassing the repo is rejected by the DB unique constraint
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_events (channel_id, dedup_key, event_type, occurred_at)
		VALUES ($1,$2,'balance_low',NOW())`, ch.ID, evIn.DedupKey)
	requirePGCode(t, err, "23505", "duplicate (channel_id, dedup_key) must be rejected by the unique constraint")

	// imported rate change log came through with its own dedup key
	evs, err := repo.ListEventsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	foundRate := false
	for _, e := range evs {
		if e.EventType == "rate_changed" && e.DedupKey == "rate_change_log:1" {
			foundRate = true
		}
	}
	require.True(t, foundRate, "rate change history imported as a deduplicated event")

	// --- samples: sample_key is the idempotency key ---
	tAt := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	sIn := UpmonSampleInput{
		ChannelID: ch.ID, SampleKey: "manual:test:s1", Kind: "balance", SampledAt: tAt,
		BalanceRaw: decPtr(t, "88.8"), BalanceRawUnit: "USD", BalanceNormalized: decPtr(t, "88.8"),
		NormalizedCurrency: "USD", SourceTable: "manual",
	}
	ins, err := repo.RecordSample(ctx, sIn)
	require.NoError(t, err)
	require.True(t, ins)
	ins2, err := repo.RecordSample(ctx, sIn)
	require.NoError(t, err)
	require.False(t, ins2, "same sample_key must not insert twice")

	var sampleCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_samples WHERE sample_key=$1`, sIn.SampleKey).Scan(&sampleCount))
	require.Equal(t, 1, sampleCount)

	// imported balance/cost samples are keyed by source rowid and stay unique
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_samples WHERE channel_id=$1 AND source_table='balance_snapshots'`, ch.ID).Scan(&sampleCount))
	require.Equal(t, 2, sampleCount)

	// stale refresh generation cannot write samples
	gen, ok, err := repo.AcquireRefreshLease(ctx, ch.ID, "owner-a", time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	stale := sIn
	stale.SampleKey = "manual:test:stale-gen"
	stale.RefreshGeneration = gen - 1
	if stale.RefreshGeneration > 0 {
		_, err = repo.RecordSample(ctx, stale)
		require.ErrorIs(t, err, ErrUpmonStaleGeneration)
	}

	// --- mail outbox: dedup_key is the idempotency key ---
	mailAt := time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC)
	evID := id1
	mIn := UpmonMailInput{
		DedupKey: "mail:test:1", EventID: &evID, ChannelID: &ch.ID, Recipient: "ops@example.com",
		MailType: "balance_low", TemplateKey: "balance_low", MaxAttempts: 2, NextAttemptAt: &mailAt,
		TemplateVars: map[string]any{"balance": "12.5", "password": "must-not-persist", "nested": map[string]any{"api_key": "x", "ok": "kept"}},
	}
	mid1, mIns, err := repo.EnqueueMail(ctx, mIn)
	require.NoError(t, err)
	require.True(t, mIns)
	mid2, mIns2, err := repo.EnqueueMail(ctx, mIn)
	require.NoError(t, err)
	require.False(t, mIns2, "retrying the same mail must be idempotent")
	require.Equal(t, mid1, mid2)

	var varRaw string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT template_vars::text FROM upmon_mail_outbox WHERE id=$1`, mid1).Scan(&varRaw))
	require.NotContains(t, varRaw, "must-not-persist", "outbox must never persist credential-looking vars")
	require.NotContains(t, varRaw, "\"api_key\"")
	require.Contains(t, varRaw, "kept", "non-secret vars survive sanitization")
	require.Contains(t, varRaw, "12.5")

	// --- failure stays pending for the next round ---
	claimed, err := repo.ClaimDueMail(ctx, "worker-1", 10, time.Minute, mailAt)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, mid1, claimed[0].ID)

	// not yet due: claiming later at the same instant yields nothing (row is
	// leased by worker-1)
	again, err := repo.ClaimDueMail(ctx, "worker-1", 10, time.Minute, mailAt)
	require.NoError(t, err)
	require.Empty(t, again, "a leased row must not be claimed twice")

	// first attempt fails; schedule next attempt 10 minutes out
	nextTry := mailAt.Add(10 * time.Minute)
	require.NoError(t, repo.MarkMailResult(ctx, mid1, "worker-1", false, "smtp temporary failure", &nextTry))

	var status string
	var attempts int
	var nextAt time.Time
	var lastErr string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status, attempt_count, next_attempt_at, last_error FROM upmon_mail_outbox WHERE id=$1`, mid1).Scan(&status, &attempts, &nextAt, &lastErr))
	require.Equal(t, "pending", status, "failure must keep the row pending for the next round")
	require.Equal(t, 1, attempts)
	require.Equal(t, "smtp temporary failure", lastErr)
	require.True(t, nextAt.Equal(nextTry))

	// before the next attempt time nothing is due
	early, err := repo.ClaimDueMail(ctx, "worker-1", 10, time.Minute, mailAt.Add(5*time.Minute))
	require.NoError(t, err)
	require.Empty(t, early)

	// at next_attempt_at it is due again; second failure exhausts max attempts -> dead
	second, err := repo.ClaimDueMail(ctx, "worker-2", 10, time.Minute, nextTry)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, 2, second[0].AttemptCount)
	require.NoError(t, repo.MarkMailResult(ctx, mid1, "worker-2", false, "smtp permanent failure", nil))

	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status FROM upmon_mail_outbox WHERE id=$1`, mid1).Scan(&status))
	require.Equal(t, "dead", status, "after max attempts the row is dead, not silently retried forever")

	// a stale lease owner cannot mark results
	mid3, _, err := repo.EnqueueMail(ctx, UpmonMailInput{
		DedupKey: "mail:test:2", Recipient: "ops@example.com", MailType: "rate_changed",
		TemplateKey: "rate_changed", NextAttemptAt: &mailAt,
	})
	require.NoError(t, err)
	third, err := repo.ClaimDueMail(ctx, "worker-3", 10, time.Minute, mailAt)
	require.NoError(t, err)
	require.Len(t, third, 1)
	require.Equal(t, mid3, third[0].ID)
	err = repo.MarkMailResult(ctx, mid3, "someone-else", true, "", nil)
	require.ErrorIs(t, err, ErrUpmonMailLeaseLost)
	require.NoError(t, repo.MarkMailResult(ctx, mid3, "worker-3", true, "", nil))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status FROM upmon_mail_outbox WHERE id=$1`, mid3).Scan(&status))
	require.Equal(t, "sent", status)

	// --- time indexes exist in the live catalog ---
	wantIdx := map[string]string{
		"upmon_events":      "idx_upmon_events_channel_time",
		"upmon_samples":     "idx_upmon_samples_channel_time",
		"upmon_mail_outbox": "idx_upmon_mail_outbox_due",
		"upmon_daily":       "idx_upmon_daily_day",
	}
	for tbl, idx := range wantIdx {
		var n int
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE tablename=$1 AND indexname=$2`, tbl, idx).Scan(&n))
		require.Equal(t, 1, n, "index %s on %s must exist", idx, tbl)
	}
	// the outbox due index is a partial index on pending rows
	var def string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT indexdef FROM pg_indexes WHERE tablename='upmon_mail_outbox' AND indexname='idx_upmon_mail_outbox_due'`).Scan(&def))
	require.Contains(t, def, "WHERE (status = 'pending'::text)")

	// --- retrying the whole import batch duplicates nothing ---
	befEv, befSm, befDaily := upmonCount(t, "upmon_events"), upmonCount(t, "upmon_samples"), upmonCount(t, "upmon_daily")
	rep2, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep2.LedgerComplete)
	require.EqualValues(t, befEv, upmonCount(t, "upmon_events"), "re-import must not duplicate events")
	require.EqualValues(t, befSm, upmonCount(t, "upmon_samples"), "re-import must not duplicate samples")
	require.EqualValues(t, befDaily, upmonCount(t, "upmon_daily"), "re-import must not duplicate daily rows")
	_ = attempts
	_ = lastErr
}

// ---------------------------------------------------------------------------
// J05: read-only consistent SQLite source, dry-run lists source tables, target
// fields and unmappable items, writes nothing and prints no credentials
// ---------------------------------------------------------------------------

func TestGC320J05(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)
	srcHashBefore := fileSHA256(t, f.Path)

	before := upmonSnapshotTake(t)
	require.EqualValues(t, 0, before.Rows["upmon_channels"])

	opts := upmonImportOptions(t, f, false) // dry-run
	rep, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, "dry_run", rep.Mode)
	require.Zero(t, rep.BatchID, "dry-run must not create a batch row")
	require.Equal(t, srcHashBefore, rep.SourceFingerprint)
	require.True(t, rep.LedgerComplete, "dry-run must account for every source row: %v", rep.LedgerMissing)

	// --- zero writes: every upmon table count and updated_at stamp is unchanged ---
	after := upmonSnapshotTake(t)
	upmonSnapshotEqual(t, before, after, "dry-run")
	require.EqualValues(t, before.Rows["upmon_channels"], after.Rows["upmon_channels"])
	require.EqualValues(t, before.Rows["upmon_import_map"], after.Rows["upmon_import_map"])

	// --- report enumerates source tables with per-table counts ---
	for _, tbl := range []string{"channels", "rate_snapshots", "balance_snapshots", "cost_snapshots", "notification_channels"} {
		c, ok := rep.Counts[tbl]
		require.True(t, ok, "report must list source table %s", tbl)
		require.Greater(t, c.SourceRows, int64(0), "source_rows for %s", tbl)
	}
	require.EqualValues(t, 3, rep.Counts["channels"].SourceRows)
	require.EqualValues(t, 3, rep.Counts["channels"].Inserted, "dry-run plans 3 channel inserts")
	require.EqualValues(t, 4, rep.Counts["rate_snapshots"].SourceRows)
	require.EqualValues(t, 4, rep.Counts["rate_snapshots"].Inserted)
	// rows planned against not-yet-existing channels still get a plan (no skipped)
	require.EqualValues(t, 0, rep.Counts["rate_snapshots"].Skipped)
	require.EqualValues(t, 4, rep.Counts["rate_snapshots"].Inserted+rep.Counts["rate_snapshots"].Updated+rep.Counts["rate_snapshots"].Unchanged)

	// --- unmappable items are listed with reasons (excluded source tables) ---
	unmappedByTable := map[string]UpmonImportUnmapped{}
	for _, u := range rep.Unmapped {
		unmappedByTable[u.SourceTable] = u
	}
	for _, want := range []string{"auth_sessions", "model_eval_cases", "gateway_usage_logs"} {
		u, ok := unmappedByTable[want]
		require.True(t, ok, "excluded table %s must be listed as unmappable", want)
		require.Greater(t, u.Rows, int64(0))
		require.NotEmpty(t, u.Reason)
	}
	require.Contains(t, unmappedByTable["auth_sessions"].Reason, "login sessions")
	require.NotContains(t, strings.Join(reportJSONBytes(t, rep), ""), "gateway_groups", "zero-row tables are not noise")

	// --- Telegram notification channel is unmapped in the ledger ---
	require.EqualValues(t, 1, rep.Counts["notification_channels"].Unmapped, "Telegram channel is not migrated")
	require.EqualValues(t, 1, rep.Counts["notification_channels"].Inserted, "email channel is planned for merge")

	// --- channel summaries cover all 3 channels; credential kinds are counts only ---
	require.Len(t, rep.SourceChannels, 3)
	for i, cs := range rep.SourceChannels {
		require.Equal(t, int64(i+1), cs.SourceID)
		require.Equal(t, [][]int64{{3, 1, 2, 2, 2}, {0, 0, 0, 0, 0}, {1, 0, 1, 0, 0}}[i],
			[]int64{cs.RateGroupRows, cs.GroupsWithID, cs.GroupsNoID, cs.BalanceRows, cs.CostRows})
	}
	missing := map[int64][]string{}
	for _, gap := range rep.HistoryGaps {
		missing[gap.ChannelSourceID] = append(missing[gap.ChannelSourceID], gap.Gap)
	}
	require.NotContains(t, missing, int64(1))
	for _, sourceID := range []int64{2, 3} {
		require.Contains(t, missing[sourceID], "no balance snapshots")
		require.Contains(t, missing[sourceID], "no cost snapshots")
	}
	for _, cs := range rep.SourceChannels {
		require.NotEmpty(t, cs.CredentialKind)
		require.NotEmpty(t, cs.CredentialState)
		require.NotContains(t, cs.CredentialKind, "alice-source-password")
	}
	require.Equal(t, int64(1), rep.CredentialKinds["sub2api/password"])
	require.Equal(t, int64(1), rep.CredentialKinds["sub2api/token"])
	require.Equal(t, int64(1), rep.CredentialKinds["newapi/password"])

	// --- deploy-before-differences & pinned source stated ---
	require.Contains(t, rep.PinnedSource, "none_in_source")
	joined := strings.Join(rep.DeployDiffs, "\n")
	require.Contains(t, joined, "opened read-only")
	require.Contains(t, joined, "no per-key daily consumption")
	require.Contains(t, joined, "currency")

	// --- source totals match the SQLite copy ---
	require.Equal(t, "2", rep.SourceTotals["balance_snapshots.count"])
	require.Equal(t, "2", rep.SourceTotals["cost_snapshots.count"])
	require.Equal(t, "3", rep.SourceTotals["channels.count"])

	// --- no source credential material appears anywhere in the report ---
	blob := strings.Join(reportJSONBytes(t, rep), "\n")
	for _, secret := range []string{"alice-source-password", upmonTestSourceSecret} {
		require.NotContains(t, blob, secret, "report must never contain secrets")
	}
	require.NotContains(t, blob, f.queryString(t, `SELECT password_cipher FROM channels WHERE id=1`))

	// --- the source file is byte-identical before and after ---
	require.Equal(t, srcHashBefore, fileSHA256(t, f.Path), "the source copy must be untouched")

	// --- dry-run on a populated target reports unchanged, still zero writes ---
	_, err = repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	populated := upmonSnapshotTake(t)
	dry2, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, false))
	require.NoError(t, err)
	require.True(t, dry2.LedgerComplete)
	require.EqualValues(t, 0, dry2.Counts["channels"].Inserted, "second dry-run sees existing channels")
	require.EqualValues(t, 3, dry2.Counts["channels"].Unchanged)
	require.EqualValues(t, 0, dry2.Counts["rate_snapshots"].Inserted)
	require.EqualValues(t, 4, dry2.Counts["rate_snapshots"].Unchanged)
	afterDry2 := upmonSnapshotTake(t)
	upmonSnapshotEqual(t, populated, afterDry2, "dry-run on populated target")
	require.Equal(t, srcHashBefore, fileSHA256(t, f.Path))
}

func reportJSONBytes(t *testing.T, v any) []string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return []string{string(b)}
}

// ---------------------------------------------------------------------------
// J06: credentials — password mode re-wraps inside the controlled importer,
// login sessions are never migrated, an unrecoverable column needs
// re-authorization and ciphertext is never treated as plaintext
// ---------------------------------------------------------------------------

func TestGC320J06(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)

	// --- apply WITH the source secret + host encryptor ---
	opts := upmonImportOptions(t, f, true)
	enc := opts.Encryptor
	rep, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.True(t, rep.LedgerComplete)

	chA, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1") // password mode
	require.NoError(t, err)
	chB, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "2") // token mode
	require.NoError(t, err)
	chC, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3") // no credential in source
	require.NoError(t, err)

	// --- password mode: stored cipher is the host encryptor's, wraps the real
	// source plaintext, and is NOT the source ciphertext copied verbatim ---
	credA, err := repo.GetChannelCredential(ctx, chA.ID)
	require.NoError(t, err)
	require.Equal(t, "password", credA.CredentialMode)
	require.Equal(t, "wrapped", credA.State)
	require.NotEmpty(t, credA.CipherText)
	require.Equal(t, "aes256gcm_b64_v1", credA.CipherFormat)
	require.NotNil(t, credA.WrappedAt)
	require.NotEqual(t, chA.CredentialRef, "")
	require.Equal(t, chA.CredentialRef, credA.Ref, "channel credential_ref points at this credential row")

	sourceCipherA := f.queryString(t, `SELECT password_cipher FROM channels WHERE id=1`)
	require.NotEqual(t, sourceCipherA, credA.CipherText, "source ciphertext must not be copied verbatim")
	// host-side decrypt gives back the original plaintext (re-wrap worked)
	plain, err := enc.Decrypt(credA.CipherText)
	require.NoError(t, err)
	require.Equal(t, "alice-source-password", plain, "host re-wrap must preserve the credential value")
	// the host ciphertext must not decrypt with the source key (different crypto)
	_, err = decryptUpstreamOpsCipher(upmonTestSourceSecret, credA.CipherText)
	require.Error(t, err, "source key must not open the host ciphertext")
	// the source cipher sha256 is recorded for traceability, not the cipher
	require.Equal(t, sha256String(sourceCipherA), credA.SourceCipherSHA256)
	require.NotContains(t, credA.CipherText, "alice-source-password", "stored value is ciphertext, not plaintext")

	// --- token mode: login-session blob is NOT migrated -> needs_reauth, no cipher ---
	credB, err := repo.GetChannelCredential(ctx, chB.ID)
	require.NoError(t, err)
	require.Equal(t, "token", credB.CredentialMode)
	require.Equal(t, "needs_reauth", credB.State)
	require.Empty(t, credB.CipherText, "token-mode session blob must not be stored")
	require.Equal(t, "", chB.CredentialRef, "no wrapped ref for a needs_reauth channel")

	// --- source with no credential: missing, no cipher ---
	credC, err := repo.GetChannelCredential(ctx, chC.ID)
	require.NoError(t, err)
	require.Equal(t, "missing", credC.State)
	require.Empty(t, credC.CipherText)

	// --- the wrapped state CHECK: wrapped requires a non-empty cipher ---
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_credentials (channel_id, ref, credential_mode, cipher_text, state)
		VALUES ($1,'upmon_cred_test_bad','password','','wrapped')`, upChID(t, repo, "3"))
	requirePGCode(t, err, "23514", "wrapped state without ciphertext must be rejected")

	// --- no login-session material anywhere in the target ---
	var authSessions int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_name='upmon_auth_sessions'`).Scan(&authSessions))
	require.Equal(t, 0, authSessions, "no login-session table may exist in the target")

	var leaked int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_credentials WHERE cipher_text LIKE '%access_token%' OR cipher_text LIKE '%tok%'`).Scan(&leaked))
	require.Equal(t, 0, leaked, "token/session blobs must not be stored")

	// auth_sessions source table is reported unmapped
	foundAuth := false
	for _, u := range rep.Unmapped {
		if u.SourceTable == "auth_sessions" {
			foundAuth = true
			require.EqualValues(t, 1, u.Rows)
			require.Contains(t, u.Reason, "login sessions")
		}
	}
	require.True(t, foundAuth)

	// --- re-import is idempotent: still one credential row per channel ---
	_, err = repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	var credRows int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_credentials`).Scan(&credRows))
	require.Equal(t, 3, credRows, "one credential row per channel after re-import")

	// --- apply WITHOUT source secret: password channel becomes needs_reauth,
	// never a guess and never ciphertext treated as plaintext ---
	upmonReset(t)
	optsNoSecret := upmonImportOptions(t, f, true)
	optsNoSecret.SourceAppSecret = ""
	rep2, err := repo.ImportUpstreamOps(ctx, optsNoSecret)
	require.NoError(t, err)
	require.True(t, rep2.LedgerComplete)
	chA2, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	credA2, err := repo.GetChannelCredential(ctx, chA2.ID)
	require.NoError(t, err)
	require.Equal(t, "needs_reauth", credA2.State, "without APP_SECRET the cipher cannot be re-wrapped")
	require.Empty(t, credA2.CipherText, "no ciphertext may be stored when it cannot be re-wrapped")
	require.EqualValues(t, 3, rep2.Counts["channels"].Inserted, "all three channels still import (credential state is separate)")
	require.Greater(t, rep2.Counts["channel_credentials"].NeedsReauth, int64(0),
		"credential outcome lives in the channel_credentials ledger table: %+v", rep2.Counts)

	// --- wrong APP_SECRET: decrypt fails -> needs_reauth, no guessed value ---
	upmonReset(t)
	optsWrong := upmonImportOptions(t, f, true)
	optsWrong.SourceAppSecret = "wrong-secret"
	_, err = repo.ImportUpstreamOps(ctx, optsWrong)
	require.NoError(t, err)
	chA3, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	credA3, err := repo.GetChannelCredential(ctx, chA3.ID)
	require.NoError(t, err)
	require.Equal(t, "needs_reauth", credA3.State, "undecryptable source cipher must require re-authorization")
	require.Empty(t, credA3.CipherText)
}

func upChID(t *testing.T, repo *UpstreamMonitorRepository, sourceID string) int64 {
	t.Helper()
	c, err := repo.GetChannelBySource(context.Background(), UpmonSourceUpstreamOps, sourceID)
	require.NoError(t, err)
	return c.ID
}

// ---------------------------------------------------------------------------
// J07: import twice — no row duplicated, totals identical; email subscription
// merged; per-key consumption absent; raw amount/unit stays NULL
// ---------------------------------------------------------------------------

func targetTableCounts(t *testing.T) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, tbl := range []string{"upmon_channels", "upmon_credentials", "upmon_groups", "upmon_samples", "upmon_daily", "upmon_events", "upmon_email_rules"} {
		out[tbl] = upmonCount(t, tbl)
	}
	return out
}

func TestGC320J07(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)

	_, err := integrationDB.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('account_quota_notify_emails', '["existing@example.com"]')`)
	require.NoError(t, err)

	rep1, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep1.LedgerComplete)
	require.EqualValues(t, 3, rep1.Counts["channels"].Inserted)
	first := targetTableCounts(t)
	require.EqualValues(t, 3, first["upmon_channels"])
	require.EqualValues(t, 3, first["upmon_credentials"])
	require.EqualValues(t, 4, first["upmon_groups"])
	require.EqualValues(t, 4, first["upmon_samples"])
	require.EqualValues(t, 1, first["upmon_daily"])
	require.EqualValues(t, 2, first["upmon_events"])

	// the second full import changes nothing in the target
	rep2, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep2.LedgerComplete)
	second := targetTableCounts(t)
	for tbl, n := range first {
		require.EqualValues(t, n, second[tbl], "table %s changed on re-import", tbl)
	}
	require.EqualValues(t, 0, rep2.Counts["channels"].Inserted)
	require.EqualValues(t, 3, rep2.Counts["channels"].Unchanged)
	require.EqualValues(t, 4, rep2.Counts["rate_snapshots"].Unchanged)

	// totals from the target match the source sums exactly (no double counting)
	chA, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	var balSum, costSum string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COALESCE(SUM(balance_normalized),0)::text FROM upmon_samples WHERE channel_id=$1 AND source_table='balance_snapshots'`, chA.ID).Scan(&balSum))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COALESCE(SUM(today_cost_normalized),0)::text FROM upmon_samples WHERE channel_id=$1 AND source_table='cost_snapshots'`, chA.ID).Scan(&costSum))
	balD, err := decimal.NewFromString(balSum)
	require.NoError(t, err)
	costD, err := decimal.NewFromString(costSum)
	require.NoError(t, err)
	require.True(t, balD.Equal(*decPtr(t, "323.95")), "balance sum must equal the source (200.50+123.45), got %s", balSum)
	require.True(t, costD.Equal(*decPtr(t, "10.75")), "cost sum must equal the source (3.25+7.50), got %s", costSum)
	require.Equal(t, "323.95", rep2.TargetTotals["balance_snapshots.sum"])

	// currency stays unknown (empty), never guessed as USD
	require.Equal(t, "", chA.Currency)

	// raw amount/unit stay NULL: only the normalized value is known
	var rawFilled, normFilled int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE balance_raw IS NOT NULL), COUNT(*) FILTER (WHERE balance_normalized IS NOT NULL) FROM upmon_samples WHERE source_table='balance_snapshots'`).Scan(&rawFilled, &normFilled))
	require.Equal(t, 0, rawFilled, "raw amount/unit must stay unknown")
	require.Equal(t, 2, normFilled)

	// --- no per-key daily rows are derived (no source per-key consumption) ---
	var keyDaily int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_daily WHERE scope='remote_key'`).Scan(&keyDaily))
	require.Equal(t, 0, keyDaily)

	// --- groups are recorded with raw ratios; rate history stays readable ---
	groups, err := repo.ListGroupsByChannel(ctx, chA.ID)
	require.NoError(t, err)
	require.Len(t, groups, 3)
	for _, g := range groups {
		require.Equal(t, UpmonPinnedSourceNone, g.PinnedSource, "source has no pinned group")
	}

	// --- only rate_changed + announcement event types were imported ---
	rows, err := integrationDB.QueryContext(ctx, `SELECT DISTINCT event_type FROM upmon_events ORDER BY event_type`)
	require.NoError(t, err)
	defer rows.Close()
	var types []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		types = append(types, s)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"announcement", "rate_changed"}, types, "no session/model-test/notification-log events may be imported")

	// --- email subscription merged with the local notify list ---
	rules, err := repo.ListEmailRules(ctx)
	require.NoError(t, err)
	require.Len(t, rules, 1, "merged email rule must exist exactly once after two imports")
	rule := rules[0]
	require.Equal(t, "upstream_ops", rule.Source)
	require.Equal(t, "merged_email_subscriptions", rule.SourceKey)
	require.True(t, rule.Enabled)
	require.True(t, rule.MergedExisting)
	require.Equal(t, "all", rule.Mode)
	require.Equal(t, []string{"rate_changed"}, rule.Events)
	require.Equal(t, []int64{chA.ID}, rule.ChannelIDs)
	require.Contains(t, rule.Recipients, "existing@example.com")
	require.Contains(t, rule.Recipients, "ops@example.com")

	// --- Telegram channel is not migrated: no rule or row for it ---
	var nonEmail int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_email_rules WHERE source='upstream_ops' AND source_key <> 'merged_email_subscriptions'`).Scan(&nonEmail))
	require.Equal(t, 0, nonEmail)

	// --- excluded source tables are listed, not imported ---
	excluded := map[string]bool{}
	for _, u := range rep1.Unmapped {
		excluded[u.SourceTable] = true
	}
	for _, want := range []string{"auth_sessions", "model_eval_cases", "gateway_usage_logs"} {
		require.True(t, excluded[want], "excluded table %s must be reported", want)
	}
}

// ---------------------------------------------------------------------------
// J08: incremental watermark, per-batch reconciliation, resume after an
// interruption, and the conflict list for locally edited rows
// ---------------------------------------------------------------------------

func TestGC320J09(t *testing.T) {
	ctx := context.Background()
	repo := upmonRepo(t)

	// === 1. full apply -> incremental with ONE new rate row: groups that are
	// still upstream must stay active (the incremental key set is partial and
	// must never be used for a stale judgement) ===
	upmonReset(t)
	f := newUpstreamOpsFixture(t)
	repFull, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, repFull.LedgerComplete)
	chA, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	allActive := func(chID int64, msg string) map[string]UpmonGroup {
		g, gerr := repo.ListGroupsByChannel(ctx, chID)
		require.NoError(t, gerr)
		out := map[string]UpmonGroup{}
		for _, x := range g {
			out[x.StableKey] = x
			require.Equal(t, UpmonGroupStatusActive, x.Status, "%s: group %s status=%q reason=%q", msg, x.StableKey, x.Status, x.StatusReason)
			require.Empty(t, x.StatusReason, "%s: group %s status_reason must be cleared", msg, x.StableKey)
		}
		return out
	}
	before := allActive(chA.ID, "after full apply")

	// pin one group so the BindAccount main path can be exercised later.
	pinnedAlpha, err := repo.SetGroupPinned(ctx, before["name:g-alpha"].ID, true, nil)
	require.NoError(t, err)
	require.True(t, pinnedAlpha.Pinned)

	// one new rate row in the same channel, no group removed.
	f.exec(t, `INSERT INTO rate_snapshots VALUES (5,1,NULL,'g-new','new group',0.55,NULL,'2026-12-24 09:00:00.000000000+08:00','2026-12-24 09:00:00.000000000+08:00')`)

	incOpts := upmonImportOptions(t, f, true)
	incOpts.Incremental = true
	repInc, err := repo.ImportUpstreamOps(ctx, incOpts)
	require.NoError(t, err)
	require.True(t, repInc.LedgerComplete, "incremental ledger must reconcile: %v", repInc.LedgerMissing)
	require.Equal(t, repFull.BatchID, repInc.PreviousBatchID)
	require.EqualValues(t, 1, repInc.Counts["rate_snapshots"].Inserted, "only the new rate row: %+v", repInc.Counts["rate_snapshots"])
	require.Equal(t, int64(5), repInc.Watermark["rate_snapshots"])

	afterInc := allActive(chA.ID, "after incremental with one new rate row")
	require.Contains(t, afterInc, "name:g-alpha")
	require.Contains(t, afterInc, "name:g-beta")
	require.Contains(t, afterInc, "rid:42")
	require.Contains(t, afterInc, "name:g-new")
	require.Equal(t, before["name:g-alpha"].ID, afterInc["name:g-alpha"].ID, "existing group keeps its local id")
	require.Equal(t, pinnedAlpha.Revision, afterInc["name:g-alpha"].Revision, "an untouched group is not rewritten by an incremental run")
	require.True(t, afterInc["name:g-alpha"].Pinned, "local pin survives the incremental run")
	require.Equal(t, UpmonPinnedSourceLocal, afterInc["name:g-alpha"].PinnedSource)

	// the pinned group is still bindable end-to-end.
	acct := upmonCreateAccount(t, "gc320-upmon-j09-bind")
	b, err := repo.BindAccount(ctx, UpmonBindInput{AccountID: acct, GroupID: afterInc["name:g-alpha"].ID, BoundBy: "test"})
	require.NoError(t, err, "BindAccount must accept the group that stayed active")
	require.Equal(t, afterInc["name:g-alpha"].ID, b.GroupID)

	// === 2. a group flagged needs_review heals on the next full apply ===
	// Simulate the historical stale flag (or an operator-driven flag) with no
	// local edit: the next full scan re-observes the group and must restore it.
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET status='needs_review',
		status_reason='not present in latest remote observation', revision=revision+1
		WHERE id=$1`, afterInc["name:g-beta"].ID)
	require.NoError(t, err)
	betaFlagged, err := repo.GetGroup(ctx, afterInc["name:g-beta"].ID)
	require.NoError(t, err)
	require.Equal(t, UpmonGroupStatusNeedsReview, betaFlagged.Status)
	require.NotEmpty(t, betaFlagged.StatusReason)

	// same source, full apply: nothing changed in the source values, yet the
	// status must repair even though the row is unchanged otherwise.
	repHeal, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, repHeal.LedgerComplete)
	require.NotEqual(t, repInc.BatchID, repHeal.BatchID)
	betaHealed, err := repo.GetGroup(ctx, afterInc["name:g-beta"].ID)
	require.NoError(t, err)
	require.Equal(t, UpmonGroupStatusActive, betaHealed.Status, "re-observed group must heal to active")
	require.Empty(t, betaHealed.StatusReason, "status_reason must be cleared on heal")
	require.Greater(t, betaHealed.Revision, betaFlagged.Revision, "heal bumps revision so readers see the change")
	require.Nil(t, betaHealed.LocalModifiedAt, "importer does not mark the healed row locally modified")

	// heal is idempotent: the next full apply leaves the repaired row untouched.
	repSteady, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, repSteady.LedgerComplete)
	betaSteady, err := repo.GetGroup(ctx, afterInc["name:g-beta"].ID)
	require.NoError(t, err)
	require.Equal(t, betaHealed.Revision, betaSteady.Revision, "a steady-state re-import does not keep bumping revision")
}

// J10: the 5-row source whose ids are NOT in channel-major order
// (1,2,3 = channel 1; 4 = channel 3; 5 = channel 1/new). Verified per row:
// source id -> upmon_import_map -> target group, including channel 3's
// same-name group, across a full apply, an interrupted resume and an
// incremental run. A full apply must cover every source rowid in its own
// batch (checking LedgerComplete or total counts is not enough: the old
// channel-major ordering advanced the id cursor to 5 and then silently skipped
// id=4, which stayed invisible in aggregate counts because the target row
// already existed).
func TestGC320J10(t *testing.T) {
	ctx := context.Background()
	repo := upmonRepo(t)
	newFiveRow := func() *upmonFixture {
		f := newUpstreamOpsFixture(t)
		f.exec(t, `INSERT INTO rate_snapshots VALUES (5,1,NULL,'g-new','new group',0.55,NULL,'2026-12-24 09:00:00.000000000+08:00','2026-12-24 09:00:00.000000000+08:00')`)
		return f
	}
	expected := []struct {
		rowid int64
		chSrc string
		key   string
	}{{1, "1", "name:g-alpha"}, {2, "1", "name:g-beta"}, {3, "1", "rid:42"}, {4, "3", "name:g-alpha"}, {5, "1", "name:g-new"}}

	verifyMapping := func(f *upmonFixture, batchID int64, label string) {
		for _, exp := range expected {
			tgtCh, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, exp.chSrc)
			require.NoError(t, err, label)
			groups, err := repo.ListGroupsByChannel(ctx, tgtCh.ID)
			require.NoError(t, err, label)
			var want *UpmonGroup
			for i := range groups {
				if groups[i].StableKey == exp.key {
					want = &groups[i]
				}
			}
			require.NotNil(t, want, "%s: channel %s has group %s", label, exp.chSrc, exp.key)

			var targetTable, targetID, outcome, note string
			err = integrationDB.QueryRowContext(ctx, `SELECT target_table, target_id, outcome, note FROM upmon_import_map
				WHERE batch_id=$1 AND source_table='rate_snapshots' AND source_rowid=$2`, batchID, exp.rowid).
				Scan(&targetTable, &targetID, &outcome, &note)
			require.NoError(t, err, "%s: rate_snapshots#%d must be ledgered in batch %d", label, exp.rowid, batchID)
			require.Equal(t, "upmon_groups", targetTable, "%s: rate_snapshots#%d", label, exp.rowid)
			require.Equal(t, fmt.Sprint(want.ID), targetID, "%s: rate_snapshots#%d -> target group", label, exp.rowid)
			require.NotEqual(t, "skipped", outcome, "%s: rate_snapshots#%d outcome", label, exp.rowid)
			require.NotEqual(t, "skipped", note, "%s: rate_snapshots#%d note", label, exp.rowid)
		}
		// cross-channel same-name groups are distinct rows
		ch1, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
		require.NoError(t, err)
		ch3, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
		require.NoError(t, err)
		g1, err := repo.ListGroupsByChannel(ctx, ch1.ID)
		require.NoError(t, err)
		g3, err := repo.ListGroupsByChannel(ctx, ch3.ID)
		require.NoError(t, err)
		var idAlpha1, idAlpha3 int64
		for _, g := range g1 {
			if g.StableKey == "name:g-alpha" {
				idAlpha1 = g.ID
			}
		}
		for _, g := range g3 {
			if g.StableKey == "name:g-alpha" {
				idAlpha3 = g.ID
			}
		}
		require.NotZero(t, idAlpha1, label)
		require.NotZero(t, idAlpha3, label)
		require.NotEqual(t, idAlpha1, idAlpha3, "%s: same-name groups across channels must stay separate rows", label)
		require.Len(t, g1, 4, "%s: channel 1 has 4 groups", label)
		require.Len(t, g3, 1, "%s: channel 3 has 1 group", label)
	}

	// --- A. full apply on the 5-row source ---
	upmonReset(t)
	fA := newFiveRow()
	repA, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, fA, true))
	require.NoError(t, err)
	require.True(t, repA.LedgerComplete, "%v", repA.LedgerMissing)
	require.EqualValues(t, 5, repA.Counts["rate_snapshots"].Inserted, "%+v", repA.Counts["rate_snapshots"])
	require.EqualValues(t, 5, upmonCount(t, "upmon_groups"))
	verifyMapping(fA, repA.BatchID, "full apply")
	// the new row (id 5) really landed on channel 1, not swallowed by channel 3
	alpha5, err := repo.ListGroupsByChannel(ctx, func() int64 { c, _ := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1"); return c.ID }())
	require.NoError(t, err)
	var newGroupID int64
	for _, g := range alpha5 {
		if g.StableKey == "name:g-new" {
			newGroupID = g.ID
		}
	}
	require.NotZero(t, newGroupID)

	// --- B. interrupted apply + resume on the same 5-row source ---
	upmonReset(t)
	fB := newFiveRow()
	encB := upmonNewEncryptor(t)
	failOpts := upmonImportOptions(t, fB, true)
	failOpts.Encryptor = encB
	// 3 channel rows + 4 rate rows = 7 ticks; the 8th tick (rate row id=5)
	// fails, leaving rate_snapshots checkpoint = 4.
	failOpts.failAfterRows = 7
	repFail, err := repo.ImportUpstreamOps(ctx, failOpts)
	require.Error(t, err)
	require.NotNil(t, repFail)
	// rows 1..4 were applied in the failed batch: 3 ch1 groups + 1 ch3 group
	require.EqualValues(t, 4, upmonCount(t, "upmon_groups"))
	// the failed batch ledgered exactly ids 1..4 of rate_snapshots
	var ledgeredFail []int64
	rows, err := integrationDB.QueryContext(ctx, `SELECT source_rowid FROM upmon_import_map
		WHERE batch_id=$1 AND source_table='rate_snapshots' ORDER BY source_rowid`, repFail.BatchID)
	require.NoError(t, err)
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ledgeredFail = append(ledgeredFail, id)
	}
	rows.Close()
	require.Equal(t, []int64{1, 2, 3, 4}, ledgeredFail, "failed batch processed ids 1..4 in id order")

	ch3Before, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)
	g3Before, err := repo.ListGroupsByChannel(ctx, ch3Before.ID)
	require.NoError(t, err)
	require.Len(t, g3Before, 1)
	alpha3Before := g3Before[0].ID

	resumeOpts := upmonImportOptions(t, fB, true)
	resumeOpts.Encryptor = encB
	repResume, err := repo.ImportUpstreamOps(ctx, resumeOpts)
	require.NoError(t, err)
	require.True(t, repResume.LedgerComplete, "%v", repResume.LedgerMissing)
	require.Equal(t, repFail.BatchID, repResume.PreviousBatchID)
	// the resumed batch handles only the remaining new-rate row (id 5)
	var ledgeredResume []int64
	rows2, err := integrationDB.QueryContext(ctx, `SELECT source_rowid FROM upmon_import_map
		WHERE batch_id=$1 AND source_table='rate_snapshots' ORDER BY source_rowid`, repResume.BatchID)
	require.NoError(t, err)
	for rows2.Next() {
		var id int64
		require.NoError(t, rows2.Scan(&id))
		ledgeredResume = append(ledgeredResume, id)
	}
	rows2.Close()
	require.Equal(t, []int64{5}, ledgeredResume, "resume continues at id 5, does not re-import 1..4")
	require.EqualValues(t, 5, upmonCount(t, "upmon_groups"), "the resumed run adds only channel 1's new group")
	ch3After, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)
	g3After, err := repo.ListGroupsByChannel(ctx, ch3After.ID)
	require.NoError(t, err)
	require.Len(t, g3After, 1)
	require.Equal(t, alpha3Before, g3After[0].ID, "channel 3's same-name group keeps the id from the failed run")
	require.Equal(t, UpmonGroupStatusActive, g3After[0].Status, "resume must not flag the group it skipped as stale")
	// per-row target mapping across the two batches
	for _, exp := range expected {
		batch := repFail.BatchID
		if exp.rowid == 5 {
			batch = repResume.BatchID
		}
		tgtCh, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, exp.chSrc)
		require.NoError(t, err)
		groups, err := repo.ListGroupsByChannel(ctx, tgtCh.ID)
		require.NoError(t, err)
		var want int64
		for _, g := range groups {
			if g.StableKey == exp.key {
				want = g.ID
			}
		}
		require.NotZero(t, want, "resume: channel %s group %s", exp.chSrc, exp.key)
		var targetID string
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT target_id FROM upmon_import_map
			WHERE batch_id=$1 AND source_table='rate_snapshots' AND source_rowid=$2`, batch, exp.rowid).Scan(&targetID))
		require.Equal(t, fmt.Sprint(want), targetID, "resume: rate_snapshots#%d -> target group", exp.rowid)
	}

	// --- C. incremental after the full apply: only the new row, existing groups intact ---
	upmonReset(t)
	fC := newUpstreamOpsFixture(t) // 4 rows: ids 1,2,3 (ch1) + 4 (ch3)
	repC1, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, fC, true))
	require.NoError(t, err)
	require.True(t, repC1.LedgerComplete)
	require.EqualValues(t, 4, upmonCount(t, "upmon_groups"))
	ch3C, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)
	g3C, err := repo.ListGroupsByChannel(ctx, ch3C.ID)
	require.NoError(t, err)
	require.Len(t, g3C, 1)
	alpha3C := g3C[0].ID

	// append id 5 (channel 1) to the same source, run incremental
	fC.exec(t, `INSERT INTO rate_snapshots VALUES (5,1,NULL,'g-new','new group',0.55,NULL,'2026-12-24 09:00:00.000000000+08:00','2026-12-24 09:00:00.000000000+08:00')`)
	incOpts := upmonImportOptions(t, fC, true)
	incOpts.Incremental = true
	repC2, err := repo.ImportUpstreamOps(ctx, incOpts)
	require.NoError(t, err)
	require.True(t, repC2.LedgerComplete, "%v", repC2.LedgerMissing)
	require.EqualValues(t, 1, repC2.Counts["rate_snapshots"].Inserted, "%+v", repC2.Counts["rate_snapshots"])
	require.EqualValues(t, 5, upmonCount(t, "upmon_groups"))
	ch3C2, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
	require.NoError(t, err)
	g3C2, err := repo.ListGroupsByChannel(ctx, ch3C2.ID)
	require.NoError(t, err)
	require.Len(t, g3C2, 1)
	require.Equal(t, alpha3C, g3C2[0].ID)
	require.Equal(t, UpmonGroupStatusActive, g3C2[0].Status, "incremental must not flag channel 3's skipped group as stale")
	// incremental batch ledgered only id 5
	var ledgeredInc []int64
	rows3, err := integrationDB.QueryContext(ctx, `SELECT source_rowid FROM upmon_import_map
		WHERE batch_id=$1 AND source_table='rate_snapshots' ORDER BY source_rowid`, repC2.BatchID)
	require.NoError(t, err)
	for rows3.Next() {
		var id int64
		require.NoError(t, rows3.Scan(&id))
		ledgeredInc = append(ledgeredInc, id)
	}
	rows3.Close()
	require.Equal(t, []int64{5}, ledgeredInc)
	// and the incremental batch maps the new row to channel 1's new group
	ch1C2, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	g1C2, err := repo.ListGroupsByChannel(ctx, ch1C2.ID)
	require.NoError(t, err)
	var newID int64
	for _, g := range g1C2 {
		if g.StableKey == "name:g-new" {
			newID = g.ID
		}
	}
	require.NotZero(t, newID)
	var mappedID string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT target_id FROM upmon_import_map
		WHERE batch_id=$1 AND source_table='rate_snapshots' AND source_rowid=5`, repC2.BatchID).Scan(&mappedID))
	require.Equal(t, fmt.Sprint(newID), mappedID)
}

// J11: a complete full scan where a group genuinely disappeared upstream still
// flags it (missing for id-keyed, needs_review for name-keyed); a group that is
// re-observed heals to active without touching its local pin or local edits.
func TestGC320J11(t *testing.T) {
	ctx := context.Background()
	repo := upmonRepo(t)
	upmonReset(t)
	f := newUpstreamOpsFixture(t)
	rep1, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep1.LedgerComplete)
	ch1, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	byKey := func(chID int64) map[string]UpmonGroup {
		gs, gerr := repo.ListGroupsByChannel(ctx, chID)
		require.NoError(t, gerr)
		out := map[string]UpmonGroup{}
		for _, g := range gs {
			out[g.StableKey] = g
		}
		return out
	}
	g1 := byKey(ch1.ID)
	require.Contains(t, g1, "name:g-beta")
	require.Contains(t, g1, "rid:42")
	// pin g-alpha locally so we can prove the heal never changes the pin
	pinned, err := repo.SetGroupPinned(ctx, g1["name:g-alpha"].ID, true, nil)
	require.NoError(t, err)
	require.True(t, pinned.Pinned)

	// delete the name-keyed g-beta and the id-keyed rid:42 upstream
	f.exec(t, `DELETE FROM rate_snapshots WHERE id IN (2,3)`)
	rep2, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep2.LedgerComplete, "%v", rep2.LedgerMissing)
	g2 := byKey(ch1.ID)
	require.Equal(t, UpmonGroupStatusNeedsReview, g2["name:g-beta"].Status, "name-keyed vanished group -> needs_review")
	require.Equal(t, "not present in latest remote observation", g2["name:g-beta"].StatusReason)
	require.Equal(t, UpmonGroupStatusMissing, g2["rid:42"].Status, "id-keyed vanished group -> missing")
	require.Equal(t, "not present in latest remote observation", g2["rid:42"].StatusReason)
	require.Equal(t, UpmonGroupStatusActive, g2["name:g-alpha"].Status, "still-present group stays active")
	require.True(t, g2["name:g-alpha"].Pinned, "stale judgement never touches the local pin")
	require.Equal(t, g1["name:g-alpha"].ID, g2["name:g-alpha"].ID)

	// restore both rows upstream -> the next full scan heals them to active
	f.exec(t, `INSERT INTO rate_snapshots VALUES (2,1,NULL,'g-beta','beta group',0.6,0.75,'2026-11-05 00:00:00.000000000+08:00','2026-12-23 10:00:00.000000000+08:00')`)
	f.exec(t, `INSERT INTO rate_snapshots VALUES (3,1,42,'g-rid','id group',0.5,NULL,'2026-11-05 00:00:00.000000000+08:00','2026-12-23 10:00:00.000000000+08:00')`)
	rep3, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep3.LedgerComplete, "%v", rep3.LedgerMissing)
	g3 := byKey(ch1.ID)
	require.Equal(t, UpmonGroupStatusActive, g3["name:g-beta"].Status, "re-observed name-keyed group heals to active")
	require.Empty(t, g3["name:g-beta"].StatusReason)
	require.Equal(t, UpmonGroupStatusActive, g3["rid:42"].Status, "re-observed id-keyed group heals to active")
	require.Empty(t, g3["rid:42"].StatusReason)
	require.Equal(t, g1["name:g-beta"].ID, g3["name:g-beta"].ID, "heal keeps the same local id")
	require.Equal(t, g1["rid:42"].ID, g3["rid:42"].ID)
	require.True(t, g3["name:g-alpha"].Pinned, "pin still intact after all re-imports")
	require.Equal(t, UpmonPinnedSourceLocal, g3["name:g-alpha"].PinnedSource)

	// locally edited group: re-observation must NOT overwrite its local values
	localDesc := "operator description"
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET description=$2, local_modified_at=NOW() WHERE id=$1`, g3["name:g-beta"].ID, localDesc)
	require.NoError(t, err)
	f.exec(t, `UPDATE rate_snapshots SET description='upstream description change' WHERE id=2`)
	rep4, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep4.LedgerComplete)
	g4 := byKey(ch1.ID)
	require.Equal(t, localDesc, g4["name:g-beta"].Description, "local edit is never overwritten by a re-import")
	require.GreaterOrEqual(t, rep4.Counts["rate_snapshots"].Conflict, int64(1), "divergence is reported as conflict: %+v", rep4.Counts["rate_snapshots"])
}

func TestGC320J08(t *testing.T) {
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)

	// === 1. incremental import: only new source rows land, watermark advances ===
	upmonReset(t)
	rep1, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.True(t, rep1.LedgerComplete)
	batch1 := rep1.BatchID
	require.NotZero(t, batch1)
	chA, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)

	// append one balance sample, one cost sample, one rate change, one
	// announcement and one NEW rate snapshot row — the "new since last batch"
	// set. The rate row is the path that used to mis-flag still-present groups
	// as gone: an incremental key set is partial and must not drive a stale
	// judgement.
	f.exec(t, `INSERT INTO balance_snapshots VALUES (3,1,150.00,'2026-12-23 08:00:00.000000000+08:00')`)
	f.exec(t, `INSERT INTO cost_snapshots VALUES (3,1,8.00,'2026-12-23 08:05:00.000000000+08:00')`)
	f.exec(t, `INSERT INTO rate_snapshots VALUES (5,1,NULL,'g-delta','delta group',0.65,NULL,'2026-12-23 09:10:00.000000000+08:00','2026-12-23 09:10:00.000000000+08:00')`)
	f.exec(t, `INSERT INTO rate_change_logs VALUES (2,1,'g-beta',0.75,0.6,0.9,0.75,'2026-12-23 09:00:00.000000000+08:00')`)
	f.exec(t, `INSERT INTO upstream_announcements VALUES (2,1,'ann-2','Rate update','done','info','https://same-site.example/n/2',
		'2026-12-23 07:00:00.000000000+08:00','2026-12-23 07:00:00.000000000+08:00','2026-12-23 07:05:00.000000000+08:00',
		'2026-12-23 07:05:00.000000000+08:00','2026-12-23 07:05:00.000000000+08:00')`)

	incOpts := upmonImportOptions(t, f, true)
	incOpts.Incremental = true
	rep2, err := repo.ImportUpstreamOps(ctx, incOpts)
	require.NoError(t, err)
	require.True(t, rep2.LedgerComplete, "incremental ledger must reconcile: %v", rep2.LedgerMissing)
	require.Equal(t, batch1, rep2.PreviousBatchID, "incremental batch links to its predecessor")
	require.NotEqual(t, batch1, rep2.BatchID)

	// exactly the new rows were written; the old ones were skipped, not re-imported
	require.EqualValues(t, 1, rep2.Counts["balance_snapshots"].Inserted, "only the new balance sample: %+v", rep2.Counts["balance_snapshots"])
	require.EqualValues(t, 1, rep2.Counts["cost_snapshots"].Inserted)
	require.EqualValues(t, 1, rep2.Counts["rate_snapshots"].Inserted, "only the new rate row: %+v", rep2.Counts["rate_snapshots"])
	require.EqualValues(t, 1, rep2.Counts["rate_change_logs"].Inserted)
	require.EqualValues(t, 1, rep2.Counts["upstream_announcements"].Inserted)

	// the incremental run wrote only the new rate row; the groups already in
	// the source stay active (no stale judgement from a partial key set) and
	// the newly observed group appears.
	incGroups, err := repo.ListGroupsByChannel(ctx, chA.ID)
	require.NoError(t, err)
	incByKey := map[string]UpmonGroup{}
	for _, g := range incGroups {
		incByKey[g.StableKey] = g
		require.Equal(t, UpmonGroupStatusActive, g.Status, "incremental must not flag %s as stale: %q", g.StableKey, g.StatusReason)
		require.Empty(t, g.StatusReason)
	}
	require.Len(t, incByKey, 4, "3 original groups + g-delta")
	require.Contains(t, incByKey, "name:g-alpha")
	require.Contains(t, incByKey, "name:g-beta")
	require.Contains(t, incByKey, "rid:42")
	require.Contains(t, incByKey, "name:g-delta")
	require.EqualValues(t, 5, upmonCount(t, "upmon_groups"), "4 groups in channel 1 plus channel 3's same-name group; no duplicates")
	require.Equal(t, int64(5), rep2.Watermark["rate_snapshots"])
	var balCount, costCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_samples WHERE source_table='balance_snapshots'`).Scan(&balCount))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_samples WHERE source_table='cost_snapshots'`).Scan(&costCount))
	require.Equal(t, 3, balCount, "old balance samples must not be duplicated")
	require.Equal(t, 3, costCount)

	// watermark advanced to the new maximum source rowid per table
	require.Equal(t, int64(3), rep2.Watermark["balance_snapshots"])
	require.Equal(t, int64(3), rep2.Watermark["cost_snapshots"])
	require.Equal(t, int64(2), rep2.Watermark["rate_change_logs"])
	require.Equal(t, int64(2), rep2.Watermark["upstream_announcements"])

	// the new business day appears; the closed day is upgraded to complete
	days, err := repo.ListDailyByChannel(ctx, chA.ID, "2026-12-01", "2026-12-31", "Asia/Shanghai")
	require.NoError(t, err)
	require.Len(t, days, 2, "two business days after the incremental import")
	require.Equal(t, "2026-12-22", days[0].BusinessDay)
	require.Equal(t, UpmonDailyCompletenessComplete, days[0].Completeness, "a day before the last data day is complete")
	require.True(t, days[0].FinalValue.Equal(*decPtr(t, "7.5")))
	require.Equal(t, "2026-12-23", days[1].BusinessDay)
	require.Equal(t, UpmonDailyCompletenessPartial, days[1].Completeness, "the last data day stays partial")
	require.True(t, days[1].FinalValue.Equal(*decPtr(t, "8")))
	require.True(t, days[1].ClosingBalance.Equal(*decPtr(t, "150")))

	// new events carry their own dedup keys; the old ones were not re-emitted
	var evCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_events WHERE event_type='rate_changed'`).Scan(&evCount))
	require.Equal(t, 2, evCount)
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_events WHERE event_type='announcement'`).Scan(&evCount))
	require.Equal(t, 2, evCount)

	// both batches are recorded, the older one untouched
	var b1Status, b2Status string
	var b2Prev *int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status FROM upmon_import_batches WHERE id=$1`, batch1).Scan(&b1Status))
	require.Equal(t, "completed", b1Status)
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status, previous_batch_id FROM upmon_import_batches WHERE id=$1`, rep2.BatchID).Scan(&b2Status, &b2Prev))
	require.Equal(t, "completed", b2Status)
	require.NotNil(t, b2Prev)
	require.Equal(t, batch1, *b2Prev)

	// === 2. a local edit is protected: source change becomes a conflict ===
	upmonReset(t)
	f2 := newUpstreamOpsFixture(t)
	rep3, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f2, true))
	require.NoError(t, err)
	require.True(t, rep3.LedgerComplete)
	ch2, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "2")
	require.NoError(t, err)
	localName := "Bob Local Edit"
	patched, err := repo.UpdateChannel(ctx, ch2.ID, ch2.Revision, UpmonChannelPatch{Name: &localName})
	require.NoError(t, err)
	require.NotNil(t, patched.LocalModifiedAt, "an operator edit stamps local_modified_at")

	f2.exec(t, `UPDATE channels SET name='Apex-2-renamed-upstream', updated_at='2026-12-24 00:00:00.000000000+08:00' WHERE id=2`)
	rep4, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f2, true))
	require.NoError(t, err)
	require.True(t, rep4.LedgerComplete)
	require.GreaterOrEqual(t, rep4.Counts["channels"].Conflict+rep4.Counts["channels"].Updated, int64(0))
	require.EqualValues(t, 1, rep4.Counts["channels"].Conflict, "the locally edited channel is a conflict, not an overwrite")
	require.NotEmpty(t, rep4.Conflicts)
	var conflictFields []string
	for _, c := range rep4.Conflicts {
		if c.SourceTable == "channels" && c.SourceID == "2" {
			conflictFields = append(conflictFields, c.Field)
			require.Contains(t, c.Detail, "Apex-2-renamed-upstream")
		}
	}
	require.Contains(t, conflictFields, "name", "conflict must name the changed field")
	afterEdit, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "2")
	require.NoError(t, err)
	require.Equal(t, localName, afterEdit.Name, "the local edit wins; the importer never overwrites it")
	require.Equal(t, ch2.ID, afterEdit.ID, "conflict keeps the same local id")

	// === 3. an interrupted apply resumes without duplicating rows ===
	upmonReset(t)
	f3 := newUpstreamOpsFixture(t)
	enc := upmonNewEncryptor(t)
	failOpts := upmonImportOptions(t, f3, true)
	failOpts.Encryptor = enc
	failOpts.failAfterRows = 2
	repFail, err := repo.ImportUpstreamOps(ctx, failOpts)
	require.Error(t, err, "the injected interruption must fail the run")
	require.NotNil(t, repFail)

	var failStatus, failErrText string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT status, error_text FROM upmon_import_batches WHERE id=$1`, repFail.BatchID).Scan(&failStatus, &failErrText))
	require.Equal(t, "failed", failStatus)
	require.NotEmpty(t, failErrText)

	var partialChans int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_channels`).Scan(&partialChans))
	require.Greater(t, partialChans, 0, "the failed run wrote some rows before the interruption")
	require.Less(t, partialChans, 3, "and stopped before finishing")

	resumeOpts := upmonImportOptions(t, f3, true)
	resumeOpts.Encryptor = enc
	repResume, err := repo.ImportUpstreamOps(ctx, resumeOpts)
	require.NoError(t, err, "the retry must complete")
	require.True(t, repResume.LedgerComplete, "resumed ledger must reconcile: %v", repResume.LedgerMissing)
	require.Equal(t, repFail.BatchID, repResume.PreviousBatchID, "resume chains off the failed batch")

	var statuses []string
	rows, err := integrationDB.QueryContext(ctx, `SELECT status FROM upmon_import_batches ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		statuses = append(statuses, s)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"failed", "completed"}, statuses)

	// final state equals a single clean import: no duplicate channels/samples
	require.EqualValues(t, 3, upmonCount(t, "upmon_channels"))
	require.EqualValues(t, 4, upmonCount(t, "upmon_samples"))
	require.EqualValues(t, 1, upmonCount(t, "upmon_daily"))
	require.EqualValues(t, 2, upmonCount(t, "upmon_events"))
	require.EqualValues(t, 4, upmonCount(t, "upmon_groups"))
	require.EqualValues(t, 3, upmonCount(t, "upmon_credentials"))

	// the resumed channel keeps the id assigned by the failed run (no re-issue)
	chA2, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	credA2, err := repo.GetChannelCredential(ctx, chA2.ID)
	require.NoError(t, err)
	require.Equal(t, "wrapped", credA2.State, "the interrupted run's credential survives the resume")
	require.NotEmpty(t, credA2.CipherText)

	// === 4. a retry after a local edit does not overwrite the new edit ===
	localName2 := "Carol Local Edit"
	patched2, err := repo.UpdateChannel(ctx, chA2.ID, chA2.Revision, UpmonChannelPatch{Name: &localName2})
	require.NoError(t, err)
	require.NotNil(t, patched2.LocalModifiedAt)

	f3.exec(t, `UPDATE channels SET name='77code-renamed-upstream' WHERE id=3`)
	repRetry, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f3, true))
	require.NoError(t, err)
	require.True(t, repRetry.LedgerComplete)
	afterRetry, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	require.Equal(t, localName2, afterRetry.Name, "a retry must not clobber the operator's newer edit")
	require.EqualValues(t, 1, repRetry.Counts["channels"].Conflict)
}

func TestGC320J08ImportCredentialOwnership(t *testing.T) {
	ctx := context.Background()
	upmonReset(t)
	fixture := newUpstreamOpsFixture(t)
	opts := upmonImportOptions(t, fixture, true)
	repo := upmonRepo(t)
	_, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	channel, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)

	// A non-login edit owns that channel's configuration but does not claim
	// the previously imported credential. A later full reconciliation can
	// still bring in a changed source credential.
	name := "edited title"
	_, err = repo.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{Name: &name})
	require.NoError(t, err)
	newSource := sourceCipher(t, upmonTestSourceSecret, "regression fixture source replacement")
	fixture.exec(t, "UPDATE channels SET password_cipher=? WHERE id=1", newSource)
	incremental := opts
	incremental.Incremental = true
	_, err = repo.ImportUpstreamOps(ctx, incremental)
	require.NoError(t, err)
	beforeFull, err := repo.GetChannelCredential(ctx, channel.ID)
	require.NoError(t, err)
	require.True(t, beforeFull.SourceCipherSHA256 != sha256String(newSource), "incremental applies only appended rows")
	report, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.True(t, report.LedgerComplete)
	current, err := repo.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, name, current.Name)
	cred, err := repo.GetChannelCredential(ctx, channel.ID)
	require.NoError(t, err)
	require.True(t, cred.SourceCipherSHA256 == sha256String(newSource), "the imported credential should track the changed source")
	require.EqualValues(t, 1, report.Counts[upmonSrcChannelCreds].Updated)

	// An admin replacement owns the credential even when the next upstream
	// snapshot has a different cipher and login mode.
	admin := NewUpMonAdminOpsAdapter(repo, opts.Encryptor)
	_, err = admin.StoreCredential(ctx, channel.ID, "password", "regression fixture admin replacement")
	require.NoError(t, err)
	before, err := repo.GetChannelCredential(ctx, channel.ID)
	require.NoError(t, err)
	fixture.exec(t, "UPDATE channels SET credential_mode='token', password_cipher=? WHERE id=1", sourceCipher(t, upmonTestSourceSecret, "regression fixture token"))
	report, err = repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.True(t, report.LedgerComplete)
	current, err = repo.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, name, current.Name)
	require.Equal(t, "password", current.CredentialMode)
	require.True(t, current.CredentialRef == before.Ref, "the channel should still point to the admin credential")
	after, err := repo.GetChannelCredential(ctx, channel.ID)
	require.NoError(t, err)
	require.True(t, before.CipherText == after.CipherText && before.UpdatedAt.Equal(after.UpdatedAt), "the admin credential should survive unchanged")
	require.EqualValues(t, 1, report.Counts[upmonSrcChannelCreds].Conflict)
}

type upmonBlockingEncryptor struct {
	SecretCipher
	entered chan struct{}
	release chan struct{}
}

func (e upmonBlockingEncryptor) Encrypt(value string) (string, error) {
	close(e.entered)
	<-e.release
	return e.SecretCipher.Encrypt(value)
}

func TestGC320J08ImportConcurrentRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	upmonReset(t)
	fixture := newUpstreamOpsFixture(t)
	opts := upmonImportOptions(t, fixture, true)
	repo := upmonRepo(t)
	blocked := opts
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	blocked.Encryptor = upmonBlockingEncryptor{opts.Encryptor, entered, release}
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	type result struct {
		report *UpstreamOpsImportReport
		err    error
	}
	first := make(chan result, 1)
	go func() {
		report, err := repo.ImportUpstreamOps(firstCtx, blocked)
		first <- result{report, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first apply never entered the credential write")
	}
	second := make(chan result, 1)
	go func() {
		report, err := repo.ImportUpstreamOps(ctx, opts)
		second <- result{report, err}
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := integrationDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objsubid=1
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
			AND (classid::bigint << 32 | objid::bigint) = hashtextextended($1, 0))`, upmonImportLockName).Scan(&waiting)
		return err == nil && waiting
	}, 2*time.Second, 20*time.Millisecond, "the retry should wait for the active apply's session lock")
	cancelFirst()
	unblock()
	select {
	case failed := <-first:
		require.ErrorIs(t, failed.err, context.Canceled)
		require.NotNil(t, failed.report)
		var status string
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT status FROM upmon_import_batches WHERE id=$1", failed.report.BatchID).Scan(&status))
		require.Equal(t, "failed", status)
		select {
		case resumed := <-second:
			require.NoError(t, resumed.err)
			require.True(t, resumed.report.LedgerComplete)
			require.Equal(t, failed.report.BatchID, resumed.report.PreviousBatchID)
		case <-ctx.Done():
			t.Fatal("retry did not finish")
		}
	case <-ctx.Done():
		t.Fatal("cancelled apply did not finish")
	}
}

func TestGC320J08ImportLostConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	upmonReset(t)
	fixture := newUpstreamOpsFixture(t)
	opts := upmonImportOptions(t, fixture, true)
	repo := upmonRepo(t)
	// Obtain the PID from our own single-session pool before acquiring the
	// import lock. Never terminate a different test's advisory-lock holder.
	owned, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	defer owned.Close()
	owned.SetMaxOpenConns(1)
	var pid int
	require.NoError(t, owned.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	blocked := opts
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	blocked.Encryptor = upmonBlockingEncryptor{opts.Encryptor, entered, release}
	type result struct {
		report *UpstreamOpsImportReport
		err    error
	}
	first := make(chan result, 1)
	go func() {
		report, err := NewUpstreamMonitorRepository(owned).ImportUpstreamOps(ctx, blocked)
		first <- result{report, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the apply never entered the credential write")
	}
	var terminated bool
	var applyingID int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT id FROM upmon_import_batches WHERE status='applying'").Scan(&applyingID))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT pg_terminate_backend(pid, 3000) FROM pg_locks
		WHERE pid=$1 AND locktype='advisory' AND granted AND objsubid=1
		  AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
		  AND (classid::bigint << 32 | objid::bigint) = hashtextextended($2, 0)`, pid, upmonImportLockName).Scan(&terminated))
	require.True(t, terminated)
	resumed, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, applyingID, resumed.PreviousBatchID)
	require.True(t, resumed.LedgerComplete)
	unblock()
	select {
	case failed := <-first:
		require.Error(t, failed.err)
		require.NotNil(t, failed.report)
		require.Equal(t, applyingID, failed.report.BatchID)
	case <-ctx.Done():
		t.Fatal("the original apply did not return after losing its database connection")
	}
	var status string
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT status FROM upmon_import_batches WHERE id=$1", applyingID).Scan(&status))
	require.Equal(t, "failed", status)
	require.EqualValues(t, 3, upmonCount(t, "upmon_credentials"))
}

func TestGC320J08ImportFinalizationFailure(t *testing.T) {
	ctx := context.Background()
	upmonReset(t)
	fixture := newUpstreamOpsFixture(t)
	opts := upmonImportOptions(t, fixture, true)
	repo := upmonRepo(t)
	_, err := integrationDB.Exec(`CREATE FUNCTION gc320_j08_reject_finalize() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.status='completed' THEN RAISE EXCEPTION 'j08 fixture rejected finalization'; END IF;
		RETURN NEW; END $$;
		CREATE TRIGGER gc320_j08_reject_finalize BEFORE UPDATE ON upmon_import_batches
		FOR EACH ROW EXECUTE FUNCTION gc320_j08_reject_finalize();`)
	require.NoError(t, err)
	clear := func() {
		_, err := integrationDB.Exec(`DROP TRIGGER IF EXISTS gc320_j08_reject_finalize ON upmon_import_batches;
			DROP FUNCTION IF EXISTS gc320_j08_reject_finalize();`)
		require.NoError(t, err)
	}
	t.Cleanup(clear)
	failed, err := repo.ImportUpstreamOps(ctx, opts)
	require.ErrorContains(t, err, "j08 fixture rejected finalization")
	require.NotNil(t, failed)
	require.True(t, failed.LedgerComplete)
	clear()
	resumed, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, failed.BatchID, resumed.PreviousBatchID)
	require.Equal(t, failed.Watermark, resumed.Watermark)
	require.True(t, resumed.LedgerComplete)
}

type upmonFailEncryptor struct{ SecretCipher }

func (e upmonFailEncryptor) Encrypt(value string) (string, error) {
	return "", fmt.Errorf("fixture encryptor exposes its input: %s", value)
}

func TestGC320J08ImportAtomicConnectionConfig(t *testing.T) {
	ctx := context.Background()
	upmonReset(t)
	fixture := newUpstreamOpsFixture(t)
	opts := upmonImportOptions(t, fixture, true)
	repo := upmonRepo(t)
	_, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	before, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	beforeCred, err := repo.GetChannelCredential(ctx, before.ID)
	require.NoError(t, err)
	const sourceReplacement = "regression fixture new password"
	fixture.exec(t, "UPDATE channels SET site_url=?, password_cipher=? WHERE id=1", "https://replacement.example", sourceCipher(t, upmonTestSourceSecret, sourceReplacement))
	failedOpts := opts
	failedOpts.Encryptor = upmonFailEncryptor{opts.Encryptor}
	failed, err := repo.ImportUpstreamOps(ctx, failedOpts)
	require.ErrorContains(t, err, "host credential encryption failed")
	require.False(t, strings.Contains(err.Error(), sourceReplacement), "error omits the credentials supplied to the encryptor")
	require.NotNil(t, failed)
	var errorText, report string
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT error_text, report::text FROM upmon_import_batches WHERE id=$1", failed.BatchID).Scan(&errorText, &report))
	require.Equal(t, "apply interrupted", errorText)
	require.False(t, strings.Contains(report, sourceReplacement), "stored report omits credential data")
	current, err := repo.GetChannel(ctx, before.ID)
	require.NoError(t, err)
	require.Equal(t, before.SiteURL, current.SiteURL)
	require.Equal(t, before.Revision, current.Revision)
	currentCred, err := repo.GetChannelCredential(ctx, before.ID)
	require.NoError(t, err)
	require.True(t, beforeCred.CipherText == currentCred.CipherText, "rollback leaves the old connection configuration and credential together")
	resumed, err := repo.ImportUpstreamOps(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, failed.BatchID, resumed.PreviousBatchID)
}
