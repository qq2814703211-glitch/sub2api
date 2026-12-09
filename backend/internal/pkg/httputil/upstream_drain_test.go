package httputil

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUpstreamDrainStartsOnlyAfterClientCancellation(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	upstream, release := NewUpstreamAttemptContext(DetachUpstreamContext(client), 30*time.Millisecond)
	defer release()
	time.Sleep(60 * time.Millisecond)
	require.NoError(t, upstream.Err())
	cancelClient()
	select {
	case <-upstream.Done():
		t.Fatal("cancelled before late usage drain window")
	case <-time.After(10 * time.Millisecond):
	}
	select {
	case <-upstream.Done():
		require.ErrorIs(t, upstream.Err(), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("drain exceeded total budget")
	}
}

func TestUpstreamDrainOverrideAndNestedDetachKeepOriginalSignal(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	parent := DetachUpstreamContext(DetachUpstreamContext(client, 20*time.Millisecond))
	upstream, release := NewUpstreamAttemptContext(parent, time.Second)
	defer release()
	cancelClient()
	select {
	case <-upstream.Done():
	case <-time.After(200 * time.Millisecond):
		t.Fatal("nested detach lost original cancellation or override")
	}
}

func TestUpstreamDrainReleaseDoesNotCancelCaller(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	upstream, release := NewUpstreamAttemptContext(DetachUpstreamContext(client), time.Second)
	release()
	release()
	require.ErrorIs(t, upstream.Err(), context.Canceled)
	require.NoError(t, client.Err())
}

// TestUpstreamDrainPayloadExtendsKeepsLateUsageReadable 锁定「客户端离开后按无载荷计时」
// 语义：客户端断开后上游仍在持续出真实 SSE 载荷，尾部 usage chunk 必须仍然读到。
//
// 背景（生产实测 2026-12-08，grok-4.6，account 554）：一批 high 推理长请求客户端在
// 约 31 分钟处断开，上游继续在服务端跑满 39~107 分钟并按全量 usage 计费
// （真实向量 in=64 / cache_read=3200 / output=496730 / duration=2715085ms），
// 而站内按「客户端断开后固定 180s 总预算」在 1859~1860s 处截断读取，拿不到
// 尾部 usage，只能落 0/0/0。总预算语义下本用例必失败（尾部 usage 被切掉）。
func TestUpstreamDrainPayloadExtendsKeepsLateUsageReadable(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	parent, parentRelease, notePayload := NewPayloadExtendedUpstreamAttemptContext(DetachUpstreamContext(client), 60*time.Millisecond)
	defer parentRelease()

	cancelClient()
	// 客户端已断开，但上游每 20ms 仍在出载荷：模拟持续生成的长流。
	for i := 0; i < 8; i++ {
		time.Sleep(20 * time.Millisecond)
		notePayload()
	}
	require.NoError(t, parent.Err(), "continuous upstream payload must keep the attempt alive past the idle window")
}

// TestUpstreamDrainPayloadExtendCancelsQuietStream 约束反面：客户端离开后上游不再
// 出载荷，空闲预算到期仍必须取消，避免把死流挂到进程生命周期。
func TestUpstreamDrainPayloadExtendCancelsQuietStream(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	upstream, release, notePayload := NewPayloadExtendedUpstreamAttemptContext(DetachUpstreamContext(client), 30*time.Millisecond)
	defer release()

	cancelClient()
	notePayload() // 单次载荷不算持续出流，之后必须按空闲超时取消。
	select {
	case <-upstream.Done():
		require.ErrorIs(t, upstream.Err(), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("idle upstream after client cancellation was not cancelled")
	}
}
