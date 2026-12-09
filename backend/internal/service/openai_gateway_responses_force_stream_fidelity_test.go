//go:build unit

package service

// 缓冲聚合回写体的保真测试。
//
// 被守护的不变量：客户端收到的非流式 JSON 与上游终态 response 对象逐字段一致，
// 而不是 apicompat.ResponsesResponse 的 marshal 结果。该结构体只建模网关自用
// 字段，image_generation_call.result/size、instructions、metadata、store、
// temperature、tools 都未建模，一旦回写走结构体，这些客户端可见字段会消失
// （丢图 + 图片计费归零 + instructions 回显丢失）。
//
// 对照锚点：同一条终态 response 走基线 handleNonStreamingResponse（上游直接回
// JSON）时的结果，两条路径必须一致。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// responsesForceStreamCompletedSSE 构造只有一帧 response.completed 的上游 SSE。
func responsesForceStreamCompletedSSE(terminalResponseJSON string) string {
	return "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + terminalResponseJSON + "}\n\n"
}

func responsesForceStreamBufferedResponse(t *testing.T, sse string) (*openaiNonStreamingResult, *gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")
	result, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-image-1", "gpt-image-1",
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result, c, rec
}

// TestResponsesBufferedImageGenerationFidelity 守护 image_generation_call 的
// result/size 不被裁掉，imageCount / imageOutputSizes 与基线口径一致。
func TestResponsesBufferedImageGenerationFidelity(t *testing.T) {
	const terminal = `{"id":"resp_img","object":"response","created_at":1700000000,"model":"gpt-image-1","status":"completed",` +
		`"output":[{"type":"image_generation_call","id":"img_1","status":"completed","result":"aGVsbG8=","size":"1024x1024"}],` +
		`"usage":{"input_tokens":11,"output_tokens":22,"total_tokens":33}}`

	result, _, rec := responsesForceStreamBufferedResponse(t, responsesForceStreamCompletedSSE(terminal))

	body := rec.Body.Bytes()
	require.Equal(t, "image_generation_call", gjson.GetBytes(body, "output.0.type").String())
	require.Equal(t, "aGVsbG8=", gjson.GetBytes(body, "output.0.result").String(),
		"image result must survive aggregation")
	require.Equal(t, "1024x1024", gjson.GetBytes(body, "output.0.size").String(),
		"image size must survive aggregation")
	require.Equal(t, 1, result.imageCount, "image billing count must not be zero")
	require.Equal(t, []string{"1024x1024"}, result.imageOutputSizes)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
}

// TestResponsesBufferedImageGenerationMatchesBaselineNonStreaming 用基线
// handleNonStreamingResponse 作对照锚点：同一终态 response 走两条路径，图片
// 载荷与计数必须一致。
func TestResponsesBufferedImageGenerationMatchesBaselineNonStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const terminal = `{"id":"resp_img","object":"response","created_at":1700000000,"model":"gpt-image-1","status":"completed",` +
		`"output":[{"type":"image_generation_call","id":"img_1","status":"completed","result":"aGVsbG8=","size":"1024x1024"}],` +
		`"usage":{"input_tokens":11,"output_tokens":22,"total_tokens":33}}`

	// 基线：上游直接回 JSON。
	baselineResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(terminal)),
	}
	baselineCtx, baselineRec := responsesForceStreamContext([]byte(`{}`), "")
	baseline, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleNonStreamingResponse(
		baselineCtx.Request.Context(), baselineResp, baselineCtx, responsesForceStreamAccount(nil), "gpt-image-1", "gpt-image-1",
	)
	require.NoError(t, err)
	require.Equal(t, 1, baseline.imageCount, "baseline anchor: one image")

	// 候选：同一终态经上游 SSE 缓冲聚合。
	buffered, _, bufferedRec := responsesForceStreamBufferedResponse(t, responsesForceStreamCompletedSSE(terminal))

	require.Equal(t, baseline.imageCount, buffered.imageCount)
	require.Equal(t, baseline.imageOutputSizes, buffered.imageOutputSizes)
	for _, path := range []string{"output.0.type", "output.0.id", "output.0.status", "output.0.result", "output.0.size"} {
		require.Equal(t, gjson.GetBytes(baselineRec.Body.Bytes(), path).Raw, gjson.GetBytes(bufferedRec.Body.Bytes(), path).Raw,
			"%s must match the baseline non-streaming response", path)
	}
}

// TestResponsesBufferedEchoFieldsSurviveAggregation 守护 instructions / metadata /
// store / temperature / tools 等请求回显字段。基线 handleNonStreamingResponse 直接
// 透出上游 JSON，这些字段自然保留；缓冲路径必须一致，否则 instructions 还原链
// （restoreOpenAIResponsesInstructionsEchoInResponse）会因为字段已丢而变成空操作。
func TestResponsesBufferedEchoFieldsSurviveAggregation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const terminal = `{"id":"resp_fid","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"completed",` +
		`"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hi"}]}],` +
		`"instructions":"upstream-rewritten","metadata":{"trace":"abc"},"store":false,"temperature":0.2,` +
		`"tools":[{"type":"function","name":"x"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`

	// 模拟网关改写了 instructions：客户端原始值是 client-original。
	c, rec := responsesForceStreamContext([]byte(`{}`), "")
	rememberOpenAIResponsesClientInstructions(c, []byte(`{"instructions":"client-original"}`))
	syncOpenAIResponsesInstructionsEcho(c, []byte(`{"instructions":"upstream-rewritten"}`))

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamCompletedSSE(terminal))),
	}
	_, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.NoError(t, err)

	out := rec.Body.Bytes()
	// instructions 端到端：字段存在 + 还原成客户端原始值（证明还原链真的生效）。
	require.True(t, gjson.GetBytes(out, "instructions").Exists(), "instructions must survive aggregation")
	require.Equal(t, "client-original", gjson.GetBytes(out, "instructions").String(),
		"instructions echo must be restored to the client's original value")
	require.True(t, gjson.GetBytes(out, "metadata").Exists(), "metadata must survive aggregation")
	require.Equal(t, "abc", gjson.GetBytes(out, "metadata.trace").String())
	require.True(t, gjson.GetBytes(out, "store").Exists(), "store must survive aggregation")
	require.False(t, gjson.GetBytes(out, "store").Bool())
	require.Equal(t, 0.2, gjson.GetBytes(out, "temperature").Float())
	require.Len(t, gjson.GetBytes(out, "tools").Array(), 1, "tools echo must survive aggregation")
	require.Equal(t, "x", gjson.GetBytes(out, "tools.0.name").String())
}

// TestResponsesBufferedEchoFieldsMatchBaselineNonStreaming 用基线做对照：同一
// terminal body 两条路径的字段集合必须一致。
func TestResponsesBufferedEchoFieldsMatchBaselineNonStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const terminal = `{"id":"resp_echo","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"completed",` +
		`"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hi"}]}],` +
		`"instructions":"keep-me","metadata":{"trace":"abc"},"store":true,"temperature":0.7,` +
		`"tools":[{"type":"function","name":"x"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`

	baselineResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(terminal)),
	}
	baselineCtx, baselineRec := responsesForceStreamContext([]byte(`{}`), "")
	_, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleNonStreamingResponse(
		baselineCtx.Request.Context(), baselineResp, baselineCtx, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.NoError(t, err)

	_, _, bufferedRec := responsesForceStreamBufferedResponse(t, responsesForceStreamCompletedSSE(terminal))

	for _, path := range []string{"instructions", "metadata", "store", "temperature", "tools"} {
		require.True(t, gjson.GetBytes(baselineRec.Body.Bytes(), path).Exists(), "baseline must carry %s", path)
		require.Equal(t, gjson.GetBytes(baselineRec.Body.Bytes(), path).Raw, gjson.GetBytes(bufferedRec.Body.Bytes(), path).Raw,
			"%s must match the baseline non-streaming response", path)
	}
}

// TestResponsesBufferedImageCountFromStreamBeforeAggregation 覆盖图片只在
// output_item.done 里出现、终态 output 为空的情形：计数必须来自聚合前的流内
// 原始载荷，且重建出的 output 仍带 result/size。
func TestResponsesBufferedImageCountFromStreamBeforeAggregation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_img2\",\"object\":\"response\",\"created_at\":1700000000,\"model\":\"gpt-image-1\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"image_generation_call\",\"id\":\"img_1\",\"status\":\"completed\",\"result\":\"aGVsbG8=\",\"size\":\"1024x1024\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_img2\",\"object\":\"response\",\"created_at\":1700000000,\"model\":\"gpt-image-1\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":11,\"output_tokens\":22,\"total_tokens\":33}}}\n\n"

	result, _, rec := responsesForceStreamBufferedResponse(t, sse)

	body := rec.Body.Bytes()
	require.Equal(t, 1, result.imageCount, "image count must come from the pre-aggregation stream")
	require.Equal(t, []string{"1024x1024"}, result.imageOutputSizes)
	require.Equal(t, "image_generation_call", gjson.GetBytes(body, "output.0.type").String())
	require.Equal(t, "aGVsbG8=", gjson.GetBytes(body, "output.0.result").String(),
		"output rebuilt from the stream must keep the image result")
	require.Equal(t, "1024x1024", gjson.GetBytes(body, "output.0.size").String())
}

// TestResponsesBufferedImageCountSurvivesTerminalWithoutResult 锁定验收口径：
// 图片计数/尺寸必须来自聚合前的流内原始载荷，而不是回写体。
//
// 场景：终态 response.output 里有一条 image_generation_call，但只带 id/status
// （上游省略了 result）；真正的 result/size 只在更早的 output_item.done 里。
// 回写体按「终态 output 非空则原样采用」的口径保留上游终态（与基线
// handleNonStreamingResponse 一致，客户端看不到 result），此时从 body 反推必然
// 得 0；只有按流内原始载荷统计才能得到正确的 1，避免图片请求少计费。
func TestResponsesBufferedImageCountSurvivesTerminalWithoutResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_img3\",\"object\":\"response\",\"created_at\":1700000000,\"model\":\"gpt-image-1\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"image_generation_call\",\"id\":\"img_1\",\"status\":\"completed\",\"result\":\"aGVsbG8=\",\"size\":\"1024x1024\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_img3\",\"object\":\"response\",\"created_at\":1700000000,\"model\":\"gpt-image-1\",\"status\":\"completed\",\"output\":[{\"type\":\"image_generation_call\",\"id\":\"img_1\",\"status\":\"completed\"}],\"usage\":{\"input_tokens\":11,\"output_tokens\":22,\"total_tokens\":33}}}\n\n"

	_, _, rec := responsesForceStreamBufferedResponse(t, sse)

	// 自证前提：回写体里确实没有 result，从 body 反推必然得 0。
	require.False(t, gjson.GetBytes(rec.Body.Bytes(), "output.0.result").Exists(),
		"precondition: the terminal output carries no image result")
	require.Equal(t, 0, countOpenAIResponseImageOutputsFromJSONBytes(rec.Body.Bytes()),
		"precondition: counting from the written body cannot see the image")

	// 候选必须仍然统计到这张图 —— 计数来自聚合前的流内原始载荷。
	result, _, _ := responsesForceStreamBufferedResponse(t, sse)
	require.Equal(t, 1, result.imageCount, "image count must come from the pre-aggregation stream, not the body")
	require.Equal(t, []string{"1024x1024"}, result.imageOutputSizes)
}
