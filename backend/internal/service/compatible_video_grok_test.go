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
			// The explicit field wins, but the array is still not part of the
			// native xAI video schema: it is dropped next to the chosen image.
			name: "explicit image wins and the array is dropped",
			body: `{"model":"grok-imagine-video","image":{"url":"https://ref.test/keep.png","type":"image_url"},"referenceImages":["https://ref.test/a.png"]}`,
			want: `{"model":"grok-imagine-video","image":{"url":"https://ref.test/keep.png","type":"image_url"}}`,
		},
		{
			name: "explicit image_url wins and the array is dropped",
			body: `{"model":"grok-imagine-video","image_url":"https://ref.test/keep.png","referenceImages":["https://ref.test/a.png"]}`,
			want: `{"model":"grok-imagine-video","image_url":"https://ref.test/keep.png"}`,
		},
		{
			name: "explicit image with an empty array keeps the image",
			body: `{"image_url":"https://ref.test/keep.png","referenceImages":[]}`,
			want: `{"image_url":"https://ref.test/keep.png"}`,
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

func TestRewriteCompatibleVideoRequestModel(t *testing.T) {
	body := `{"model":"my-video","prompt":"waves","referenceImages":["https://ref.test/a.png"]}`
	rewritten := string(RewriteCompatibleVideoRequestModel([]byte(body), " grok-imagine-video "))
	require.Equal(t, "grok-imagine-video", gjson.Get(rewritten, "model").String())
	// Everything else in the body survives the rewrite.
	require.Equal(t, "waves", gjson.Get(rewritten, "prompt").String())
	require.Len(t, gjson.Get(rewritten, "referenceImages").Array(), 1)

	// Nothing to do: identical model, empty upstream model, invalid json.
	same := `{"model":"grok-imagine-video"}`
	require.Equal(t, same, string(RewriteCompatibleVideoRequestModel([]byte(same), "grok-imagine-video")))
	require.Equal(t, same, string(RewriteCompatibleVideoRequestModel([]byte(same), "  ")))
	require.Equal(t, `{"model":`, string(RewriteCompatibleVideoRequestModel([]byte(`{"model":`), "grok-imagine-video")))
}

func TestAdaptCompatibleVideoCreateResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "request_id is mirrored into id and kept",
			body: `{"request_id":"video-task-1","status":"pending"}`,
			want: `{"request_id":"video-task-1","status":"pending","id":"video-task-1"}`,
		},
		{
			name: "an upstream id is never overwritten",
			body: `{"id":"upstream-id","request_id":"video-task-1"}`,
			want: `{"id":"upstream-id","request_id":"video-task-1"}`,
		},
		{
			name: "no task id at all leaves the body untouched",
			body: `{"status":"pending"}`,
			want: `{"status":"pending"}`,
		},
		{
			name: "other envelope fields survive",
			body: `{"request_id":"video-task-1","status":"pending","model":"grok-imagine-video"}`,
			want: `{"request_id":"video-task-1","status":"pending","model":"grok-imagine-video","id":"video-task-1"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.JSONEq(t, tt.want, string(adaptCompatibleVideoCreateResponse([]byte(tt.body))))
		})
	}

	require.Equal(t, `{"request_id":`, string(adaptCompatibleVideoCreateResponse([]byte(`{"request_id":`))))
	require.Equal(t, `[1,2]`, string(adaptCompatibleVideoCreateResponse([]byte(`[1,2]`))))
	require.Empty(t, adaptCompatibleVideoCreateResponse(nil))
}

func TestAdaptCompatibleVideoStatusResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			// Official xAI success: done + video.url, projected onto the protocol's
			// completed + data[0].url, keeping video in place.
			name: "done becomes completed and the artifact is mirrored into data",
			body: `{"status":"done","video":{"url":"/v1/videos/video-task-1/content","duration":8},"model":"grok-imagine-video"}`,
			want: `{"status":"completed","video":{"url":"/v1/videos/video-task-1/content","duration":8},"model":"grok-imagine-video","data":[{"url":"/v1/videos/video-task-1/content"}]}`,
		},
		{
			name: "succeeded becomes completed",
			body: `{"status":"succeeded","video":{"url":"/v1/videos/video-task-1/content"}}`,
			want: `{"status":"completed","video":{"url":"/v1/videos/video-task-1/content"},"data":[{"url":"/v1/videos/video-task-1/content"}]}`,
		},
		{
			name: "pending is already a protocol word and stays",
			body: `{"status":"pending"}`,
			want: `{"status":"pending"}`,
		},
		{
			name: "failed stays failed",
			body: `{"status":"failed","error":{"code":"invalid_argument"}}`,
			want: `{"status":"failed","error":{"code":"invalid_argument"}}`,
		},
		{
			name: "expired projects onto failed",
			body: `{"status":"expired"}`,
			want: `{"status":"failed"}`,
		},
		{
			name: "an unmapped status word is passed through rather than guessed",
			body: `{"status":"queued"}`,
			want: `{"status":"queued"}`,
		},
		{
			name: "an existing data field is never overwritten",
			body: `{"status":"done","video":{"url":"/v1/videos/video-task-1/content"},"data":[{"url":"/v1/videos/external.mp4"}]}`,
			want: `{"status":"completed","video":{"url":"/v1/videos/video-task-1/content"},"data":[{"url":"/v1/videos/external.mp4"}]}`,
		},
		{
			name: "no artifact means no data field",
			body: `{"status":"done"}`,
			want: `{"status":"completed"}`,
		},
		{
			// Documented relay shape: success word completed with the artifact at
			// the top level. The status word is already protocol and data is added.
			name: "top level artifact fallback is mirrored too",
			body: `{"status":"completed","video_url":"https://cdn.test/out.mp4"}`,
			want: `{"status":"completed","video_url":"https://cdn.test/out.mp4","data":[{"url":"https://cdn.test/out.mp4"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.JSONEq(t, tt.want, string(adaptCompatibleVideoStatusResponse([]byte(tt.body))))
		})
	}

	require.Equal(t, `{"status":`, string(adaptCompatibleVideoStatusResponse([]byte(`{"status":`))))
	require.Equal(t, `[]`, string(adaptCompatibleVideoStatusResponse([]byte(`[]`))))
	require.Empty(t, adaptCompatibleVideoStatusResponse(nil))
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
	// The published envelope carries the protocol's id field, keeps request_id,
	// and nothing is written to the client yet.
	require.JSONEq(t, `{"request_id":"video-task-701","status":"pending","id":"video-task-701"}`, string(result.DeferredHTTPBody))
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
	// Status responses are written straight through, with the protocol shape.
	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, gjson.ValidBytes(recorder.Body.Bytes()))
	sent := recorder.Body.Bytes()
	require.Equal(t, "completed", gjson.GetBytes(sent, "status").String())
	require.Equal(t, "/v1/videos/video-task-701/content", gjson.GetBytes(sent, "video.url").String())
	require.Equal(t, "/v1/videos/video-task-701/content", gjson.GetBytes(sent, "data.0.url").String())
	require.Equal(t, gjson.Number, gjson.GetBytes(sent, "video.duration").Type)
}

// The plural /v1/videos endpoints are a different public contract: the envelope
// adapter is never installed there, so their responses must stay byte-identical.
func TestForwardGrokMediaPluralKeepsNativeEnvelope(t *testing.T) {
	t.Setenv(xai.EnvAllowUnsafeURLOverrides, "true")
	gin.SetMode(gin.TestMode)
	account := compatibleVideoGrokTestAccount()

	t.Run("native create keeps request_id only", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewReader([]byte(`{"model":"grok-imagine-video","prompt":"waves"}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"request_id":"video-task-1","status":"pending"}`)),
		}}
		svc := &OpenAIGatewayService{httpUpstream: upstream}

		result, err := svc.ForwardGrokMedia(context.Background(), c, account, GrokMediaEndpointVideosGenerations, "", []byte(`{"model":"grok-imagine-video","prompt":"waves"}`), "application/json")
		require.NoError(t, err)
		require.JSONEq(t, `{"request_id":"video-task-1","status":"pending"}`, string(result.DeferredHTTPBody))
		require.False(t, gjson.GetBytes(result.DeferredHTTPBody, "id").Exists())
	})

	t.Run("native status keeps done and has no data field", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/videos/video-task-1", nil)
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"status":"done","video":{"url":"https://xai.test/v1/videos/video-task-1/content","duration":8}}`)),
		}}
		svc := &OpenAIGatewayService{httpUpstream: upstream}

		_, err := svc.ForwardGrokMedia(context.Background(), c, account, GrokMediaEndpointVideoStatus, "video-task-1", nil, "")
		require.NoError(t, err)
		require.JSONEq(t,
			`{"status":"done","video":{"url":"/v1/videos/video-task-1/content","duration":8}}`,
			recorder.Body.String())
		require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "data").Exists())
	})
}

// Upstream failures are reported by the shared error path, which the envelope
// adapter never touches: the singular grok path must answer exactly like the
// plural one for the same upstream error.
func TestForwardCompatibleVideoAsGrokMediaErrorResponseUnchanged(t *testing.T) {
	t.Setenv(xai.EnvAllowUnsafeURLOverrides, "true")
	gin.SetMode(gin.TestMode)
	account := compatibleVideoGrokTestAccount()
	errorBody := `{"error":{"message":"prompt rejected","code":"invalid_argument"}}`
	newErrorUpstream := func() *httpUpstreamRecorder {
		return &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(errorBody)),
		}}
	}

	pluralRecorder := httptest.NewRecorder()
	pluralCtx, _ := gin.CreateTestContext(pluralRecorder)
	pluralCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewReader([]byte(`{"model":"grok-imagine-video","prompt":"waves"}`)))
	pluralCtx.Request.Header.Set("Content-Type", "application/json")
	pluralSvc := &OpenAIGatewayService{httpUpstream: newErrorUpstream()}
	_, pluralErr := pluralSvc.ForwardGrokMedia(context.Background(), pluralCtx, account, GrokMediaEndpointVideosGenerations, "", []byte(`{"model":"grok-imagine-video","prompt":"waves"}`), "application/json")
	require.Error(t, pluralErr)

	singularRecorder := httptest.NewRecorder()
	singularCtx, _ := gin.CreateTestContext(singularRecorder)
	singularCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/video/generations", bytes.NewReader([]byte(`{"model":"grok-imagine-video","prompt":"waves"}`)))
	singularCtx.Request.Header.Set("Content-Type", "application/json")
	singularSvc := &OpenAIGatewayService{httpUpstream: newErrorUpstream()}
	_, singularErr := singularSvc.ForwardCompatibleVideoAsGrokMedia(context.Background(), singularCtx, account, CompatibleVideoEndpointCreate, "", []byte(`{"model":"grok-imagine-video","prompt":"waves"}`), "application/json")
	require.Error(t, singularErr)

	require.Equal(t, pluralRecorder.Code, singularRecorder.Code)
	require.Equal(t, pluralRecorder.Body.String(), singularRecorder.Body.String())
	// The upstream message reaches the client; no compatible-video fields are added.
	require.Contains(t, singularRecorder.Body.String(), "prompt rejected")
	require.False(t, gjson.GetBytes(singularRecorder.Body.Bytes(), "id").Exists())
	require.False(t, gjson.GetBytes(singularRecorder.Body.Bytes(), "data").Exists())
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
