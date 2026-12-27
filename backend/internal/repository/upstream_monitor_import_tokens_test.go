//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	upmonRestoredSub2Token   = `{"access_token":"fixture-sub2-access","refresh_token":"fixture-sub2-refresh"}`
	upmonRestoredNewAPIToken = `{"access_token":"fixture-newapi-access","user_id":"73"}`
)

func upmonTokenRestoreFixture(t *testing.T) (*UpstreamMonitorRepository, *upmonFixture, UpstreamOpsTokenRestoreOptions) {
	t.Helper()
	upmonReset(t)
	fixture := newUpstreamOpsFixture(t)
	fixture.exec(t, "UPDATE channels SET password_cipher=? WHERE id=2", sourceCipher(t, upmonTestSourceSecret, upmonRestoredSub2Token))
	fixture.exec(t, "UPDATE channels SET credential_mode='token', password_cipher=? WHERE id=3", sourceCipher(t, upmonTestSourceSecret, upmonRestoredNewAPIToken))
	fixture.exec(t, "INSERT INTO auth_sessions (channel_id,access_token_cipher) VALUES (3,?)",
		sourceCipher(t, upmonTestSourceSecret, `{"access_token":"fixture-do-not-use-session"}`))
	repo := upmonRepo(t)
	opts := upmonImportOptions(t, fixture, true)
	report, err := repo.ImportUpstreamOps(context.Background(), opts)
	require.NoError(t, err)
	require.EqualValues(t, 2, report.Counts[upmonSrcChannelCreds].NeedsReauth)
	return repo, fixture, UpstreamOpsTokenRestoreOptions{
		SourcePath: fixture.Path, SourceBatchID: report.BatchID, SourceChannelIDs: []int64{3, 2},
		SourceAppSecret: opts.SourceAppSecret, Encryptor: opts.Encryptor,
	}
}

func TestGC320UpmonTokenRestore(t *testing.T) {
	ctx := context.Background()
	repo, fixture, opts := upmonTokenRestoreFixture(t)
	before := upmonSnapshotTake(t)
	sourceHash := fileSHA256(t, fixture.Path)
	for _, dry := range []UpstreamOpsTokenRestoreOptions{opts, {SourcePath: fixture.Path, SourceBatchID: opts.SourceBatchID,
		SourceChannelIDs: opts.SourceChannelIDs, SourceAppSecret: "invalid-fixture-key"}} {
		report, err := repo.RestoreUpstreamOpsTokens(ctx, dry)
		require.Equal(t, "dry_run", report.Mode)
		require.EqualValues(t, 2, report.Channels[0].SourceChannelID)
		require.EqualValues(t, 3, report.Channels[1].SourceChannelID)
		if dry.SourceAppSecret == upmonTestSourceSecret {
			require.NoError(t, err)
			require.Equal(t, "ready", report.Channels[0].Status)
			require.Equal(t, "ready", report.Channels[1].Status)
		} else {
			require.Error(t, err)
			require.Equal(t, "blocked", report.Channels[0].Status)
			require.Equal(t, "configured source token could not be decrypted", report.Channels[0].Reason)
		}
		upmonSnapshotEqual(t, before, upmonSnapshotTake(t), "dry-run must be read-only")
	}

	opts.Apply = true
	report, err := repo.RestoreUpstreamOpsTokens(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, "apply", report.Mode)
	require.Equal(t, "restored", report.Channels[0].Status)
	require.Equal(t, "restored", report.Channels[1].Status)
	require.Equal(t, sourceHash, fileSHA256(t, fixture.Path))
	require.Equal(t, before.Rows["upmon_refresh_leases"], upmonCount(t, "upmon_refresh_leases"))
	require.Equal(t, before.Rows["upmon_import_batches"], upmonCount(t, "upmon_import_batches"))
	require.Equal(t, before.Rows["upmon_import_map"], upmonCount(t, "upmon_import_map"))

	for i, payload := range []string{upmonRestoredSub2Token, upmonRestoredNewAPIToken} {
		item := report.Channels[i]
		ch, err := repo.GetChannel(ctx, item.TargetChannelID)
		require.NoError(t, err)
		require.EqualValues(t, 2, ch.Revision)
		require.NotNil(t, ch.LocalModifiedAt)
		cred, err := repo.GetChannelCredential(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, "wrapped", cred.State)
		require.Equal(t, ch.CredentialRef, cred.Ref)
		sourceCipherText := fixture.queryString(t, "SELECT password_cipher FROM channels WHERE id=?", item.SourceChannelID)
		require.True(t, cred.CipherText != payload && cred.CipherText != sourceCipherText)
		require.Equal(t, sha256String(sourceCipherText), cred.SourceCipherSHA256)
		plain, err := opts.Encryptor.Decrypt(cred.CipherText)
		require.NoError(t, err)
		require.True(t, plain == payload, "host ciphertext unwraps to the configured token")
	}
	encoded, err := json.Marshal(report)
	require.NoError(t, err)
	for _, marker := range []string{"fixture-sub2", "fixture-newapi", "fixture-do-not-use", "same-site.example", "bob", "carol"} {
		require.NotContains(t, string(encoded), marker)
	}

	before = upmonSnapshotTake(t)
	report, err = repo.RestoreUpstreamOpsTokens(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, "already_restored", report.Channels[0].Status)
	require.Equal(t, "already_restored", report.Channels[1].Status)
	upmonSnapshotEqual(t, before, upmonSnapshotTake(t), "retry must preserve wrapped credentials")

	// A later source update still cannot replace the recovered credential.
	fixture.exec(t, "UPDATE channels SET password_cipher='' WHERE id=2")
	_, err = repo.ImportUpstreamOps(ctx, upmonImportOptions(t, fixture, true))
	require.NoError(t, err)
	cred, err := repo.GetChannelCredential(ctx, report.Channels[0].TargetChannelID)
	require.NoError(t, err)
	require.Equal(t, "wrapped", cred.State)
}

func TestGC320UpmonTokenRestoreGuards(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		reason string
		change func(t *testing.T, fixture *upmonFixture, repo *UpstreamMonitorRepository, opts *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel)
	}{
		{name: "original snapshot", reason: "SQLite fingerprint differs", change: func(t *testing.T, fixture *upmonFixture, _ *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, _ *UpmonChannel) {
			fixture.exec(t, "UPDATE channels SET name='edited snapshot' WHERE id=3")
		}},
		{name: "SQLite sidecar", reason: "source must be a standalone SQLite snapshot", change: func(t *testing.T, fixture *upmonFixture, _ *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, _ *UpmonChannel) {
			require.NoError(t, os.WriteFile(fixture.Path+"-wal", []byte("fixture sidecar"), 0o600))
		}},
		{name: "wrong mapping", reason: "original channel and credential mappings do not match", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, opts *UpstreamOpsTokenRestoreOptions, _ *UpmonChannel) {
			_, err := repo.db.ExecContext(ctx, "UPDATE upmon_import_map SET target_id='99' WHERE batch_id=$1 AND source_table='channel_credentials' AND source_rowid=3", opts.SourceBatchID)
			require.NoError(t, err)
		}},
		{name: "host change", reason: "target channel identity or original fingerprint has changed", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			_, err := repo.db.ExecContext(ctx, "UPDATE upmon_channels SET site_url='https://changed-fixture.example' WHERE id=$1", channel.ID)
			require.NoError(t, err)
		}},
		{name: "username change", reason: "target channel identity or original fingerprint has changed", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			_, err := repo.db.ExecContext(ctx, "UPDATE upmon_channels SET username='changed-user' WHERE id=$1", channel.ID)
			require.NoError(t, err)
		}},
		{name: "source credential hash change", reason: "target credential mode or original fingerprint has changed", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			_, err := repo.db.ExecContext(ctx, "UPDATE upmon_credentials SET source_cipher_sha256='other' WHERE channel_id=$1", channel.ID)
			require.NoError(t, err)
		}},
		{name: "local channel edit", reason: "target channel has a local edit", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			notes := "operator note fixture"
			_, err := repo.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{Notes: &notes})
			require.NoError(t, err)
		}},
		{name: "local replacement", reason: "target credential mode or original fingerprint has changed", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, opts *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			_, err := NewUpMonAdminOpsAdapter(repo, opts.Encryptor).StoreCredential(ctx, channel.ID, "token", "fixture-admin-token")
			require.NoError(t, err)
		}},
		{name: "different target state", reason: "target credential is no longer an empty needs_reauth placeholder", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			_, err := repo.db.ExecContext(ctx, "UPDATE upmon_credentials SET state='missing' WHERE channel_id=$1", channel.ID)
			require.NoError(t, err)
		}},
		{name: "active refresh lease", reason: "target channel has an active refresh lease", change: func(t *testing.T, _ *upmonFixture, repo *UpstreamMonitorRepository, _ *UpstreamOpsTokenRestoreOptions, channel *UpmonChannel) {
			_, acquired, err := repo.AcquireRefreshLease(ctx, channel.ID, "fixture-refresh-owner", time.Hour)
			require.NoError(t, err)
			require.True(t, acquired)
		}},
		{name: "password and cached login session", reason: "source channel has no supported configured token", change: func(t *testing.T, _ *upmonFixture, _ *UpstreamMonitorRepository, opts *UpstreamOpsTokenRestoreOptions, _ *UpmonChannel) {
			opts.SourceChannelIDs = []int64{1, 2}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, fixture, opts := upmonTokenRestoreFixture(t)
			channel, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "3")
			require.NoError(t, err)
			tc.change(t, fixture, repo, &opts, channel)
			opts.Apply = true
			before := upmonSnapshotTake(t)
			report, err := repo.RestoreUpstreamOpsTokens(ctx, opts)
			require.Error(t, err)
			if report == nil {
				require.ErrorContains(t, err, tc.reason)
			} else {
				reasons := []string{}
				for _, item := range report.Channels {
					require.NotEqual(t, "restored", item.Status)
					reasons = append(reasons, item.Reason)
				}
				require.Contains(t, reasons, tc.reason)
			}
			upmonSnapshotEqual(t, before, upmonSnapshotTake(t), "validation failure rolls back all mutations")
		})
	}
}

func TestGC320UpmonTokenRestoreRollsBackCredentialWrite(t *testing.T) {
	ctx := context.Background()
	repo, _, opts := upmonTokenRestoreFixture(t)
	before := upmonSnapshotTake(t)
	opts.Apply = true
	// This fixture encryptor accepts Sub2API and fails NewAPI, after one update.
	opts.Encryptor = upmonTokenRestoreFailingEncryptor{opts.Encryptor}
	report, err := repo.RestoreUpstreamOpsTokens(ctx, opts)
	require.ErrorContains(t, err, "store credential through application failed")
	require.NotContains(t, err.Error(), "fixture-newapi-access")
	require.Equal(t, "ready", report.Channels[0].Status)
	upmonSnapshotEqual(t, before, upmonSnapshotTake(t), "an encryption failure rolls back the full selection")
}

func TestGC320UpmonTokenRestoreFencesConcurrentRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	repo, _, opts := upmonTokenRestoreFixture(t)
	channel, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "2")
	require.NoError(t, err)

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	defer resume()
	opts.Apply = true
	opts.SourceChannelIDs = []int64{2}
	opts.Encryptor = upmonBlockingEncryptor{SecretCipher: opts.Encryptor, entered: entered, release: release}
	restored := make(chan error, 1)
	go func() {
		_, err := repo.RestoreUpstreamOpsTokens(ctx, opts)
		restored <- err
	}()
	select {
	case <-entered:
	case err := <-restored:
		t.Fatalf("restore completed before encryption started: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	type leaseResult struct {
		acquired bool
		err      error
	}
	leased := make(chan leaseResult, 1)
	go func() {
		_, acquired, err := repo.AcquireRefreshLease(ctx, channel.ID, "fixture-concurrent-refresh", time.Hour)
		leased <- leaseResult{acquired: acquired, err: err}
	}()
	select {
	case result := <-leased:
		t.Fatalf("refresh lease returned before the credential transaction committed: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	resume()
	require.NoError(t, <-restored)
	result := <-leased
	require.NoError(t, result.err)
	require.True(t, result.acquired)
	cred, err := repo.GetChannelCredential(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, "wrapped", cred.State)
}

type upmonTokenRestoreFailingEncryptor struct{ SecretCipher }

func (e upmonTokenRestoreFailingEncryptor) Encrypt(plaintext string) (string, error) {
	if strings.Contains(plaintext, "fixture-newapi-access") {
		return upmonFailEncryptor{e.SecretCipher}.Encrypt(plaintext)
	}
	return e.SecretCipher.Encrypt(plaintext)
}
