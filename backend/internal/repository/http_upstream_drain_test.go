package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

// 既有契约（保留）：只有 keep-alive 注释帧（": ping"）而没有真实载荷时，
// 客户端离开后的排空预算不得被延长——否则死流能靠空转 ping 无限占用容量租约。
func TestHTTPUpstreamDrainContinuousPingsCannotExtendBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, ": ping\n\n")
				_ = http.NewResponseController(w).Flush()
			}
		}
	}))
	defer srv.Close()
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	req, err := http.NewRequestWithContext(pkghttputil.DetachUpstreamContext(client), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := doUpstreamRequest(srv.Client(), req, 40*time.Millisecond)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	cancelClient()
	started := time.Now()
	body, err := io.ReadAll(resp.Body)
	require.Error(t, err)
	require.Contains(t, string(body), ": ping")
	require.Less(t, time.Since(started), time.Second)
}

func TestHTTPUpstreamDrainPreservesLateTerminalUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	req, err := http.NewRequestWithContext(pkghttputil.DetachUpstreamContext(client), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := doUpstreamRequest(srv.Client(), req, 200*time.Millisecond)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	cancelClient()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(body), "output_tokens\":7") && strings.Contains(string(body), "message_stop"))
}

// TestHTTPUpstreamDrainIdleWindowKeepsLongStreamAfterClientGone 是生产形态的端到端
// 复现：客户端离开后上游仍在持续生成（真实 SSE data: 载荷），尾部 usage chunk
// 必须读完，不能按「客户端断开后固定总预算」一刀切掉。
//
// 生产向量（2026-12-08 grok-4.6 account 554，真实上游行）：客户端在约 31 分钟处
// 断开，上游继续生成到 duration=2715085ms 才发出 usage
// {input=64, cache_read=3200, output=496730}。旧的总预算语义下这段读取被 cancel，
// usage 永远拿不到 —— 站内只能落 0/0/0，输出缺口 58.4% 的主体即来自这批请求。
func TestHTTPUpstreamDrainIdleWindowKeepsLongStreamAfterClientGone(t *testing.T) {
	usageChunk := "data: {\"id\":\"xai-1\",\"choices\":[],\"usage\":{\"input_tokens\":64,\"output_tokens\":496730,\"cache_read_tokens\":3200,\"total_tokens\":496794}}\n\ndata: [DONE]\n\n"
	var started sync.Once
	releaseUpstream := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		started.Do(func() { close(releaseUpstream) })
		// 客户端离开后仍持续出流：总时长远超空闲预算，但每次载荷间隔都在预算内。
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for i := 0; i < 12; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
				_ = http.NewResponseController(w).Flush()
			}
		}
		_, _ = io.WriteString(w, usageChunk)
		_ = http.NewResponseController(w).Flush()
	}))
	defer srv.Close()

	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	req, err := http.NewRequestWithContext(pkghttputil.DetachUpstreamContext(client), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	// 空闲预算 60ms << 总时长约 180ms：总预算语义下必然被切断。
	resp, err := doUpstreamRequest(srv.Client(), req, 60*time.Millisecond)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	<-releaseUpstream
	cancelClient() // 客户端在此刻离开，上游继续出流到 usage。

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), `"output_tokens":496730`)
	require.Contains(t, string(body), `"cache_read_tokens":3200`)
	require.Contains(t, string(body), "[DONE]")
}
