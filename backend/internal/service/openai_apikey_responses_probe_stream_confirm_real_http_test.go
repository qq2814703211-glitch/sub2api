package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// realHTTPUpstream 真的把请求打到 httptest 服务上（真 socket 往返），
// 用来证明探测的两次请求在真实 HTTP 语义下也成立，而不只是在 mock 结构体里。
type realHTTPUpstream struct {
	client *http.Client

	mu       sync.Mutex
	requests []*http.Request
	bodies   [][]byte
}

func (u *realHTTPUpstream) roundTrip(req *http.Request) (*http.Response, error) {
	u.mu.Lock()
	u.requests = append(u.requests, req)
	u.mu.Unlock()

	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.bodies = append(u.bodies, b)
		u.mu.Unlock()
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	return u.client.Do(req)
}

func (u *realHTTPUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.roundTrip(req)
}

func (u *realHTTPUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.roundTrip(req)
}

// realHTTPClient 走 httptest 的明文 HTTP，探测本身是 http://（URLAllowlist 关闭时允许）。
func TestResponsesProbe_RealHTTPRoundTrip_MDKJShape(t *testing.T) {
	var (
		mu        sync.Mutex
		callIndex int
		bodies    [][]byte
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()

		mu.Lock()
		_ = callIndex
		callIndex++
		bodies = append(bodies, body)
		mu.Unlock()

		require.Equal(t, "/v1/responses", r.URL.Path)
		require.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))
		require.Equal(t, "required", gjson.GetBytes(body, "tool_choice").String())

		if !gjson.GetBytes(body, "stream").Bool() {
			// 非流式：mdkj 形态，忽略 tool_choice，只回一条 message。
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, mdkjUnaryIgnoresToolChoice)
			return
		}

		// 流式：同一上游真给 function_call。
		require.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, mdkjStreamFunctionCall)
	}))
	defer server.Close()

	account := Account{
		ID:          4201,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Name:        "mdkj-probe",
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": server.URL + "/v1",
		},
	}
	updateCalls := make(chan map[string]any, 1)
	repo := &snapshotUpdateAccountRepo{
		stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}},
		updateExtraCalls:      updateCalls,
	}
	upstream := &realHTTPUpstream{client: server.Client()}
	svc := &AccountTestService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg: &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{
			Enabled:           false,
			AllowInsecureHTTP: true,
		}}},
	}

	svc.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), account.ID)

	select {
	case updates := <-updateCalls:
		require.Equal(t, true, updates[openai_compat.ExtraKeyResponsesSupported],
			"非流式被 shim 吞掉 tools、流式给出 function_call 时必须落标 true")
	default:
		t.Fatal("流式补探明确拿到 function_call，必须落标，不能保持 unknown")
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 2, "应恰好两次真实 HTTP 往返（首探 + 流式补探）")
	require.False(t, gjson.GetBytes(bodies[0], "stream").Bool())
	require.True(t, gjson.GetBytes(bodies[1], "stream").Bool())

	// 两次请求除 stream 外其它字段完全一致（同 model/tools/tool_choice/预算）。
	firstJSON, err := sjson.DeleteBytes(bodies[0], "stream")
	require.NoError(t, err)
	secondJSON, err := sjson.DeleteBytes(bodies[1], "stream")
	require.NoError(t, err)
	require.JSONEq(t, string(firstJSON), string(secondJSON))
}
