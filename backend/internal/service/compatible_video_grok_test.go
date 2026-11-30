//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCompatibleVideoGrokMediaEndpointMapping(t *testing.T) {
	require.Equal(t, GrokMediaEndpointVideosGenerations, compatibleVideoGrokMediaEndpoint(CompatibleVideoEndpointCreate))
	require.Equal(t, GrokMediaEndpointVideoStatus, compatibleVideoGrokMediaEndpoint(CompatibleVideoEndpointStatus))
	// Anything else must fail loudly instead of inventing a vendor URL.
	for _, endpoint := range []GrokMediaEndpoint{GrokMediaEndpointImagesGenerations, GrokMediaEndpointVideosEdits, SeedanceEndpointCreate, ""} {
		require.Empty(t, compatibleVideoGrokMediaEndpoint(endpoint), string(endpoint))
	}
}

func TestCompatibleVideoNativeTaskID(t *testing.T) {
	require.Equal(t, "task-9", CompatibleVideoNativeTaskID(CompatibleVideoTaskKey("task-9")))
	// A bare id round-trips so the plural /v1/videos/{id} routes keep working.
	require.Equal(t, "task-9", CompatibleVideoNativeTaskID("task-9"))
	require.Equal(t, "task-9", CompatibleVideoNativeTaskID("  compat-video:task-9  "))
	require.Empty(t, CompatibleVideoNativeTaskID(CompatibleVideoTaskKey("")))
}

func TestPromoteCompatibleVideoReferenceImage(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "first reference image becomes image_url",
			body: `{"model":"grok-imagine-video","prompt":"waves","referenceImages":["https://ref.test/a.png","https://ref.test/b.png"]}`,
			want: `{"model":"grok-imagine-video","prompt":"waves","image_url":"https://ref.test/a.png"}`,
		},
		{
			name: "object shaped reference image is read from url",
			body: `{"model":"grok-imagine-video","prompt":"waves","referenceImages":[{"url":"https://ref.test/a.png"}]}`,
			want: `{"model":"grok-imagine-video","prompt":"waves","image_url":"https://ref.test/a.png"}`,
		},
		{
			name: "object shaped reference image is read from image_url",
			body: `{"model":"grok-imagine-video","prompt":"waves","referenceImages":[{"image_url":"https://ref.test/a.png"}]}`,
			want: `{"model":"grok-imagine-video","prompt":"waves","image_url":"https://ref.test/a.png"}`,
		},
		{
			name: "empty leading entry falls through to the next usable one",
			body: `{"model":"grok-imagine-video","referenceImages":["","https://ref.test/b.png"]}`,
			want: `{"model":"grok-imagine-video","image_url":"https://ref.test/b.png"}`,
		},
		{
			name: "explicit image wins",
			body: `{"model":"grok-imagine-video","image":{"url":"https://ref.test/keep.png","type":"image_url"},"referenceImages":["https://ref.test/a.png"]}`,
			want: `{"model":"grok-imagine-video","image":{"url":"https://ref.test/keep.png","type":"image_url"},"referenceImages":["https://ref.test/a.png"]}`,
		},
		{
			name: "explicit image_url wins",
			body: `{"model":"grok-imagine-video","image_url":"https://ref.test/keep.png","referenceImages":["https://ref.test/a.png"]}`,
			want: `{"model":"grok-imagine-video","image_url":"https://ref.test/keep.png","referenceImages":["https://ref.test/a.png"]}`,
		},
		{
			name: "no reference images leaves the body untouched",
			body: `{"model":"grok-imagine-video","prompt":"waves"}`,
			want: `{"model":"grok-imagine-video","prompt":"waves"}`,
		},
		{
			name: "empty array leaves the body untouched",
			body: `{"model":"grok-imagine-video","referenceImages":[]}`,
			want: `{"model":"grok-imagine-video","referenceImages":[]}`,
		},
		{
			name: "array without a usable url leaves the body untouched",
			body: `{"model":"grok-imagine-video","referenceImages":["",""]}`,
			want: `{"model":"grok-imagine-video","referenceImages":["",""]}`,
		},
		{
			name: "a record instead of an array is ignored",
			body: `{"model":"grok-imagine-video","referenceImages":{"url":"https://ref.test/a.png"}}`,
			want: `{"model":"grok-imagine-video","referenceImages":{"url":"https://ref.test/a.png"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.JSONEq(t, tt.want, string(promoteCompatibleVideoReferenceImage([]byte(tt.body))))
		})
	}

	t.Run("invalid json is returned unchanged", func(t *testing.T) {
		require.Equal(t, `{"model":`, string(promoteCompatibleVideoReferenceImage([]byte(`{"model":`))))
	})
	t.Run("empty body is returned unchanged", func(t *testing.T) {
		require.Empty(t, promoteCompatibleVideoReferenceImage(nil))
	})
}

func compatibleVideoGrokTestAccount() *Account {
	return &Account{
		ID:          701,
		Name:        "grok-video-relay",
		Platform:    PlatformGrok,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "grok-key",
			"base_url": "https://xai.test/v1",
		},
	}
}

func TestForwardCompatibleVideoAsGrokMediaCreate(t *testing.T) {
	t.Setenv(xai.EnvAllowUnsafeURLOverrides, "true")
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := []byte(`{"model":"grok-imagine-video","prompt":"waves","referenceImages":["https://ref.test/first.png","https://ref.test/second.png"]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/video/generations", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "Xai-Request-Id": []string{"xai-video-create"}},
		Body:       io.NopCloser(strings.NewReader(`{"request_id":"video-task-701","status":"pending"}`)),
	}}
	svc := &OpenAIGatewayService{httpUpstream: upstream}

	result, err := svc.ForwardCompatibleVideoAsGrokMedia(context.Background(), c, compatibleVideoGrokTestAccount(), CompatibleVideoEndpointCreate, "", body, "application/json")
	require.NoError(t, err)
	require.NotNil(t, result)

	// Native xAI video create endpoint, not the singular relay URL.
	require.Equal(t, "https://xai.test/v1/videos/generations", upstream.lastReq.URL.String())
	require.Equal(t, http.MethodPost, upstream.lastReq.Method)
	require.Equal(t, "Bearer grok-key", upstream.lastReq.Header.Get("Authorization"))
	require.Equal(t, "https://ref.test/first.png", gjson.GetBytes(upstream.lastBody, "image_url").String())
	require.Equal(t, gjson.String, gjson.GetBytes(upstream.lastBody, "image_url").Type)
	require.False(t, gjson.GetBytes(upstream.lastBody, "referenceImages").Exists())
	require.Equal(t, "grok-imagine-video", gjson.GetBytes(upstream.lastBody, "model").String())

	// The bare upstream task id stays the response id: the native claim and the
	// plural content route must key on the same value.
	require.Equal(t, "video-task-701", result.ResponseID)
	require.Equal(t, "grok-imagine-video", result.BillingModel)
	// Create is deferred so the handler can persist the billing snapshot first.
	require.Equal(t, http.StatusOK, result.DeferredHTTPStatus)
	require.JSONEq(t, `{"request_id":"video-task-701","status":"pending"}`, string(result.DeferredHTTPBody))
	require.Zero(t, recorder.Body.Len())
}

func TestForwardCompatibleVideoAsGrokMediaStatusStripsTaskKeyPrefix(t *testing.T) {
	t.Setenv(xai.EnvAllowUnsafeURLOverrides, "true")
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/video/generations/video-task-701", nil)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"status":"done","video":{"url":"https://xai.test/v1/videos/video-task-701/content","duration":6}}`)),
	}}
	svc := &OpenAIGatewayService{httpUpstream: upstream}

	result, err := svc.ForwardCompatibleVideoAsGrokMedia(context.Background(), c, compatibleVideoGrokTestAccount(), CompatibleVideoEndpointStatus, CompatibleVideoTaskKey("video-task-701"), nil, "")
	require.NoError(t, err)
	require.NotNil(t, result)

	// The compat-video: namespace must never reach the upstream path.
	require.Equal(t, "https://xai.test/v1/videos/video-task-701", upstream.lastReq.URL.String())
	require.Equal(t, http.MethodGet, upstream.lastReq.Method)
	require.NotContains(t, upstream.lastReq.URL.Path, "compat-video")
	require.Nil(t, upstream.lastReq.Body)

	// Native done+url observation is billable.
	require.Equal(t, 1, result.VideoCount)
	require.Equal(t, "done", result.VideoStatus)
	// The returned content URL keeps the bare task id too: a prefixed id here
	// would hand the client a /v1/videos/compat-video:<id>/content 404.
	require.Equal(t, "/v1/videos/video-task-701/content", gjson.GetBytes(recorder.Body.Bytes(), "video.url").String())
	// Status responses are written straight through.
	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, gjson.ValidBytes(recorder.Body.Bytes()))
	require.Equal(t, "done", gjson.GetBytes(recorder.Body.Bytes(), "status").String())
}

func TestForwardCompatibleVideoAsGrokMediaRejections(t *testing.T) {
	t.Setenv(xai.EnvAllowUnsafeURLOverrides, "true")
	gin.SetMode(gin.TestMode)

	svc := &OpenAIGatewayService{httpUpstream: &httpUpstreamRecorder{}}
	account := compatibleVideoGrokTestAccount()

	for _, tt := range []struct {
		name     string
		endpoint GrokMediaEndpoint
		taskID   string
	}{
		{name: "empty task id", endpoint: CompatibleVideoEndpointStatus, taskID: CompatibleVideoTaskKey("")},
		{name: "path traversal task id", endpoint: CompatibleVideoEndpointStatus, taskID: CompatibleVideoTaskKey("../secret")},
		{name: "unknown endpoint", endpoint: GrokMediaEndpointImagesGenerations},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/video/generations/x", nil)
			_, err := svc.ForwardCompatibleVideoAsGrokMedia(context.Background(), c, account, tt.endpoint, tt.taskID, nil, "")
			require.Error(t, err)
		})
	}
}
