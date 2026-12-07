package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 测试用心跳间隔：生产默认 5s，测试把它压到 20ms 以便 1s 内观察多拍。
const testImageKeepaliveInterval = 20 * time.Millisecond

// 闸门关闭期间等待心跳的预算（验收要求：1 秒内至少读到 2 条注释帧）。
const testImageKeepaliveBudget = 1 * time.Second

// 放行上游后等待业务帧与 EOF 的预算。
const testImageBusinessBudget = 15 * time.Second

// gate 是一次性放行闸门，open 可重复调用且并发安全。
type gate struct {
	once sync.Once
	ch   chan struct{}
}

func newGate() *gate { return &gate{ch: make(chan struct{})} }

func (g *gate) open() {
	if g == nil {
		return
	}
	g.once.Do(func() { close(g.ch) })
}

// gatedImageUpstream 是 HTTPUpstream 的受控替身：headerGate 卡住 DoWithTLS
// 模拟“等响应头”，bodyGate 卡住第一次 Read 模拟“等响应体”，并在等待过程中
// 监听 req.Context().Done() 以便观察客户端取消。不需要任何线上凭据。
type gatedImageUpstream struct {
	headerGate *gate
	bodyGate   *gate
	body       string
	err        error

	cancelled  chan struct{}
	cancelOnce sync.Once
	mu         sync.Mutex
	calls      int
}

func (u *gatedImageUpstream) markCancelled() {
	if u.cancelled == nil {
		return
	}
	u.cancelOnce.Do(func() { close(u.cancelled) })
}

func (u *gatedImageUpstream) bumpCalls() {
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
}

func (u *gatedImageUpstream) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *gatedImageUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	return u.DoWithTLS(req, proxyURL, accountID, accountConcurrency, nil)
}

func (u *gatedImageUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.bumpCalls()

	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	if u.headerGate != nil {
		select {
		case <-u.headerGate.ch:
		case <-ctx.Done():
			u.markCancelled()
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		u.markCancelled()
		return nil, err
	}
	if u.err != nil {
		return nil, u.err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       &gatedBody{gate: u.bodyGate, ctx: ctx, data: []byte(u.body), onCancel: u.markCancelled},
	}, nil
}

// gatedBody 在闸门放行前不返回任何字节，模拟上游“已回头、正文长时间为空”。
type gatedBody struct {
	gate     *gate
	ctx      context.Context
	data     []byte
	pos      int
	onCancel func()
}

func (b *gatedBody) Read(p []byte) (int, error) {
	if b.gate != nil {
		select {
		case <-b.gate.ch:
		case <-b.ctx.Done():
			if b.onCancel != nil {
				b.onCancel()
			}
			return 0, b.ctx.Err()
		}
	}
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func (b *gatedBody) Close() error { return nil }

// sseEvent 是逐行读取的结果，err 与 line 走同一个通道避免 EOF 竞态。
type sseEvent struct {
	line string
	err  error
}

type sseStream struct {
	ch chan sseEvent
}

func openSSEStream(body io.Reader) *sseStream {
	s := &sseStream{ch: make(chan sseEvent, 4096)}
	go func() {
		r := bufio.NewReader(body)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				s.ch <- sseEvent{line: strings.TrimRight(line, "\r\n")}
			}
			if err != nil {
				s.ch <- sseEvent{err: err}
				return
			}
		}
	}()
	return s
}

func (s *sseStream) nextWithin(d time.Duration) (string, error, bool) {
	if d <= 0 {
		return "", nil, false
	}
	select {
	case ev := <-s.ch:
		return ev.line, ev.err, true
	case <-time.After(d):
		return "", nil, false
	}
}

// mustDataEvent 跳过注释帧与空行，直到取到指定 type 的 data 事件。
func (s *sseStream) mustDataEvent(t *testing.T, d time.Duration, wantType string) TestEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		line, err, ok := s.nextWithin(time.Until(deadline))
		require.True(t, ok, "等待 %q 事件超时", wantType)
		require.NoError(t, err, "等待 %q 事件时流已结束", wantType)
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "data:") {
			continue
		}
		var ev TestEvent
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(trimmed, "data:")), &ev))
		if ev.Type == wantType {
			return ev
		}
	}
}

// drainAfter 收集 release 之后直到 EOF 的所有行，返回数据事件与注释帧数量。
func (s *sseStream) drainAfter(t *testing.T, d time.Duration) ([]TestEvent, int, error) {
	t.Helper()
	deadline := time.Now().Add(d)
	var events []TestEvent
	comments := 0
	for {
		line, err, ok := s.nextWithin(time.Until(deadline))
		if err != nil {
			return events, comments, err
		}
		require.True(t, ok, "等待流结束时超时（已收 %d 个 data 事件）", len(events))
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, ":"):
			comments++
		case strings.HasPrefix(trimmed, "data:"):
			var ev TestEvent
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(trimmed, "data:")), &ev))
			events = append(events, ev)
		}
	}
}

// syntheticImagePNG 生成确定性的合成 PNG（512x512 伪随机像素），用于验证
// image 帧的 mime、base64 可解码与真实像素尺寸，不依赖任何外部素材。
func syntheticImagePNG(t *testing.T) (string, int, int) {
	t.Helper()
	const w, h = 512, 512
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var seed uint32 = 0x5eed1234
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			seed = seed*1664525 + 1013904223
			img.SetRGBA(x, y, color.RGBA{R: uint8(seed >> 24), G: uint8(seed >> 16), B: uint8(seed >> 8), A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return base64.StdEncoding.EncodeToString(buf.Bytes()), w, h
}

func newImageTestAccount() *Account {
	return &Account{
		ID:          231,
		Name:        "集成站_Image",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "test-api-key"},
	}
}

func newImageTestServer(t *testing.T, up *gatedImageUpstream) (*httptest.Server, *http.Client) {
	t.Helper()
	svc := &AccountTestService{
		httpUpstream:                     up,
		cfg:                              &config.Config{},
		openAIImageTestKeepaliveInterval: testImageKeepaliveInterval,
	}
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/test", func(c *gin.Context) {
		_ = svc.testOpenAIImageAPIKey(c, c.Request.Context(), newImageTestAccount(), "gpt-image-2.6-flare", "draw a cat")
	})
	srv := httptest.NewServer(router)
	client := srv.Client()
	client.Timeout = 60 * time.Second
	return srv, client
}

// waitForImageHeartbeats 在闸门关闭期间要求 1s 内至少读到 2 条 SSE 注释帧。
func waitForImageHeartbeats(t *testing.T, stream *sseStream) int {
	t.Helper()
	beats := 0
	deadline := time.Now().Add(testImageKeepaliveBudget)
	for beats < 2 {
		line, err, ok := stream.nextWithin(time.Until(deadline))
		require.True(t, ok, "上游静默 %s 内只收到 %d 条 SSE 注释心跳帧", testImageKeepaliveBudget, beats)
		require.NoError(t, err, "上游静默期间流被提前关闭")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ":") {
			beats++
			continue
		}
		if strings.HasPrefix(trimmed, "data:") {
			t.Fatalf("上游静默期间出现了业务帧而不是心跳注释帧: %q", line)
		}
	}
	return beats
}

// TestAccountTestImageAPIKeyKeepaliveCoversUpstreamSilence 是本次修复的主回归：
// 真实 httptest.Server(gin.New()) + 真实 HTTP 客户端走 admin 测试入口，上游
// “等响应头”和“等响应体”两段零字节空档里都必须有 SSE 注释心跳，放行后依次拿到
// 可解码的 image 帧、test_complete.success 与正常 EOF，且业务帧之间不再有心跳。
func TestAccountTestImageAPIKeyKeepaliveCoversUpstreamSilence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pngB64, pngW, pngH := syntheticImagePNG(t)

	cases := []struct {
		name       string
		headerGate bool
		bodyGate   bool
	}{
		{name: "waiting_response_headers", headerGate: true},
		{name: "waiting_response_body", bodyGate: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &gatedImageUpstream{
				body: `{"data":[{"b64_json":"` + pngB64 + `","revised_prompt":"draw a cat"}]}`,
			}
			if tc.headerGate {
				up.headerGate = newGate()
			}
			if tc.bodyGate {
				up.bodyGate = newGate()
			}

			srv, client := newImageTestServer(t, up)
			defer srv.Close()
			// LIFO：先放行上游再关服务器，避免 Close 卡在未完成的 handler 上。
			defer func() {
				up.headerGate.open()
				up.bodyGate.open()
			}()

			req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/admin/accounts/231/test", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() {
				if err := resp.Body.Close(); err != nil {
					t.Errorf("close response body: %v", err)
				}
			}()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

			stream := openSSEStream(resp.Body)
			start := stream.mustDataEvent(t, 5*time.Second, "test_start")
			require.Equal(t, "gpt-image-2.6-flare", start.Model)

			beats := waitForImageHeartbeats(t, stream)
			t.Logf("上游静默期内收到 %d 条 SSE 注释心跳", beats)

			up.headerGate.open()
			up.bodyGate.open()

			events, comments, streamErr := stream.drainAfter(t, testImageBusinessBudget)
			require.ErrorIs(t, streamErr, io.EOF, "终态之后必须是正常 EOF")
			require.Zero(t, comments, "停拍之后不得再混入心跳注释帧")

			var imageEvent, completeEvent *TestEvent
			for i := range events {
				switch events[i].Type {
				case "image":
					imageEvent = &events[i]
				case "test_complete":
					completeEvent = &events[i]
				case "error":
					t.Fatalf("正常路径不应出现 error 帧: %s", events[i].Error)
				}
			}
			require.NotNil(t, imageEvent, "未收到 image 帧")
			require.NotNil(t, completeEvent, "未收到 test_complete 终态帧")
			require.True(t, completeEvent.Success, "test_complete 必须 success=true")

			require.Equal(t, "image/png", imageEvent.MimeType)
			const dataURLPrefix = "data:image/png;base64,"
			require.True(t, strings.HasPrefix(imageEvent.ImageURL, dataURLPrefix),
				"image 帧不是 data:image/png;base64 形式: %.32s", imageEvent.ImageURL)
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(imageEvent.ImageURL, dataURLPrefix))
			require.NoError(t, err)
			decoded, format, err := image.Decode(bytes.NewReader(raw))
			require.NoError(t, err, "image 帧 base64 无法解码为图片")
			require.Equal(t, "png", format)
			require.Equal(t, pngW, decoded.Bounds().Dx())
			require.Equal(t, pngH, decoded.Bounds().Dy())
			t.Logf("image 帧 %d B（data URL %d B），解码尺寸 %dx%d", len(raw), len(imageEvent.ImageURL), decoded.Bounds().Dx(), decoded.Bounds().Dy())

			require.Equal(t, 1, up.callCount(), "一次测试只能发一发上游请求")
		})
	}
}

// TestAccountTestImageAPIKeyKeepaliveKeepsStreamAliveOnUpstreamError 覆盖
// “等待响应头期间上游报错”：心跳先撑住空档，放行后必须拿到 in-band error 帧
// 然后 EOF，且不得出现 test_complete 假成功。
func TestAccountTestImageAPIKeyKeepaliveKeepsStreamAliveOnUpstreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	up := &gatedImageUpstream{
		headerGate: newGate(),
		err:        errors.New("dial tcp 126.12.71.40:443: connect: connection reset by peer"),
	}

	srv, client := newImageTestServer(t, up)
	defer srv.Close()
	defer up.headerGate.open()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/admin/accounts/231/test", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	stream := openSSEStream(resp.Body)
	stream.mustDataEvent(t, 5*time.Second, "test_start")
	beats := waitForImageHeartbeats(t, stream)
	t.Logf("上游静默期内收到 %d 条 SSE 注释心跳", beats)

	up.headerGate.open()
	events, _, streamErr := stream.drainAfter(t, testImageBusinessBudget)
	require.ErrorIs(t, streamErr, io.EOF)

	var sawError bool
	for _, ev := range events {
		require.NotEqual(t, "test_complete", ev.Type, "上游失败后不得发 test_complete 假成功")
		if ev.Type == "error" {
			sawError = true
			require.Contains(t, ev.Error, "Request failed:")
			t.Logf("error 帧: %s", ev.Error)
		}
	}
	require.True(t, sawError, "上游失败必须回 in-band error 帧")
	require.Equal(t, 1, up.callCount())
}

// TestAccountTestImageAPIKeyKeepaliveStopsOnClientCancel 覆盖客户端取消：
// 闸门期间取消下游 ctx，上游必须观察到取消、handler 必须在期限内返回。
func TestAccountTestImageAPIKeyKeepaliveStopsOnClientCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	up := &gatedImageUpstream{
		bodyGate:  newGate(),
		body:      `{"data":[{"b64_json":"aGVsbG8="}]}`,
		cancelled: make(chan struct{}),
	}

	handlerDone := make(chan struct{})
	svc := &AccountTestService{
		httpUpstream:                     up,
		cfg:                              &config.Config{},
		openAIImageTestKeepaliveInterval: testImageKeepaliveInterval,
	}
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/test", func(c *gin.Context) {
		defer close(handlerDone)
		_ = svc.testOpenAIImageAPIKey(c, c.Request.Context(), newImageTestAccount(), "gpt-image-2.6-flare", "draw a cat")
	})
	srv := httptest.NewServer(router)

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/admin/accounts/231/test", nil)
	require.NoError(t, err)
	client := srv.Client()
	client.Timeout = 60 * time.Second

	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	stream := openSSEStream(resp.Body)
	stream.mustDataEvent(t, 5*time.Second, "test_start")
	waitForImageHeartbeats(t, stream)

	cancel()

	select {
	case <-up.cancelled:
	case <-time.After(testImageKeepaliveBudget):
		t.Fatal("客户端取消后 1s 内上游未观察到 ctx 取消")
	}
	require.NoError(t, resp.Body.Close())

	select {
	case <-handlerDone:
	case <-time.After(20 * time.Second):
		t.Fatal("客户端取消后 handler 未在期限内返回（心跳或读上游卡死）")
	}
	srv.Close()
	require.Equal(t, 1, up.callCount())
}

// TestAccountTestImageKeepaliveSkipsBackgroundRecorder 覆盖后台内存 recorder：
// 后台定时测试没有网络对端，不得写入心跳注释帧（输出字节保持原样）。
func TestAccountTestImageKeepaliveSkipsBackgroundRecorder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/1/test", nil)
	c.Set(accountTestBackgroundKey, true)

	svc := &AccountTestService{openAIImageTestKeepaliveInterval: 5 * time.Millisecond}
	stop := svc.startOpenAIImageTestKeepalive(c)
	defer stop()

	time.Sleep(80 * time.Millisecond)
	require.Empty(t, rec.Body.String(), "后台 recorder 不应写入 SSE 注释心跳")
}
