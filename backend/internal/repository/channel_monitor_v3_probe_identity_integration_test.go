//go:build integration

package repository

import (
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestChannelMonitorV3EnsureProbeKeyConcurrentFirstBoot reproduces the 0.3.14
// production incident: many group runners calling EnsureProbeKey at first boot
// concurrently must converge on a single active system admin identity instead
// of chaining "disable previous -> create another" per goroutine.
func TestChannelMonitorV3EnsureProbeKeyConcurrentFirstBoot(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	repo := NewChannelMonitorV3Repository(db)

	const groups = 8
	groupIDs := make([]int64, 0, groups)
	for i := range groups {
		var id int64
		require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO groups (name, platform) VALUES ($1, 'openai') RETURNING id`,
			fmt.Sprintf("monitor-concurrent-%d", i)).Scan(&id))
		groupIDs = append(groupIDs, id)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan service.ChannelMonitorV3ProbeCredential, groups)
	errs := make(chan error, groups)
	for _, groupID := range groupIDs {
		wg.Add(1)
		go func(groupID int64) {
			defer wg.Done()
			<-start
			credential, err := repo.EnsureProbeKey(ctx, groupID)
			if err != nil {
				errs <- err
				return
			}
			results <- credential
		}(groupID)
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	credentials := make([]service.ChannelMonitorV3ProbeCredential, 0, groups)
	for credential := range results {
		credentials = append(credentials, credential)
	}
	require.Len(t, credentials, groups)

	userIDs := map[int64]struct{}{}
	keyIDs := map[int64]struct{}{}
	for _, credential := range credentials {
		userIDs[credential.UserID] = struct{}{}
		keyIDs[credential.KeyID] = struct{}{}
		require.NotEmpty(t, credential.Key)
	}
	require.Len(t, userIDs, 1, "every group must share one probe identity")
	require.Len(t, keyIDs, groups, "each group must own a distinct key")

	var activeUsers, totalUsers, probeKeys, activeKeys, linkedUser int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE signup_source = 'channel_monitor_v3' AND status = 'active'`).Scan(&activeUsers))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE signup_source = 'channel_monitor_v3'`).Scan(&totalUsers))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_monitor_v3_probe_keys`).Scan(&probeKeys))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM channel_monitor_v3_probe_keys p JOIN api_keys k ON k.id = p.api_key_id WHERE k.status = 'active'`).Scan(&activeKeys))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT user_id FROM channel_monitor_v3_probe_identity WHERE id = 1`).Scan(&linkedUser))
	require.EqualValues(t, 1, activeUsers, "exactly one active channel_monitor_v3 probe user")
	require.EqualValues(t, 1, totalUsers, "concurrent first boot must not leave orphan probe users")
	require.EqualValues(t, groups, probeKeys)
	require.EqualValues(t, groups, activeKeys)
	require.EqualValues(t, 1, linkedUser)
}

// TestChannelMonitorV3EnsureProbeKeyWaitsForConcurrentBoot pins the lock
// handoff deterministically: while one transaction still holds the singleton
// identity row and is about to publish a freshly created valid user, every
// waiter that already started its EnsureProbeKey transaction must adopt that
// user instead of seeing a stale NULL join result and creating a replacement.
func TestChannelMonitorV3EnsureProbeKeyWaitsForConcurrentBoot(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	repo := NewChannelMonitorV3Repository(db)

	var groupID int64
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO groups (name, platform) VALUES ('monitor-waiter', 'openai') RETURNING id`).Scan(&groupID))

	const waiters = 6
	blocker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	var lockedUser sql.NullInt64
	require.NoError(t, blocker.QueryRowContext(ctx,
		`SELECT user_id FROM channel_monitor_v3_probe_identity WHERE id = 1 FOR UPDATE`).Scan(&lockedUser))
	require.False(t, lockedUser.Valid)

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan service.ChannelMonitorV3ProbeCredential, waiters)
	errs := make(chan error, waiters)
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			credential, err := repo.EnsureProbeKey(ctx, groupID)
			if err != nil {
				errs <- err
				return
			}
			results <- credential
		}()
	}
	close(start)

	// Wait until every waiter is queued on the identity row lock held by blocker.
	require.Eventually(t, func() bool {
		var queued int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&queued); err != nil {
			return false
		}
		return queued == waiters
	}, 15*time.Second, 25*time.Millisecond, "all EnsureProbeKey callers should block on the identity row lock")

	// The holder finishes a valid first boot and commits; waiters wake up.
	var creatorID int64
	require.NoError(t, blocker.QueryRowContext(ctx, `INSERT INTO users
		(email, username, password_hash, role, balance_notify_enabled, signup_source, concurrency)
		VALUES ('probe-blocker@channel-monitor-v3.invalid', 'Channel Monitor V3', '!', 'admin', false, 'channel_monitor_v3', 0)
		RETURNING id`).Scan(&creatorID))
	_, err = blocker.ExecContext(ctx, `UPDATE channel_monitor_v3_probe_identity SET user_id = $1 WHERE id = 1`, creatorID)
	require.NoError(t, err)
	require.NoError(t, blocker.Commit())

	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	credentials := make([]service.ChannelMonitorV3ProbeCredential, 0, waiters)
	for credential := range results {
		credentials = append(credentials, credential)
	}
	require.Len(t, credentials, waiters)
	for _, credential := range credentials {
		require.Equal(t, creatorID, credential.UserID, "waiters must adopt the user committed by the lock holder")
	}

	var activeUsers, totalUsers, probeKeys, linkedUser int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE signup_source = 'channel_monitor_v3' AND status = 'active'`).Scan(&activeUsers))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE signup_source = 'channel_monitor_v3'`).Scan(&totalUsers))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_monitor_v3_probe_keys`).Scan(&probeKeys))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT user_id FROM channel_monitor_v3_probe_identity WHERE id = 1`).Scan(&linkedUser))
	require.EqualValues(t, 1, activeUsers)
	require.EqualValues(t, 1, totalUsers, "waiters must not disable the committed identity and create new users")
	require.EqualValues(t, 1, probeKeys)
	require.Equal(t, creatorID, linkedUser)
}

// TestChannelMonitorV3EnsureProbeKeyReusesExistingIdentityAndKeys covers the
// "concurrent saves do not duplicate" contract on a warm system: repeated and
// concurrent EnsureProbeKey calls for the same and other groups keep the
// existing user and its already-issued key untouched.
func TestChannelMonitorV3EnsureProbeKeyReusesExistingIdentityAndKeys(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	repo := NewChannelMonitorV3Repository(db)

	var firstGroup, secondGroup int64
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO groups (name, platform) VALUES ('monitor-warm-a', 'openai') RETURNING id`).Scan(&firstGroup))
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO groups (name, platform) VALUES ('monitor-warm-b', 'openai') RETURNING id`).Scan(&secondGroup))

	initial, err := repo.EnsureProbeKey(ctx, firstGroup)
	require.NoError(t, err)

	const waiters = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	type outcome struct {
		groupID int64
		cred    service.ChannelMonitorV3ProbeCredential
		err     error
	}
	outcomes := make(chan outcome, waiters)
	for i := range waiters {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			groupID := firstGroup
			if i%2 == 1 {
				groupID = secondGroup
			}
			credential, err := repo.EnsureProbeKey(ctx, groupID)
			outcomes <- outcome{groupID: groupID, cred: credential, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(outcomes)

	secondKeyID := int64(0)
	for got := range outcomes {
		require.NoError(t, got.err)
		require.Equal(t, initial.UserID, got.cred.UserID)
		if got.groupID == firstGroup {
			require.Equal(t, initial.KeyID, got.cred.KeyID, "existing group key must be reused")
			require.Equal(t, initial.Key, got.cred.Key, "existing group key secret must stay unchanged")
		} else if secondKeyID == 0 {
			secondKeyID = got.cred.KeyID
			require.NotEqual(t, initial.KeyID, got.cred.KeyID)
		} else {
			require.Equal(t, secondKeyID, got.cred.KeyID)
		}
	}
	require.NotZero(t, secondKeyID)

	var users, keys, activeUsers int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE signup_source = 'channel_monitor_v3'`).Scan(&users))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE signup_source = 'channel_monitor_v3' AND status = 'active'`).Scan(&activeUsers))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM channel_monitor_v3_probe_keys`).Scan(&keys))
	require.EqualValues(t, 1, users)
	require.EqualValues(t, 1, activeUsers)
	require.EqualValues(t, 2, keys)

	var originalKey string
	var originalKeyStatus string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT key, status FROM api_keys WHERE id = $1`, initial.KeyID).Scan(&originalKey, &originalKeyStatus))
	require.Equal(t, initial.Key, originalKey)
	require.Equal(t, "active", originalKeyStatus)
}
