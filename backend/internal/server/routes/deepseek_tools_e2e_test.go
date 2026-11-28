package routes

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	toolSiteKey     = "fixture-site-key"
	toolProviderKey = "fixture-provider-key"
)

// Exercise the real auth middleware without persisting a last-used timestamp.
type toolKeyRepo struct{ keyBillingRouteAPIKeyRepo }

func (toolKeyRepo) UpdateLastUsed(context.Context, int64, time.Time) error { return nil }

type toolUsers struct {
	service.UserRepository
	user *service.User
}

func (u toolUsers) GetByID(context.Context, int64) (*service.User, error) { return u.user, nil }

type toolAccounts struct {
	service.AccountRepository
	groupID int64
	account service.Account
}

func (r toolAccounts) ListSchedulableByGroupIDAndPlatform(_ context.Context, groupID int64, platform string) ([]service.Account, error) {
	if groupID != r.groupID || platform != r.account.Platform {
		return nil, nil
	}
	return []service.Account{r.account}, nil
}

func (r toolAccounts) GetByID(_ context.Context, id int64) (*service.Account, error) {
	if id != r.account.ID {
		return nil, service.ErrNoAvailableAccounts
	}
	return &r.account, nil
}

type toolUsage struct {
	service.UsageLogRepository
	logs []*service.UsageLog
}

func (u *toolUsage) Create(_ context.Context, row *service.UsageLog) (bool, error) {
	u.logs = append(u.logs, row)
	return true, nil
}

type toolDebits struct {
	service.UsageBillingRepository
	commands []service.UsageBillingCommand
}

func (d *toolDebits) Apply(_ context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	d.commands = append(d.commands, *cmd)
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

type toolTransport struct {
	service.HTTPUpstream
	server *httptest.Server
}

func (u toolTransport) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if req.URL.Scheme+"://"+req.URL.Host != u.server.URL {
		return nil, fmt.Errorf("refusing non-fixture upstream: %s", req.URL.Host)
	}
	return u.server.Client().Do(req)
}

func newToolTestRouter(t *testing.T, platform string, upstream *httptest.Server) (*gin.Engine, *toolUsage, *toolDebits) {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Gateway.MaxBodySize, cfg.Gateway.TextMaxBodySize = 1<<20, 1<<20
	search, fetch, ocr, asr, tts := 10., 20., 30., 36., 1000.
	group := &service.Group{ID: 41, Status: service.StatusActive, Hydrated: true, Platform: platform, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1, SearchPricePer1k: &search, FetchPricePer1k: &fetch, OCRPricePer1kPages: &ocr, AudioSTTPricePerHour: &asr, AudioTTSPricePerMillionChars: &tts}
	user := &service.User{ID: 42, Status: service.StatusActive, Role: service.RoleUser, Balance: 10}
	key := &service.APIKey{ID: 43, User: user, UserID: user.ID, Key: toolSiteKey, Status: service.StatusActive, Group: group, GroupID: &group.ID}
	keys := service.NewAPIKeyService(&toolKeyRepo{keyBillingRouteAPIKeyRepo{apiKey: key}}, toolUsers{user: user}, &keyBillingRouteGroupRepo{group: group}, nil, nil, nil, cfg)
	accounts := toolAccounts{groupID: group.ID, account: service.Account{
		ID: 44, Platform: service.PlatformDeepseek, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		GroupIDs: []int64{group.ID}, Credentials: map[string]any{"api_key": toolProviderKey, "base_url": upstream.URL},
	}}
	usage, debits := &toolUsage{}, &toolDebits{}
	cache := service.NewBillingCacheService(nil, toolUsers{user: user}, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(cache.Stop)
	gateway := service.NewOpenAIGatewayService(accounts, usage, debits, toolUsers{user: user}, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, cache, toolTransport{server: upstream}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	// No usage worker pool: ServeHTTP returns after usage and balance writes.
	h := handler.NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), cache, keys, nil, nil, nil, nil, cfg)
	r := gin.New()
	RegisterGatewayRoutes(r, &handler.Handlers{Gateway: &handler.GatewayHandler{}, OpenAIGateway: h}, middleware.NewAPIKeyAuthMiddleware(keys, nil, cfg), keys, nil, nil, nil, nil, cfg, nil)
	return r, usage, debits
}

type toolExample struct {
	name, json, fileName, responseType, response string
	units, charge                                float64
}

func (e toolExample) request(t *testing.T, omit string) (string, []byte) {
	t.Helper()
	if e.fileName == "" {
		return "application/json", []byte(e.json)
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	if e.name == "ocr" && omit != "purpose" {
		require.NoError(t, w.WriteField("purpose", "text_recognition"))
	}
	if omit != "file" {
		part, err := w.CreateFormFile("file", e.fileName)
		require.NoError(t, err)
		if e.name == "ocr" {
			err = png.Encode(part, image.NewGray(image.Rect(0, 0, 1, 1)))
		} else {
			// Mono 8 kHz, 16-bit PCM WAVE with two samples in the data chunk.
			_, err = io.WriteString(part, "RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00\xff\x80\x00\x40")
		}
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return w.FormDataContentType(), buf.Bytes()
}

func TestDeepSeekToolsEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// One PCM sample on each side of zero: comparing the body as bytes catches
	// accidental UTF-8, JSON or base64 conversion of the audio stream.
	for _, e := range []toolExample{
		{"search", `{"query":"needle"}`, "", "application/json", `{"results":[{"title":"needle"}]}`, 1, .01},
		{"fetch", `{"url":"https://example.invalid/article"}`, "", "application/json", `{"content":"article"}`, 1, .02},
		{"ocr", "", "scan.png", "application/json", "\n" + `{"page_count":3,"pages":["one","two","three"]}`, 3, .09},
		{"asr", "", "speech.wav", "application/json", `{"text":"heard","duration_ms":2001}`, 3, .03},
		{"tts", `{"text":"好A🙂","voice_id":"tide"}`, "", "audio/pcm", "\xff\x80\x00\x40", 4, .004},
	} {
		t.Run(e.name, func(t *testing.T) {
			type scenario struct {
				name           string
				want, provider int
				omit           string
			}
			cases := []scenario{{"ok", 200, 200, ""}, {"provider_4xx", 422, 422, ""}, {"provider_5xx", 503, 503, ""}, {"non_deepseek_group", 404, 0, ""}, {"missing_key", 401, 0, ""}}
			if e.fileName != "" {
				cases = append(cases, scenario{"missing_file", 400, 0, "file"})
			}
			if e.name == "ocr" {
				cases = append(cases, scenario{"missing_purpose", 400, 0, "purpose"})
			}
			for _, s := range cases {
				t.Run(s.name, func(t *testing.T) {
					path := "/v1/tools/" + e.name
					ct, body := e.request(t, s.omit)
					var calls atomic.Int32
					up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						assert.Equal(t, http.MethodPost, r.Method)
						assert.Equal(t, path, r.URL.RequestURI())
						assert.Equal(t, "Bearer "+toolProviderKey, r.Header.Get("Authorization"))
						assert.Empty(t, r.Header.Get("x-api-key"))
						assert.Equal(t, ct, r.Header.Get("Content-Type"))
						raw, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						assert.Equal(t, body, raw)
						if s.provider == 0 {
							t.Error("local rejection contacted upstream")
							w.WriteHeader(500)
							return
						}
						if s.provider != 200 {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(s.provider)
							_, _ = io.WriteString(w, `{"error":"private-provider-diagnostic"}`)
							return
						}
						w.Header().Set("Content-Type", e.responseType)
						w.Header().Set("X-Request-ID", "fixture-"+e.name)
						_, _ = io.WriteString(w, e.response)
					}))
					t.Cleanup(up.Close)
					platform := service.PlatformDeepseek
					if s.name == "non_deepseek_group" {
						platform = service.PlatformOpenAI
					}
					r, usage, debits := newToolTestRouter(t, platform, up)
					req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
					req.Header.Set("Content-Type", ct)
					if s.name != "missing_key" {
						req.Header.Set("x-api-key", toolSiteKey)
					}
					rec := httptest.NewRecorder()
					r.ServeHTTP(rec, req)
					t.Logf("POST %s => %d content-type=%q body=%q upstream_calls=%d usage_rows=%d debit_commands=%d", path, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes(), calls.Load(), len(usage.logs), len(debits.commands))
					require.Equal(t, s.want, rec.Code)
					if s.provider == 0 {
						require.Zero(t, calls.Load())
					} else {
						require.EqualValues(t, 1, calls.Load())
					}
					if s.want != 200 {
						require.Contains(t, rec.Header().Get("Content-Type"), "application/json", "a bare Gin 404 does not prove platform gating")
						if s.name == "missing_key" {
							require.Contains(t, rec.Body.String(), "API_KEY_REQUIRED")
						}
						require.NotContains(t, rec.Body.String(), "private-provider-diagnostic")
						require.Empty(t, usage.logs)
						require.Empty(t, debits.commands)
						return
					}
					require.Contains(t, rec.Header().Get("Content-Type"), e.responseType)
					require.Equal(t, []byte(e.response), rec.Body.Bytes())
					require.Len(t, usage.logs, 1)
					u := usage.logs[0]
					require.NotNil(t, u.BillingUnits)
					require.Equal(t, "deepseek-tools-"+e.name, u.Model)
					require.Equal(t, e.units, *u.BillingUnits)
					require.InDelta(t, e.charge, u.ActualCost, 1e-9)
					require.Len(t, debits.commands, 1)
					d := debits.commands[0]
					require.InDelta(t, e.charge, d.BalanceCost, 1e-9)
					require.EqualValues(t, 42, d.UserID)
					require.EqualValues(t, 43, d.APIKeyID)
					require.EqualValues(t, 44, d.AccountID)
					t.Logf("settlement model=%s units=%g usage_cost=%g balance_debit=%g", u.Model, *u.BillingUnits, u.ActualCost, d.BalanceCost)
				})
			}
		})
	}
}
