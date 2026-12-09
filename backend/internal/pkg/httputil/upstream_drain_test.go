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

// TestUpstreamCompletionWaitKeepsReadingPastDrainWindow 锁定非流式形态的语义：
// 客户端离开时不取消，而是继续读到上游正常结束，只受一道总时长上限约束。
//
// 背景（生产实测 2026-12-08，grok-4.6，非流式，全量 15,168 行直接回读）：站内非流式
// 记录的 duration_ms 最大值恒为 1,355,412ms 且没有一行超过它，而 1,355,412 − 180,000
// = 1,175,412ms；同批上游非流式有 273 笔 duration 超过 1,355,412ms，分布集中在
// 2,700–3,300s、最长 6,348s，合计 1.32 亿输出 token 仍在跑完并按全量计费。
//
// 因果链的严格证据（消耗式三元组多重集配对，每条站内行只配对一次）：站内配对率随上游
// 时长单调塌陷 —— 0–60s 99.5%、60–300s 90.6%、300–900s 80.2%、900–1355s 53.3%，
// 一旦越过 1,355s 就跌到 19.1%（2,700–3,600s）和 0%（>3,600s）。截断点精确落在
// 「客户端 ~1,175s 离开 + 180s 排空」。同时上游 duration 分布在该点毫无堆积（273 笔
// 里 237 笔落在 2,700–3,300s）——我们停的只是本地读取，上游照跑照收费。
//
// 断言方式：排空窗口设为 400ms，总时长上限设为 3s；客户端离开后 400ms 内必须仍然活着
// （旧语义会在这里被取消），且上限到期后必须被取消（防上游卡死永久占住连接与租约）。
func TestUpstreamCompletionWaitKeepsReadingPastDrainWindow(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()

	const drainWindow = 400 * time.Millisecond
	const total = 3 * time.Second
	parent := WithUpstreamCompletionWait(DetachUpstreamContext(client, drainWindow), total)
	upstream, release, _ := NewPayloadExtendedUpstreamAttemptContext(parent, drainWindow)
	defer release()

	require.NoError(t, upstream.Err())
	cancelClient()
	// 旧语义（按静默间隔排空）会在 drainWindow 后取消；本形态必须跨过它继续读。
	select {
	case <-upstream.Done():
		t.Fatal("non-streaming attempt must keep reading past the drain window, not be cut at it")
	case <-time.After(drainWindow + 200*time.Millisecond):
	}
	require.NoError(t, upstream.Err(), "attempt must still be readable after the drain window elapsed")

	// 但总时长上限必须在到期时兜底，避免上游卡死把连接与容量租约永久占住。
	select {
	case <-upstream.Done():
		require.ErrorIs(t, upstream.Err(), context.Canceled)
	case <-time.After(total):
		t.Fatal("completion-wait attempt must be bounded by the total cap")
	}
}

// TestUpstreamCompletionWaitFallsBackToDefaultCap：total<=0 时必须落到默认上限，
// 不允许出现「无上限」形态（否则上游卡死会永久占住连接与容量租约）。
func TestUpstreamCompletionWaitFallsBackToDefaultCap(t *testing.T) {
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()

	parent := WithUpstreamCompletionWait(DetachUpstreamContext(client), 0)
	upstream, release, _ := NewPayloadExtendedUpstreamAttemptContext(parent, time.Second)
	defer release()

	// 客户端离开后仍活着（没被 1s 的排空窗口切掉）。
	cancelClient()
	select {
	case <-upstream.Done():
		t.Fatal("completion-wait must not use the drain window as its deadline")
	case <-time.After(1200 * time.Millisecond):
	}
	require.NoError(t, upstream.Err())
}
