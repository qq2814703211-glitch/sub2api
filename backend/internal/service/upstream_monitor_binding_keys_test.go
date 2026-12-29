//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type upMonBindingKeysTestStore struct {
	UpMonRefreshStore // Unexpected full refresh calls fail the test.
	target            UpMonRefreshChannel
	persist           func(context.Context, uint, int64, string, []UpMonKeyReference, time.Time) error
}

func (s *upMonBindingKeysTestStore) LoadBindingKeysChannel(_ context.Context, channelID uint) (*UpMonRefreshChannel, error) {
	if s.target.Config.ID != channelID {
		return nil, nil
	}
	target := s.target
	return &target, nil
}

func (s *upMonBindingKeysTestStore) PersistBindingKeys(ctx context.Context, channelID uint, revision int64, owner string, refs []UpMonKeyReference, at time.Time) error {
	return s.persist(ctx, channelID, revision, owner, refs, at)
}

func TestUpMonRefreshBindingKeysNewAPI(t *testing.T) {
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	var calls []string
	client := &http.Client{Transport: upMonTestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		calls = append(calls, req.Method+" "+req.URL.Path)
		switch req.URL.Path {
		case "/api/user/login":
			http.SetCookie(rec, &http.Cookie{Name: "session", Value: "test-cookie"})
			_, _ = io.WriteString(rec, `{"success":true,"data":{"id":42}}`)
		case "/api/user/self":
			require.Equal(t, "session=test-cookie", req.Header.Get("Cookie"))
			require.Equal(t, "42", req.Header.Get("New-Api-User"))
			_, _ = io.WriteString(rec, `{"success":true,"data":{"id":42,"group":"staff"}}`)
		case "/api/token/":
			require.Equal(t, "session=test-cookie", req.Header.Get("Cookie"))
			switch req.URL.Query().Get("p") {
			case "1":
				_, _ = io.WriteString(rec, `{"success":true,"data":{"total":2,"page":1,"items":[{"id":7,"name":"inherited","key":"secret-token-1234","status":1}]}}`)
			case "2":
				_, _ = io.WriteString(rec, `{"success":true,"data":{"total":2,"page":2,"items":[{"id":8,"name":"auto-key","key":"another-token-5678","group":"auto","status":1}]}}`)
			default:
				t.Errorf("unexpected page %q", req.URL.RawQuery)
				rec.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected upstream request %s", req.URL)
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})}
	store := &upMonBindingKeysTestStore{target: UpMonRefreshChannel{
		Enabled: true, ChannelRevision: 3, CredentialState: "wrapped",
		Config: UpMonChannelConfig{ID: 12, Type: UpMonTypeNewAPI, SiteURL: "https://upstream.test", Username: "demo", Password: "test-password", HTTPClient: client},
	}}
	lease := NewUpMonMemoryLease()
	var owners []string
	store.persist = func(ctx context.Context, id uint, revision int64, owner string, refs []UpMonKeyReference, at time.Time) error {
		_, acquired, err := lease.Acquire(ctx, id, "competing-refresh", time.Minute)
		require.NoError(t, err)
		require.False(t, acquired)
		require.EqualValues(t, 12, id)
		require.EqualValues(t, 3, revision)
		require.Equal(t, now, at)
		require.Equal(t, []UpMonKeyReference{
			{ID: 7, Name: "inherited", MaskedRef: "***1234", GroupKey: "name:staff", Status: "active"},
			{ID: 8, Name: "auto-key", MaskedRef: "***5678", GroupKey: "name:auto", Status: "active"},
		}, refs)
		owners = append(owners, owner)
		return nil
	}
	svc := &UpMonRefreshService{Store: store, Lease: lease, Now: func() time.Time { return now }}
	require.NoError(t, svc.RefreshBindingKeys(context.Background(), 12))
	require.NoError(t, svc.RefreshBindingKeys(context.Background(), 12))
	require.Equal(t, []string{
		"POST /api/user/login", "GET /api/token/", "GET /api/token/", "GET /api/user/self",
		"GET /api/user/self", "GET /api/token/", "GET /api/token/",
	}, calls)
	require.Len(t, owners, 2)
	require.NotEqual(t, owners[0], owners[1])
}

func TestUpMonRefreshBindingKeysSub2APIWithMonitoringDisabled(t *testing.T) {
	var paths []string
	client := &http.Client{Transport: upMonTestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "Bearer fake-token", req.Header.Get("Authorization"))
		rec := httptest.NewRecorder()
		switch req.URL.Path {
		case "/api/v1/auth/me":
			_, _ = io.WriteString(rec, `{"code":0,"data":{"id":42}}`)
		case "/api/v1/keys":
			_, _ = io.WriteString(rec, `{"code":0,"data":{"total":2,"page":1,"items":[{"id":7,"group_id":4,"group":{"id":8},"status":"active"},{"id":8,"group":{"id":5},"status":"disabled"}]}}`)
		default:
			t.Errorf("unexpected upstream request %s", req.URL)
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})}
	store := &upMonBindingKeysTestStore{target: UpMonRefreshChannel{
		CredentialState: "wrapped",
		Config:          UpMonChannelConfig{ID: 12, Type: UpMonTypeSub2API, SiteURL: "https://upstream.test", CredentialMode: "token", Password: "fake-token", HTTPClient: client},
	}}
	store.persist = func(_ context.Context, _ uint, _ int64, _ string, refs []UpMonKeyReference, _ time.Time) error {
		require.Equal(t, []UpMonKeyReference{
			{ID: 7, MaskedRef: "*** (#7)", GroupKey: "rid:4", Status: "active"},
			{ID: 8, MaskedRef: "*** (#8)", GroupKey: "rid:5", Status: "removed"},
		}, refs)
		return nil
	}
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease()}
	require.NoError(t, svc.RefreshBindingKeys(context.Background(), 12))
	require.Equal(t, []string{"/api/v1/auth/me", "/api/v1/keys"}, paths)
}

type upMonBindingKeysRotatingStore struct {
	*upMonBindingKeysTestStore
	rotated bool
}

func (s *upMonBindingKeysRotatingStore) RotateRefreshCredential(ctx context.Context, _ *UpMonRefreshChannel, _ string, rotate func(context.Context) (*UpMonSession, error)) (*UpMonSession, error) {
	session, err := rotate(ctx)
	s.rotated = err == nil && session.RefreshToken == "test-replacement-refresh"
	return session, err
}

func TestUpMonRefreshBindingKeysUsesRotatedCredential(t *testing.T) {
	var calls []string
	client := &http.Client{Transport: upMonTestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		rec := httptest.NewRecorder()
		switch req.URL.Path {
		case "/api/v1/auth/me":
			rec.WriteHeader(http.StatusUnauthorized)
		case "/api/v1/auth/refresh":
			_, _ = io.WriteString(rec, `{"code":0,"data":{"access_token":"test-replacement-access","refresh_token":"test-replacement-refresh"}}`)
		case "/api/v1/keys":
			require.Equal(t, "Bearer test-replacement-access", req.Header.Get("Authorization"))
			_, _ = io.WriteString(rec, `{"code":0,"data":{"total":0,"page":1,"items":[]}}`)
		default:
			t.Errorf("unexpected upstream request %s", req.URL)
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})}
	store := &upMonBindingKeysRotatingStore{upMonBindingKeysTestStore: &upMonBindingKeysTestStore{target: UpMonRefreshChannel{
		Enabled: true, CredentialState: "wrapped",
		Config: UpMonChannelConfig{
			ID: 12, Type: UpMonTypeSub2API, SiteURL: "https://upstream.test", CredentialMode: "token", HTTPClient: client,
			Password: `{"access_token":"test-expired-access","refresh_token":"test-old-refresh"}`,
		},
	}}}
	var persisted bool
	store.persist = func(_ context.Context, _ uint, _ int64, _ string, refs []UpMonKeyReference, _ time.Time) error {
		require.True(t, store.rotated)
		require.Equal(t, []UpMonKeyReference{}, refs)
		persisted = true
		return nil
	}
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease()}
	require.NoError(t, svc.RefreshBindingKeys(context.Background(), 12))
	require.True(t, persisted)
	require.Equal(t, []string{"GET /api/v1/auth/me", "POST /api/v1/auth/refresh", "GET /api/v1/keys"}, calls)
}

func TestUpMonRefreshBindingKeysFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		paused  bool
		busy    bool
		cancel  bool
		state   string
		status  int
		kind    UpMonErrorKind
		message string
	}{
		{name: "auth pause", paused: true, kind: UpMonErrLoginFailed},
		{name: "missing credential", state: "missing", kind: UpMonErrLoginFailed},
		{name: "busy lease", busy: true, kind: UpMonErrUnavailable},
		{name: "rate limited key endpoint", status: http.StatusTooManyRequests, kind: UpMonErrRateLimited},
		{name: "timeout during key pagination", kind: UpMonErrNetwork, message: context.DeadlineExceeded.Error()},
		{name: "canceled during key pagination", cancel: true, kind: UpMonErrNetwork, message: context.Canceled.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls []string
			client := &http.Client{Transport: upMonTestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Path)
				rec := httptest.NewRecorder()
				switch req.URL.Path {
				case "/api/v1/auth/me":
					_, _ = io.WriteString(rec, `{"code":0,"data":{"id":42}}`)
				case "/api/v1/keys":
					if tc.status != 0 {
						rec.WriteHeader(tc.status)
					} else if req.URL.Query().Get("page") == "1" {
						_, _ = io.WriteString(rec, `{"code":0,"data":{"total":2,"page":1,"items":[{"id":7,"group_id":4,"status":"active"}]}}`)
					} else if tc.cancel {
						cancel()
						_, _ = io.WriteString(rec, `{"code":0,"data":{"total":2,"page":2,"items":[{"id":8,"group_id":4,"status":"active"}]}}`)
					} else {
						return nil, context.DeadlineExceeded
					}
				default:
					t.Errorf("unexpected upstream request %s", req.URL)
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})}
			store := &upMonBindingKeysTestStore{target: UpMonRefreshChannel{
				Enabled: true, AutoRefreshPaused: tc.paused, CredentialState: tc.state,
				Config: UpMonChannelConfig{ID: 12, Type: UpMonTypeSub2API, SiteURL: "https://upstream.test", CredentialMode: "token", Password: "fake-token", HTTPClient: client},
			}}
			lease := NewUpMonMemoryLease()
			if tc.busy {
				_, acquired, err := lease.Acquire(context.Background(), 12, "other", time.Minute)
				require.NoError(t, err)
				require.True(t, acquired)
			}
			svc := &UpMonRefreshService{Store: store, Lease: lease}
			err := svc.RefreshBindingKeys(ctx, 12)
			require.Error(t, err)
			require.Equal(t, tc.kind, UpMonErrorKindOf(err))
			if tc.message != "" {
				require.ErrorContains(t, err, tc.message)
			}
			switch {
			case tc.paused || tc.busy || tc.state != "":
				require.Empty(t, calls)
			case tc.status != 0:
				require.Equal(t, []string{"/api/v1/auth/me", "/api/v1/keys"}, calls)
			default:
				require.Equal(t, []string{"/api/v1/auth/me", "/api/v1/keys", "/api/v1/keys"}, calls)
			}
			_, acquired, err := lease.Acquire(context.Background(), 12, "after-failure", time.Minute)
			require.NoError(t, err)
			require.Equal(t, !tc.busy, acquired)
		})
	}
}
