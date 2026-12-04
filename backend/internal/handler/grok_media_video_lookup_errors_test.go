//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// videoLookupJobStore answers only the durable owner lookup used by video
// status/content polls. Embedding the repository interface keeps every other
// method unavailable on purpose: a lookup must never write a job.
type videoLookupJobStore struct {
	service.VideoBillingJobRepository
	job *service.VideoBillingJob
}

func (r *videoLookupJobStore) GetForOwner(_ context.Context, task string, user, key, group int64) (*service.VideoBillingJob, error) {
	if r.job == nil {
		return nil, service.ErrVideoJobNotFound
	}
	if r.job.TaskID != task || r.job.UserID != user || r.job.APIKeyID != key || r.job.GroupID != group {
		return nil, service.ErrVideoJobNotFound
	}
	return r.job, nil
}

func newVideoLookupObservedContext(t *testing.T) (context.Context, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	return logger.IntoContext(context.Background(), zap.New(core)), logs
}

func videoLookupLogEntry(t *testing.T, logs *observer.ObservedLogs, message string) observer.LoggedEntry {
	t.Helper()
	entries := logs.FilterMessage(message).All()
	require.Len(t, entries, 1, "expected exactly one %q log line", message)
	return entries[0]
}

func videoLookupField(t *testing.T, entry observer.LoggedEntry, key string) zapcore.Field {
	t.Helper()
	for _, field := range entry.Context {
		if field.Key == key {
			return field
		}
	}
	require.Failf(t, "log field missing", "message %q has no field %q (fields: %v)", entry.Message, key, entry.Context)
	return zapcore.Field{}
}

func videoLookupErrorField(t *testing.T, entry observer.LoggedEntry, key string) error {
	t.Helper()
	field := videoLookupField(t, entry, key)
	err, ok := field.Interface.(error)
	require.Truef(t, ok, "field %q should carry an error, got %T", key, field.Interface)
	return err
}

func setVideoLookupTaskID(c *gin.Context, taskID string) {
	c.Params = gin.Params{{Key: "request_id", Value: taskID}}
}

// videoLookupSerializedInts re-encodes a logged entry with the JSON encoder and
// counts every occurrence of a key in the duplicate-preserving token stream.
// Reading observer fields instead would hide the exact defect this guards: a
// handler-bound key plus a same-key call-site field serialize twice, and log
// collectors may then keep the first, the last, or reject the record.
func videoLookupSerializedInts(t *testing.T, entry observer.LoggedEntry, key string) []int64 {
	t.Helper()
	var sink bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(&sink),
		zap.DebugLevel,
	)
	require.NoError(t, core.Write(
		zapcore.Entry{Level: entry.Level, Time: entry.Time, Message: entry.Message},
		entry.Context,
	))
	dec := json.NewDecoder(bytes.NewReader(sink.Bytes()))
	token, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), token)
	var values []int64
	for dec.More() {
		name, err := dec.Token()
		require.NoError(t, err)
		var raw json.RawMessage
		require.NoError(t, dec.Decode(&raw))
		if name != key {
			continue
		}
		var value int64
		require.NoErrorf(t, json.Unmarshal(raw, &value), "field %q must be a number, got %s", key, raw)
		values = append(values, value)
	}
	return values
}

// grokMediaSlotContextWithRouteGroups mirrors grokMediaSlotContext but gives the
// key candidate route groups, so the durable lookup can land on a group other
// than the inbound primary one.
func grokMediaSlotContextWithRouteGroups(ctx context.Context, routes []int64) (*gin.Context, *httptest.ResponseRecorder) {
	primary := routes[0]
	req := httptest.NewRequest(http.MethodGet, "/v1/videos/task", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Params = gin.Params{{Key: "request_id", Value: "task"}}
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 20, UserID: 10, GroupID: &primary, RouteGroupIDs: routes,
		Group: &service.Group{ID: primary, Platform: service.PlatformGrok, AllowImageGeneration: true}, User: &service.User{ID: 10}})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10, Concurrency: 5})
	return c, w
}

// Branch 3 (the production hit): the task binding exists and points at an
// account that can no longer be scheduled. The task is done and already billed,
// so the poll must be answerable as retryable — never as "not found" — and the
// refusal must leave a structured log line.
func TestGrokVideoLookupBoundAccountUnavailableReturnsRetryable503(t *testing.T) {
	h, slots, bindings, upstream := newGrokMediaSlotHandler(t, false, false)
	// The binding survives, but the owner it names is no longer schedulable
	// (deleted, paused, rate limited, at concurrency — all the same code path).
	bindings.owner = 999
	ctx, logs := newVideoLookupObservedContext(t)
	c, w := grokMediaSlotContext(ctx, false)

	h.GrokVideoStatus(c)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.Equal(t, "service_unavailable", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
	require.NotContains(t, w.Body.String(), "not found")
	require.Contains(t, gjson.GetBytes(w.Body.Bytes(), "error.message").String(), "temporarily unavailable")
	require.Zero(t, upstream.calls, "an unusable owner must not reach any upstream")
	slots.assertReleased(t)

	entry := videoLookupLogEntry(t, logs, "grok_media.video_lookup_no_available_account")
	require.EqualValues(t, 999, videoLookupField(t, entry, "bound_account_id").Integer)
	require.Contains(t, videoLookupErrorField(t, entry, "error").Error(), "no available accounts")
	// The handler-level reqLog already binds group_id; the call site must not
	// add a second same-key field, so exactly one value survives serialization.
	require.Equal(t, []int64{24}, videoLookupSerializedInts(t, entry, "group_id"))
}

// Branch 1: the durable job was found for this exact owner tuple, so the task
// exists; only the key's route group could not be resolved. That is a
// cache/DB read failure or config drift — retryable, visible, and never 404.
func TestGrokVideoLookupRouteGroupUnresolvedReturnsRetryable503(t *testing.T) {
	h, slots, _, upstream := newGrokMediaSlotHandler(t, false, false)
	// The fixture has neither a scheduler snapshot nor a channel service, so
	// ResolveAPIKeyRouteGroup reports ErrSchedulerCacheNotReady, exactly as a
	// cold cache does in production.
	h.gatewayService.SetVideoBillingJobs(&videoLookupJobStore{job: &service.VideoBillingJob{
		ID: "video_job_1", TaskID: "task", UserID: 10, APIKeyID: 20, GroupID: 24,
		AccountID: 504, Provider: "grok", State: "done",
	}})
	ctx, logs := newVideoLookupObservedContext(t)
	c, w := grokMediaSlotContext(ctx, false)

	h.GrokVideoStatus(c)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.Equal(t, "service_unavailable", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
	require.NotContains(t, w.Body.String(), "not found")
	require.Zero(t, upstream.calls)
	slots.assertReleased(t)

	entry := videoLookupLogEntry(t, logs, "grok_media.video_lookup_route_group_unresolved")
	require.EqualValues(t, 20, videoLookupField(t, entry, "key_id").Integer)
	// With a single group, the failed candidate route and the inbound primary
	// are the same group: one group_id, and the request-level value never
	// repeats under the same key.
	require.Equal(t, []int64{24}, videoLookupSerializedInts(t, entry, "group_id"))
	require.EqualValues(t, 24, videoLookupField(t, entry, "primary_group_id").Integer)
	require.Error(t, videoLookupErrorField(t, entry, "error"))
}

// The production defect that blocked review: reqLog already binds group_id, so
// a second same-key field at the call site serializes as a duplicate and log
// collectors may keep either value. With the inbound primary group (24)
// different from the candidate route the durable job lives under (37), the
// serialized record must name each group exactly once.
func TestGrokVideoLookupRouteGroupFieldsSerializeUnambiguously(t *testing.T) {
	h, slots, _, upstream := newGrokMediaSlotHandler(t, false, false)
	h.gatewayService.SetVideoBillingJobs(&videoLookupJobStore{job: &service.VideoBillingJob{
		ID: "video_job_1", TaskID: "task", UserID: 10, APIKeyID: 20, GroupID: 37,
		AccountID: 504, Provider: "grok", State: "done",
	}})
	ctx, logs := newVideoLookupObservedContext(t)
	c, w := grokMediaSlotContextWithRouteGroups(ctx, []int64{24, 37})

	h.GrokVideoStatus(c)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.Zero(t, upstream.calls)
	slots.assertReleased(t)

	entry := videoLookupLogEntry(t, logs, "grok_media.video_lookup_route_group_unresolved")
	require.Equal(t, []int64{37}, videoLookupSerializedInts(t, entry, "group_id"),
		"the failed candidate route must be the only group_id in the record")
	require.Equal(t, []int64{24}, videoLookupSerializedInts(t, entry, "primary_group_id"),
		"the inbound primary group must be carried under its own key")
}

// The card's goal observed end-to-end at the handler: the task owner is refused
// by the scheduler (schedulable=false, exactly like production account 504) yet
// the lookup is served by its credential. A served poll must not surface as 404
// or 503, and the bypass must leave its own log line naming the bound account.
func TestGrokVideoLookupServesUnschedulableTaskOwner(t *testing.T) {
	// Account 1 owns the binding in the fixture. Marking it unschedulable is the
	// single condition that used to turn this lookup into "not found".
	h, slots, _, upstream := newGrokMediaSlotHandlerWithAccounts(t, false, false,
		func(accounts []service.Account) { accounts[0].Schedulable = false })
	ctx, logs := newVideoLookupObservedContext(t)
	c, w := grokMediaSlotContext(ctx, false)

	h.GrokVideoStatus(c)

	require.NotEqual(t, http.StatusNotFound, w.Code, w.Body.String())
	require.NotEqual(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, 1, upstream.calls, "the owning account's credential must reach the upstream")
	slots.assertReleased(t)

	entry := videoLookupLogEntry(t, logs, "grok_media.video_lookup_task_owner_bypass")
	require.EqualValues(t, 1, videoLookupField(t, entry, "bound_account_id").Integer)
	require.Equal(t, []int64{24}, videoLookupSerializedInts(t, entry, "group_id"),
		"the bypass record must name the group exactly once")
}

// The bypass must work for the shape production account 504 actually has:
// platform=grok, type=oauth. Its token is issued by GrokTokenProvider, which
// re-checks scheduling eligibility on every credential read, so an API-Key-only
// fixture would pass while the real account still failed.
func TestGrokVideoLookupServesUnschedulableOAuthTaskOwner(t *testing.T) {
	h, slots, _, upstream := newGrokMediaSlotHandlerWithAccounts(t, true, false,
		func(accounts []service.Account) { accounts[0].Schedulable = false })
	ctx, logs := newVideoLookupObservedContext(t)
	c, w := grokMediaSlotContext(ctx, false)

	h.GrokVideoStatus(c)

	require.NotEqual(t, http.StatusNotFound, w.Code, w.Body.String())
	require.NotEqual(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, 1, upstream.calls, "the OAuth owning account's credential must reach the upstream")
	slots.assertReleased(t)

	entry := videoLookupLogEntry(t, logs, "grok_media.video_lookup_task_owner_bypass")
	require.EqualValues(t, 1, videoLookupField(t, entry, "bound_account_id").Integer)
}

// The other half of the same contract: the task-owner bypass skips admission
// windows only. When the owner's own account state is broken the lookup must
// stay retryable and must not spend an upstream request finding that out.
//
// Two layers are covered: the account-state gates in
// LoadVideoRequestBoundAccount (disabled / expired / temp cooldown) and a
// failure inside the credential read itself (refresh token absent), which only
// happens after GetAccessToken was actually entered.
func TestGrokVideoLookupTaskOwnerCredentialGateFailureReturnsRetryable503(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name   string
		mutate func(*service.Account)
	}{
		{name: "owner disabled", mutate: func(a *service.Account) { a.Status = service.StatusDisabled }},
		{name: "owner credential expired", mutate: func(a *service.Account) {
			a.AutoPauseOnExpired = true
			a.ExpiresAt = &past
		}},
		{name: "owner in temp cooldown", mutate: func(a *service.Account) { a.TempUnschedulableUntil = &future }},
		{name: "owner credential cannot be read", mutate: func(a *service.Account) {
			delete(a.Credentials, "refresh_token")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, slots, _, upstream := newGrokMediaSlotHandlerWithAccounts(t, true, false,
				func(accounts []service.Account) {
					accounts[0].Schedulable = false
					tc.mutate(&accounts[0])
				})
			ctx, logs := newVideoLookupObservedContext(t)
			c, w := grokMediaSlotContext(ctx, false)

			h.GrokVideoStatus(c)

			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			require.Equal(t, "5", w.Header().Get("Retry-After"))
			require.Equal(t, "service_unavailable", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
			require.NotContains(t, w.Body.String(), "not found")
			require.Zero(t, upstream.calls, "a credential-defective owner must not reach any upstream")
			slots.assertReleased(t)
			require.Empty(t, logs.FilterMessage("grok_media.video_lookup_task_owner_bypass").All(),
				"the bypass must not be logged for an owner it refused")
		})
	}
}

// Branch 2 anti-regression: a task that really is absent (no durable job for
// this owner tuple, no Redis binding) keeps the 404 and the exact copy clients
// already match on. Only "task exists but unservable" moved to 503.
func TestGrokVideoLookupUnknownTaskStillNotFound(t *testing.T) {
	for _, withDurable := range []bool{false, true} {
		t.Run(map[bool]string{false: "redis only", true: "durable store"}[withDurable], func(t *testing.T) {
			h, slots, _, upstream := newGrokMediaSlotHandler(t, false, false)
			if withDurable {
				h.gatewayService.SetVideoBillingJobs(&videoLookupJobStore{})
			}
			ctx, logs := newVideoLookupObservedContext(t)
			c, w := grokMediaSlotContext(ctx, false)
			setVideoLookupTaskID(c, "no-such-task")

			h.GrokVideoStatus(c)

			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			require.Equal(t, "not_found_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
			require.Equal(t, "Video request not found", gjson.GetBytes(w.Body.Bytes(), "error.message").String())
			require.Empty(t, w.Header().Get("Retry-After"))
			require.Zero(t, upstream.calls)
			slots.assertReleased(t)
			require.Empty(t, logs.FilterMessage("grok_media.video_lookup_no_available_account").All())
		})
	}
}

// Branch 4: scheduling produced an account other than the task owner. The
// binding mismatch means the poll cannot be served right now, not that the task
// vanished.
func TestGrokVideoLookupBoundAccountMismatchReturnsRetryable503(t *testing.T) {
	// mismatch=true makes the account repository answer every ID with account 2
	// while the task binding stays on account 1 — the only way to reach the
	// selected != bound branch on a single-route key.
	h, slots, _, upstream := newGrokMediaSlotHandler(t, false, true)
	ctx, logs := newVideoLookupObservedContext(t)
	c, w := grokMediaSlotContext(ctx, false)

	h.GrokVideoStatus(c)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.Equal(t, "service_unavailable", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
	require.NotContains(t, w.Body.String(), "not found")
	require.Zero(t, upstream.calls, "a mismatched selection must not reach any upstream")
	slots.assertReleased(t)

	entry := videoLookupLogEntry(t, logs, "grok_media.video_lookup_bound_account_unavailable")
	require.EqualValues(t, 1, videoLookupField(t, entry, "bound_account_id").Integer)
	require.EqualValues(t, 2, videoLookupField(t, entry, "selected_account_id").Integer)
}
