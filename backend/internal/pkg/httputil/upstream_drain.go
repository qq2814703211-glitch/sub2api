package httputil

import (
	"context"
	"sync"
	"time"
)

const DefaultUpstreamDrainTimeout = 180 * time.Second

// DefaultUpstreamCompletionWaitTimeout 是「读到上游正常结束」形态的总时长上限。
//
// 依据（2026-12-08 grok-4.6 / account 554 / 上游 usage 全量 69,096 行回读）：非流式
// 生成的真实时长可达 6,348s（约 1h46m），273 笔超 1,355s 的请求中 237 笔落在
// 2,700–3,300s。2 小时覆盖全部观测值并留出余量；上限只用于防「上游卡死」把连接与
// 容量租约永久占住，不参与正常请求的时长裁决。
const DefaultUpstreamCompletionWaitTimeout = 2 * time.Hour

type upstreamDrainKey struct{}
type upstreamDrainPolicy struct {
	client  context.Context
	timeout time.Duration
	// completionWait 表示本次尝试在客户端离开后继续读到上游正常结束，不按静默间隔
	// 取消，只受 total 这一道总时长上限约束。
	//
	// 适用形态：非流式响应体是一整块 JSON，只有上游生成完毕才可读。客户端离开之后
	// 取消本地读取，并不能让上游停止生成与计费（2026-12-08 生产实测：非流式 273 笔
	// 在站内被 180s 排空窗口截断、而上游时长分布无一笔在截断点堆积，全部跑满
	// 2,700–3,300s 并按全量计费，合计 1.32 亿输出 token）。既然上游照付，唯一能拿回
	// 真实 token 的做法就是把响应读完。
	completionWait bool
	total          time.Duration
}

// DetachUpstreamContext keeps billing reads alive after the client leaves. It
// records the original cancellation signal without starting a timer or changing
// existing construction-time release semantics. The transport owns the actual
// attempt lifetime and installs the bounded drain when sending the request.
func DetachUpstreamContext(ctx context.Context, timeout ...time.Duration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := upstreamDrainPolicy{client: ctx}
	if previous, ok := ctx.Value(upstreamDrainKey{}).(upstreamDrainPolicy); ok {
		policy = previous
	}
	if len(timeout) > 0 && timeout[0] > 0 {
		policy.timeout = timeout[0]
	}
	return context.WithValue(context.WithoutCancel(ctx), upstreamDrainKey{}, policy)
}

// WithUpstreamCompletionWait 标记本次上游尝试在客户端离开后继续读到上游正常结束，
// 只受一道总时长上限约束，不按静默间隔取消。
//
// 只适用于「读完才有 usage」的响应形态：非流式响应体是一整块 JSON，只有上游生成
// 完毕才可读。2026-12-08 生产实测（grok-4.6 / account 554）：站内非流式 15,168 行
// 的 duration_ms 上限恒为 1,355,412（＝客户端 ~1,175s 离开 + 180s 排空，无一例外），
// 而同批上游 273 笔 duration 全部超过 1,355s、集中在 2,700–3,300s、最长 6,348s，
// 合计 1.32 亿输出 token 照常计费。即取消本地读取并不能让上游停止生成，只会把这批
// 已付费的 token 变成站内零值行。把响应读完才能拿到真实 usage。
//
// 流式响应不得使用：SSE 用「按无载荷间隔」计量，尾部 usage chunk 靠续期读到。
func WithUpstreamCompletionWait(ctx context.Context, total time.Duration) context.Context {
	if ctx == nil {
		return ctx
	}
	policy, ok := ctx.Value(upstreamDrainKey{}).(upstreamDrainPolicy)
	if !ok {
		// 尚未 detach（例如非流式路径原本就不 detach）：以当前 ctx 作为客户端信号。
		policy = upstreamDrainPolicy{client: ctx}
	}
	policy.completionWait = true
	policy.total = total
	return context.WithValue(ctx, upstreamDrainKey{}, policy)
}

// NewUpstreamAttemptContext starts a total drain budget when the original client
// context is cancelled. Incoming bytes do not extend this budget. Until then the
// request may stream for arbitrarily long, and late usage remains readable
// throughout the drain window. release must run on error or response-body close.
func NewUpstreamAttemptContext(parent context.Context, defaultTimeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel, _ := NewPayloadExtendedUpstreamAttemptContext(parent, defaultTimeout)
	return ctx, cancel
}

// NewPayloadExtendedUpstreamAttemptContext is NewUpstreamAttemptContext with the
// drain budget measured per silent interval instead of as one total: once the
// client leaves, the attempt is cancelled when no upstream *payload* arrives for
// the timeout, but a stream that keeps producing SSE `data:` payloads may run to
// its own end. The returned notePayload must be called whenever a read delivered
// new payload bytes; keep-alive/comment traffic must NOT call it.
//
// Why: a total budget cancels the trailing usage chunk of long generations that
// continue after the client disconnects. The upstream still bills those tokens,
// so cutting the read at a fixed offset turns a fully billed request into a
// 0/0/0 usage row. Silence is what distinguishes a dead stream from a slow one,
// and only real payload proves the stream is still generating — a stream that
// emits nothing but keep-alives must still be cut, otherwise a stalled upstream
// could pin the attempt (and its capacity lease) for the process lifetime.
func NewPayloadExtendedUpstreamAttemptContext(parent context.Context, defaultTimeout time.Duration) (context.Context, context.CancelFunc, func()) {
	ctx, cancel := context.WithCancel(parent)
	policy, ok := parent.Value(upstreamDrainKey{}).(upstreamDrainPolicy)
	if !ok || policy.client.Done() == nil {
		return ctx, cancel, func() {}
	}
	if policy.completionWait {
		return newUpstreamCompletionWaitContext(ctx, cancel, policy)
	}
	timeout := policy.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if timeout <= 0 {
		timeout = DefaultUpstreamDrainTimeout
	}
	var mu sync.Mutex
	var timer *time.Timer
	closed := false
	notePayload := func() {
		mu.Lock()
		defer mu.Unlock()
		if !closed && timer != nil {
			timer.Reset(timeout)
		}
	}
	startDrain := func() {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		timer = time.AfterFunc(timeout, cancel)
	}
	stop := context.AfterFunc(policy.client, startDrain)
	return ctx, func() {
		stop()
		mu.Lock()
		closed = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel()
	}, notePayload
}

// newUpstreamCompletionWaitContext 实现 WithUpstreamCompletionWait 语义：客户端离开
// 之后不按静默间隔取消，只挂一道总时长上限，让「读完才能拿到 usage」的响应形态把上游
// 生成完整读下来。
//
// 为什么需要这道上限：上游异常卡死时若不设上限，连接与容量租约会被永久占住。上限取
// DefaultUpstreamCompletionWaitTimeout（2h），覆盖生产观测到的最长非流式生成
// 6,348s 并留足余量。
//
// notePayload 依然返回但为空操作：本形态不靠载荷续期，续期语义只属于流式排空。
func newUpstreamCompletionWaitContext(ctx context.Context, cancel context.CancelFunc, policy upstreamDrainPolicy) (context.Context, context.CancelFunc, func()) {
	total := policy.total
	if total <= 0 {
		total = DefaultUpstreamCompletionWaitTimeout
	}
	var mu sync.Mutex
	var timer *time.Timer
	closed := false
	startWait := func() {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		timer = time.AfterFunc(total, cancel)
	}
	stop := context.AfterFunc(policy.client, startWait)
	return ctx, func() {
		stop()
		mu.Lock()
		closed = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel()
	}, func() {}
}
