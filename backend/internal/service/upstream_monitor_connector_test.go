//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUpMonProvidedTokenAuthenticatesThroughAccountEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name       string
		typ        UpMonChannelType
		credential string
		path       string
		auth       string
		cookie     string
		userID     string
		refresh    string
	}{
		{"NewAPI cookie", UpMonTypeNewAPI, `{"cookie":"session=fake-cookie; pref=zh","user_id":"42"}`, "/api/user/self", "", "session=fake-cookie; pref=zh", "42", ""},
		{"NewAPI PAT", UpMonTypeNewAPI, `{"access_token":"fake-pat","user_id":42}`, "/api/user/self", "Bearer fake-pat", "", "42", ""},
		{"existing NewAPI raw", UpMonTypeNewAPI, "fake-raw", "/api/user/self", "Bearer fake-raw", "", "42", ""},
		{"Sub2API refreshable", UpMonTypeSub2API, `{"access_token":"fake-at","refresh_token":"fake-rt"}`, "/api/v1/auth/me", "Bearer fake-at", "", "", "fake-rt"},
		{"existing Sub2API raw", UpMonTypeSub2API, "fake-raw", "/api/v1/auth/me", "Bearer fake-raw", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != tt.path || r.Header.Get("Authorization") != tt.auth || r.Header.Get("Cookie") != tt.cookie || r.Header.Get("New-Api-User") != tt.userID {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = io.WriteString(w, `{"success":true,"code":0,"data":{"id":42,"balance":0,"quota":0}}`)
			}))
			defer server.Close()
			connector, err := UpMonConnectorFor(tt.typ)
			require.NoError(t, err)
			username := "display-only"
			if tt.typ == UpMonTypeNewAPI && tt.credential == "fake-raw" {
				username = "42"
			}
			cfg := &UpMonChannelConfig{Type: tt.typ, SiteURL: server.URL, Username: username, Password: tt.credential, CredentialMode: "token"}
			session, err := connector.Login(context.Background(), cfg)
			require.NoError(t, err)
			require.Equal(t, tt.refresh, session.RefreshToken)
			require.Equal(t, int32(1), hits.Load())
		})
	}
}

func TestUpMonMalformedCredentialDoesNotReachUpstream(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	for _, tt := range []struct {
		typ        UpMonChannelType
		mode       string
		credential string
	}{
		{UpMonTypeNewAPI, "token", `{"access_token":"fake-secret","cookie":"session=fake","user_id":"42"}`},
		{UpMonTypeNewAPI, "token", `{"access_token":"fake-secret","user_id":"demo"}`},
		{UpMonTypeNewAPI, "token", `{"cookie":"session=fake-secret\r\nInjected: yes","user_id":42}`},
		{UpMonTypeSub2API, "token", `{"refresh_token":"fake-secret"}`},
		{UpMonTypeSub2API, "token", `{"access_token":"fake-secret",`},
		{UpMonTypeSub2API, "password", ""},
	} {
		connector, err := UpMonConnectorFor(tt.typ)
		require.NoError(t, err)
		cfg := &UpMonChannelConfig{Type: tt.typ, SiteURL: server.URL, Username: "user@example.test", Password: tt.credential, CredentialMode: tt.mode}
		_, err = connector.Login(context.Background(), cfg)
		require.Error(t, err)
		require.Equal(t, UpMonErrLoginFailed, UpMonErrorKindOf(err))
		require.NotContains(t, err.Error(), "fake-secret")
		if tt.mode == "token" {
			require.Error(t, ValidateUpMonTokenCredential(tt.typ, tt.credential))
		}
	}
	require.Error(t, ValidateUpMonTokenCredential(UpMonTypeSub2API, "fake-raw"))
	require.NoError(t, ValidateUpMonTokenCredential(UpMonTypeSub2API, `{"access_token":"fake-token"}`))
	require.Zero(t, hits.Load())
}

func TestUpMonMapsHTTPAndBusinessFailures(t *testing.T) {
	for _, tt := range []struct {
		name    string
		typ     UpMonChannelType
		refresh bool
		status  int
		body    string
		kind    UpMonErrorKind
		code    int
	}{
		{"Sub2 Turnstile", UpMonTypeSub2API, false, 400, `{"code":400,"reason":"TURNSTILE_VERIFICATION_FAILED","message":"fake-secret"}`, UpMonErrCaptchaRequired, 400},
		{"Sub2 Geetest", UpMonTypeSub2API, false, 400, `{"code":400,"message":"请先完成极验验证 fake-secret"}`, UpMonErrCaptchaRequired, 400},
		{"Sub2 Altcha", UpMonTypeSub2API, false, 400, `{"code":400,"reason":"ALTCHA_INVALID","message":"fake-secret"}`, UpMonErrCaptchaRequired, 400},
		{"Sub2 malformed login", UpMonTypeSub2API, false, 200, `{"data":{"access_token":"fake-secret"}}`, UpMonErrInvalidResponse, 200},
		{"Sub2 business expiry", UpMonTypeSub2API, true, 200, `{"code":401,"reason":"REFRESH_TOKEN_EXPIRED","message":"fake-secret"}`, UpMonErrSessionInvalid, 401},
		{"Sub2 business rate limit", UpMonTypeSub2API, true, 200, `{"code":429,"message":"fake-secret"}`, UpMonErrRateLimited, 429},
		{"Sub2 business 5xx", UpMonTypeSub2API, true, 200, `{"code":503,"message":"fake-secret"}`, UpMonErrUpstream5xx, 503},
		{"NewAPI session limit", UpMonTypeNewAPI, false, 409, `{"success":false,"code":"AUTH_SESSION_LIMIT","message":"fake-secret"}`, UpMonErrSessionLimit, 409},
		{"NewAPI other conflict", UpMonTypeNewAPI, false, 409, `{"success":false,"message":"fake-secret"}`, UpMonErrUnknown, 409},
		{"NewAPI business rate limit", UpMonTypeNewAPI, true, 200, `{"success":false,"code":429,"message":"fake-secret"}`, UpMonErrRateLimited, 429},
		{"NewAPI insufficient scope", UpMonTypeNewAPI, true, 403, `{"success":false,"code":"ACCESS_TOKEN_SCOPE_DENIED","message":"fake-secret"}`, UpMonErrForbidden, 403},
		{"NewAPI verification challenge", UpMonTypeNewAPI, false, 200, `{"success":true,"data":{"require_verification":true,"flow_token":"fake-secret"}}`, UpMonErrTwoFactorRequired, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			connector, err := UpMonConnectorFor(tt.typ)
			require.NoError(t, err)
			cfg := &UpMonChannelConfig{Type: tt.typ, SiteURL: server.URL, Username: "user@example.test", Password: "fake-secret"}
			if tt.refresh {
				_, err = connector.RefreshSession(context.Background(), cfg, &UpMonSession{RefreshToken: "fake-secret"})
			} else {
				_, err = connector.Login(context.Background(), cfg)
			}
			require.Error(t, err)
			require.Equal(t, tt.kind, UpMonErrorKindOf(err))
			require.Equal(t, tt.code, UpMonErrorOf(err).Status)
			require.NotContains(t, err.Error(), "fake-secret")
		})
	}
}

func TestUpMonReadOnlyCheckDoesNotRotateExplicitSub2Token(t *testing.T) {
	var refreshHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":401,"reason":"ACCESS_TOKEN_EXPIRED"}`)
		case "/api/v1/auth/refresh":
			refreshHits.Add(1)
			var body map[string]string
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil || body["refresh_token"] != "fake-rt" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"fake-at-next","expires_in":900}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	cfg := &UpMonChannelConfig{Type: UpMonTypeSub2API, SiteURL: server.URL, Password: `{"access_token":"fake-at","refresh_token":"fake-rt"}`, CredentialMode: "token"}
	conn := &upMonSub2APIConnector{}
	_, err := conn.Login(context.Background(), cfg)
	require.Equal(t, UpMonErrSessionInvalid, UpMonErrorKindOf(err))
	require.Zero(t, refreshHits.Load())
	provided, err := cfg.providedTokenSession()
	require.NoError(t, err)
	rotated, err := conn.RefreshSession(context.Background(), cfg, provided)
	require.NoError(t, err)
	require.Equal(t, "fake-at-next", rotated.AccessToken)
	require.Equal(t, "fake-rt", rotated.RefreshToken)
	require.Equal(t, int32(1), refreshHits.Load())
}

func TestUpMonRequestKeepsCredentialsOnConfiguredOrigin(t *testing.T) {
	var redirected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	cfg := &UpMonChannelConfig{Type: UpMonTypeSub2API, SiteURL: origin.URL, Username: "user@example.test", Password: "fake-secret"}
	_, err := (&upMonSub2APIConnector{}).Login(context.Background(), cfg)
	require.Equal(t, UpMonErrUnavailable, UpMonErrorKindOf(err))
	require.Zero(t, redirected.Load())
	require.NotContains(t, err.Error(), "fake-secret")

	cfg.Type = UpMonTypeNewAPI
	cfg.TurnstileToken = "fake-secret"
	cfg.HTTPClient = &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("transport refused " + r.URL.String())
	})}
	_, err = (&upMonNewAPIConnector{}).Login(context.Background(), cfg)
	require.Equal(t, UpMonErrNetwork, UpMonErrorKindOf(err))
	require.NotContains(t, err.Error(), "fake-secret")
}

type upMonTestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f upMonTestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpMonPaginatedKeysRejectIncompleteScans(t *testing.T) {
	for _, second := range []string{"duplicate keys", "changing total", "start page ignored", "malformed items", "complete"} {
		t.Run(second, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page, _ := strconv.Atoi(r.URL.Query().Get("p"))
				data := map[string]any{"page": page, "total": 2, "items": []map[string]any{{"id": page}}}
				if page == 2 {
					switch second {
					case "duplicate keys":
						data["items"] = []map[string]any{{"id": 1}}
					case "changing total":
						data["total"] = 3
					case "start page ignored":
						data["page"] = 1
					case "malformed items":
						data["items"] = false
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
			}))
			defer server.Close()
			cfg := &UpMonChannelConfig{Type: UpMonTypeNewAPI, SiteURL: server.URL}
			items, err := readUpMonKeyReferences(context.Background(), cfg, &UpMonSession{})
			if second == "complete" {
				require.NoError(t, err)
				require.Len(t, items, 2)
			} else {
				require.Equal(t, UpMonErrInvalidResponse, UpMonErrorKindOf(err))
				require.Nil(t, items)
			}
		})
	}
}

func TestUpMonRefreshReadsAreSharedOnlyWithTheSameCredentials(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/me" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		if r.Header.Get("Authorization") == "Bearer fake-old" {
			_, _ = io.WriteString(w, `{"code":0,"data":{"id":5,"balance":1}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":5,"balance":2}}`)
	}))
	defer server.Close()
	multiplier := 1.0
	cfg := &UpMonChannelConfig{Type: UpMonTypeSub2API, SiteURL: server.URL, RechargeMultiplier: &multiplier}
	conn := &upMonSub2APIConnector{}
	first := &UpMonSession{AccessToken: "fake-old"}
	ctx := withUpMonReads(context.Background())
	require.NoError(t, conn.CheckAuth(ctx, cfg, first))
	old, err := conn.GetBalance(ctx, cfg, first)
	require.NoError(t, err)
	require.Equal(t, 1.0, *old.Balance)
	require.Equal(t, int32(1), hits.Load())
	newer, err := conn.GetBalance(ctx, cfg, &UpMonSession{AccessToken: "fake-new"})
	require.NoError(t, err)
	require.Equal(t, 2.0, *newer.Balance)
	_, err = conn.GetBalance(withUpMonReads(context.Background()), cfg, first)
	require.NoError(t, err)
	require.Equal(t, int32(3), hits.Load())
}

func TestUpMonCanceledReadDoesNotPoisonSharedResult(t *testing.T) {
	root := withUpMonReads(context.Background())
	ctx, cancel := context.WithCancel(root)
	defer cancel()
	start := make(chan struct{})
	first := make(chan *UpMonError, 1)
	go func() {
		_, err := upMonSharedRead(ctx, upMonDefaultHTTPClient, "https://newapi.test/api/status", nil, true, func() ([]byte, *UpMonError) {
			close(start)
			<-ctx.Done()
			return nil, upMonTransportError(ctx, "", ctx.Err())
		})
		first <- err
	}()
	<-start
	cancel()
	data, err := upMonSharedRead(root, upMonDefaultHTTPClient, "https://newapi.test/api/status", nil, true, func() ([]byte, *UpMonError) {
		return []byte("fresh"), nil
	})
	require.Nil(t, err)
	require.Equal(t, "fresh", string(data))
	require.Equal(t, UpMonErrNetwork, (<-first).Kind)
}

func TestUpMonCachedNewAPIKeysRespectSessionAndOrigin(t *testing.T) {
	var hits int
	client := &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		require.Equal(t, "/api/token/", r.URL.Path)
		w := httptest.NewRecorder()
		values := []string{r.URL.Host, r.Header.Get("Authorization"), r.Header.Get("New-Api-User"), r.Header.Get("Cookie")}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
			"total": 1, "items": []map[string]any{{"id": 1, "name": strings.Join(values, ":")}},
		}})
		return w.Result(), nil
	})}
	cfg := &UpMonChannelConfig{Type: UpMonTypeNewAPI, SiteURL: "https://newapi.test", HTTPClient: client}
	conn := &upMonNewAPIConnector{}
	ctx := withUpMonReads(context.Background())
	session := &UpMonSession{AccessToken: "dashboard-pat", UserID: "1"}
	read := func(ctx context.Context) []UpMonKeyReference {
		t.Helper()
		refs, err := conn.listKeyReferences(ctx, cfg, session)
		require.NoError(t, err)
		require.Len(t, refs, 1)
		return refs
	}
	refs := read(ctx)
	require.Equal(t, "newapi.test:Bearer dashboard-pat:1:", refs[0].Name)
	refs[0].Name = "caller mutation"
	require.Equal(t, "newapi.test:Bearer dashboard-pat:1:", read(ctx)[0].Name)
	require.Equal(t, 1, hits)
	session.UserID = "2"
	require.Equal(t, "newapi.test:Bearer dashboard-pat:2:", read(ctx)[0].Name)
	session.RefreshToken = "rotated-refresh-token"
	require.Equal(t, "newapi.test:Bearer dashboard-pat:2:", read(ctx)[0].Name)
	session.AccessToken, session.Cookie = "", "session=dashboard-cookie"
	require.Equal(t, "newapi.test::2:session=dashboard-cookie", read(ctx)[0].Name)
	cfg.SiteURL = "https://another.test"
	require.Equal(t, "another.test::2:session=dashboard-cookie", read(ctx)[0].Name)
	require.Equal(t, "another.test::2:session=dashboard-cookie", read(withUpMonReads(context.Background()))[0].Name)
	require.Equal(t, 6, hits)
	_, err := conn.listKeyReferences(ctx, cfg, nil)
	require.Equal(t, UpMonErrSessionInvalid, UpMonErrorKindOf(err))
	require.Equal(t, 6, hits)
}

func TestUpMonCachedSessionRateLimitStopsCollection(t *testing.T) {
	for _, tt := range []struct {
		name, path string
		kind       UpMonChannelType
		session    UpMonSession
	}{
		{"access token", "/api/v1/auth/me", UpMonTypeSub2API, UpMonSession{AccessToken: "session-token"}},
		{"cookie", "/api/user/self", UpMonTypeNewAPI, UpMonSession{Cookie: "session=dashboard-cookie", UserID: "1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			client := &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				hits.Add(1)
				require.Equal(t, tt.path, r.URL.Path)
				w := httptest.NewRecorder()
				w.WriteHeader(http.StatusTooManyRequests)
				return w.Result(), nil
			})}
			service := &UpMonRefreshService{ComponentConcurrency: 1}
			cfg := UpMonChannelConfig{Type: tt.kind, SiteURL: "https://upstream.test", HTTPClient: client}
			result := service.collect(context.Background(), &UpMonRefreshChannel{Config: cfg, Session: &tt.session}, "test")
			require.True(t, result.SessionStageFailed)
			require.Equal(t, UpMonErrRateLimited, result.SessionErrorKind)
			require.False(t, result.LoginFailed)
			require.EqualValues(t, 1, hits.Load())
		})
	}
}

func TestUpMonRefreshVerifiesSessionBeforeRecovery(t *testing.T) {
	for _, tt := range []struct {
		name            string
		accountStatus   int
		dashboardStatus int
		verified        bool
		failed          bool
		accountReads    int
	}{
		{"401 with another endpoint limited", http.StatusUnauthorized, http.StatusTooManyRequests, false, false, 1},
		{"account confirms 401", http.StatusUnauthorized, http.StatusServiceUnavailable, false, true, 2},
		{"account confirms authenticated session", http.StatusOK, http.StatusServiceUnavailable, true, false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var loginCalls, accountReads int
			client := &http.Client{Transport: upMonTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.URL.Path {
				case "/api/v1/auth/login":
					loginCalls++
					_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"test-session","expires_in":3600}}`)
				case "/api/v1/auth/me":
					accountReads++
					w.WriteHeader(tt.accountStatus)
					if tt.accountStatus == http.StatusOK {
						_, _ = io.WriteString(w, `{"code":0,"data":{"id":7,"balance":1}}`)
					}
				case "/api/v1/usage/dashboard/stats":
					w.WriteHeader(tt.dashboardStatus)
				case "/api/v1/groups/available":
					w.WriteHeader(http.StatusUnauthorized)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
				return w.Result(), nil
			})}
			svc := &UpMonRefreshService{ComponentConcurrency: 1}
			cfg := UpMonChannelConfig{Type: UpMonTypeSub2API, SiteURL: "https://upstream.test", HTTPClient: client, Username: "test", Password: "password"}
			result := svc.collect(context.Background(), &UpMonRefreshChannel{Config: cfg, IgnoreAnnouncements: true}, "test")
			require.False(t, result.SessionStageFailed)
			require.Equal(t, UpMonErrSessionInvalid, result.RatesKind)
			require.Equal(t, tt.verified, result.SessionVerified)
			require.Equal(t, tt.failed, result.LoginFailed)
			require.Equal(t, 1, loginCalls)
			require.Equal(t, tt.accountReads, accountReads)
		})
	}
}

func TestUpMonBalanceSeparatesMissingMalformedZeroAndQuota(t *testing.T) {
	for _, tt := range []struct {
		name   string
		typ    UpMonChannelType
		amount string
		status string
		unit   string
		value  float64
		kind   UpMonErrorKind
	}{
		{"Sub2 balance missing despite available credit", UpMonTypeSub2API, "", "", "USD", 0, UpMonErrMissingField},
		{"Sub2 balance null", UpMonTypeSub2API, "null", "", "USD", 0, UpMonErrMissingField},
		{"Sub2 balance wrong type", UpMonTypeSub2API, `"1.25"`, "", "USD", 0, UpMonErrInvalidResponse},
		{"Sub2 balance zero", UpMonTypeSub2API, "0", "", "USD", 0, ""},
		{"Sub2 balance below zero", UpMonTypeSub2API, "-10", "", "USD", -5, ""},
		{"NewAPI quota zero", UpMonTypeNewAPI, "0", `{"quota_per_unit":500000,"price":0.5}`, "USD", 0, ""},
		{"NewAPI quota missing", UpMonTypeNewAPI, "", `{"quota_per_unit":500000,"price":0.5}`, "USD", 0, UpMonErrMissingField},
		{"NewAPI configured conversion", UpMonTypeNewAPI, "2500000", `{"quota_per_unit":500000,"price":0.2}`, "USD", 2.5, ""},
		{"NewAPI raw quota stays raw", UpMonTypeNewAPI, "2500000", `{"price":0.5}`, "quota", 2500000, ""},
		{"NewAPI invalid divisor stays raw", UpMonTypeNewAPI, "2500000", `{"quota_per_unit":"unknown","price":0.5}`, "quota", 2500000, ""},
		{"NewAPI overflowing conversion", UpMonTypeNewAPI, "2500000", `{"quota_per_unit":1e-310}`, "USD", 0, UpMonErrInvalidResponse},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				account := map[string]any{"id": 42, "credit_limit": 99, "frozen_balance": 11, "used_quota": 22}
				switch r.URL.Path {
				case "/api/v1/auth/me":
					if tt.amount != "" {
						account["balance"] = json.RawMessage(tt.amount)
					}
				case "/api/user/self":
					if tt.amount != "" {
						account["quota"] = json.RawMessage(tt.amount)
					}
				case "/api/status":
					_, _ = io.WriteString(w, `{"success":true,"data":`+tt.status+"}")
					return
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": 0, "data": account})
			}))
			defer server.Close()
			multiplier := 2.0
			cfg := &UpMonChannelConfig{Type: tt.typ, SiteURL: server.URL, RechargeMultiplier: &multiplier}
			conn, err := UpMonConnectorFor(tt.typ)
			require.NoError(t, err)
			balance, err := conn.GetBalance(context.Background(), cfg, &UpMonSession{AccessToken: "fake-access"})
			require.NoError(t, err)
			require.Equal(t, tt.unit, balance.Currency)
			require.Equal(t, tt.kind, balance.Kind)
			if tt.kind == "" {
				require.NotNil(t, balance.Balance)
				require.Equal(t, tt.value, *balance.Balance)
			} else {
				require.Nil(t, balance.Balance)
				require.True(t, balance.SampledAt.IsZero())
			}
		})
	}
}

func TestUpMonSub2KeepsCostWhenTheOtherEndpointIsMissing(t *testing.T) {
	const dashboard = "/api/v1/usage/dashboard/stats"
	const daily = "/api/v1/usage/stats"
	for _, missing := range []string{dashboard, daily} {
		t.Run(missing, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == missing {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.URL.Path {
				case dashboard:
					_, _ = io.WriteString(w, `{"code":0,"data":{"today_actual_cost":8,"total_actual_cost":20}}`)
				case daily:
					q := r.URL.Query()
					if q.Get("start_date") != "2026-12-28" || q.Get("end_date") != "2026-12-28" || q.Get("timezone") != "Asia/Shanghai" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = io.WriteString(w, `{"code":0,"data":{"total_actual_cost":4}}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			amount := 2.0
			cfg := &UpMonChannelConfig{SiteURL: server.URL, BusinessDay: "2026-12-28", Timezone: "Asia/Shanghai", RechargeMultiplier: &amount}
			res, err := (&upMonSub2APIConnector{}).GetCosts(context.Background(), cfg, &UpMonSession{})
			require.NoError(t, err)
			if missing == dashboard {
				require.NotNil(t, res.TodayCost)
				require.Equal(t, 2.0, *res.TodayCost)
				require.Nil(t, res.TotalCost)
				require.Equal(t, UpMonErrNotFound, res.TotalKind)
			} else {
				require.Nil(t, res.TodayCost)
				require.Equal(t, UpMonErrNotFound, res.TodayKind)
				require.NotNil(t, res.TotalCost)
				require.Equal(t, 10.0, *res.TotalCost)
			}
		})
	}
}

func TestUpMonSub2RefreshNormalizesKeyDebitsOnChannelCostBasis(t *testing.T) {
	const day = "2026-12-28"
	for _, tt := range []struct {
		name       string
		configured *float64
		mode       string
		checkout   string
		raw        string
		want       string
		balance    float64
		unverified bool
		lookups    int32
	}{
		{name: "configured divide", configured: upMonFloat(10), raw: "4.2", want: "0.42", balance: 0.42},
		{name: "configured small amount", configured: upMonFloat(2), raw: "0.00008", want: "0.00004", balance: 2.1002},
		{name: "configured multiply", configured: upMonFloat(2), mode: "multiply", raw: "4.200341234567", want: "8.400682469134", balance: 8.4007},
		{name: "configured identity", configured: upMonFloat(1), raw: "4.200341234567890123", want: "4.200341234567890123", balance: 4.2003},
		{name: "automatic divide", raw: "4.200341234567", want: "0.4200341234567", balance: 0.42, lookups: 1},
		{name: "automatic absent", checkout: "404", raw: "4.200341234567", want: "4.200341234567", balance: 4.20034, unverified: true, lookups: 1},
		{name: "automatic field missing", checkout: "missing", raw: "4.200341234567", want: "4.200341234567", balance: 4.20034, unverified: true, lookups: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lookups atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data string
				switch r.URL.Path {
				case "/api/v1/auth/me":
					data = `{"id":7,"balance":4.20034}`
				case upMonSub2CheckoutInfoPath:
					data = `{"balance_recharge_multiplier":10}`
					if lookups.Add(1) == 1 {
						switch tt.checkout {
						case "404":
							w.WriteHeader(http.StatusNotFound)
							return
						case "missing":
							data = "{}"
						}
					}
				case "/api/v1/keys":
					data = `{"total":2,"items":[{"id":101},{"id":102}]}`
				case "/api/v1/usage/dashboard/stats":
					data = `{"total_actual_cost":` + tt.raw + "}"
				case "/api/v1/usage/stats":
					q := r.URL.Query()
					if q.Get("start_date") != day || q.Get("end_date") != day || q.Get("timezone") != "UTC" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					data = `{"total_actual_cost":` + tt.raw + "}"
					if q.Get("api_key_id") == "102" {
						data = `{"total_actual_cost":0}`
					}
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":`+data+"}")
			}))
			defer server.Close()
			cfg := UpMonChannelConfig{
				Type: UpMonTypeSub2API, SiteURL: server.URL, Timezone: "UTC", Password: "test-token", CredentialMode: "token",
				RechargeMultiplier: tt.configured, RechargeMultiplierMode: tt.mode,
			}
			ctx := context.Background()
			refresh := UpMonRefreshService{Now: func() time.Time { return time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC) }}
			if tt.unverified {
				// Sequential components expose any undesired retry after the failure.
				refresh.ComponentConcurrency = 1
			}
			channel := &UpMonRefreshChannel{Config: cfg, BoundRemoteIDs: []int64{101, 102}, IgnoreAnnouncements: true}
			result := refresh.collect(ctx, channel, "")
			require.Empty(t, result.CostsError)
			require.NotNil(t, result.Balance)
			require.NotNil(t, result.Costs)
			require.Equal(t, upMonFloat(tt.balance), result.Balance.Balance)
			require.NotNil(t, result.Costs.TodayCostDecimal)
			require.NotNil(t, result.Costs.TotalCostDecimal)
			require.Equal(t, tt.want, result.Costs.TodayCostDecimal.String())
			require.Equal(t, tt.want, result.Costs.TotalCostDecimal.String())
			require.Equal(t, tt.unverified, result.Costs.Unverified)
			require.Len(t, result.KeyDebits, 2)
			currency := "USD"
			if tt.unverified {
				currency = "quota"
			}
			require.Equal(t, currency, result.Costs.Currency)
			require.Equal(t, currency, result.KeyDebits[0].Currency)
			require.Equal(t, tt.want, result.KeyDebits[0].AmountDecimal.String())
			require.Equal(t, tt.unverified, result.KeyDebits[0].Unverified)
			require.Equal(t, upMonFloat(0), result.KeyDebits[1].Amount)
			require.Equal(t, tt.lookups, lookups.Load())
			if tt.unverified {
				next := refresh.collect(ctx, channel, "")
				require.NotNil(t, next.Costs)
				require.Equal(t, "0.4200341234567", next.Costs.TodayCostDecimal.String())
				require.Len(t, next.KeyDebits, 2)
				require.Equal(t, "0.4200341234567", next.KeyDebits[0].AmountDecimal.String())
				require.Equal(t, int32(2), lookups.Load())
			}

			debit, err := (&upMonSub2APIConnector{}).GetKeyDebit(ctx, &cfg, &UpMonSession{}, 101, day, day, "UTC")
			require.NoError(t, err)
			require.Equal(t, tt.raw, debit.AmountDecimal.String())
			require.False(t, debit.Unverified)
		})
	}
}
