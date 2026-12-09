package service

// 本文件承载「非流式 /v1/responses 上游强制流式 + 网关缓冲聚合回 JSON」的响应侧。
//
// 背景：部分第三方 OpenAI 兼容 shim（现网案例 mdkj）对非流式 /v1/responses
// 直接回泛化的 invalid_request_error 400，而同一账号、同一模型的流式请求正常。
// 账号打开 accounts.extra.openai_responses_force_stream 后，Forward 会把出站
// body 的 stream 改成 true（客户端可见语义仍是 stream=false），这里负责把上游
// SSE 读完、取终态 response 对象、按非流式 Responses 语义回写 JSON。
//
// 读取与聚合复用既有组件，不再自造 SSE 解析器：
//   - readOpenAICompatBufferedTerminal：有界读取 + BufferedResponseAccumulator
//   - nonStreamingTerminalFailureFailover / newOpenAIStreamFailoverErrorWithModel：
//     与流式、非流式终态裁决同一套 failover 语义
//   - restore*/correctToolCalls/ensureCreatedAt：与非流式 Responses 同一套还原链

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
)

// handleResponsesBufferedStreamingResponse 读取上游 SSE、取终态 response 对象，
// 聚合成一个非流式 JSON 回写给客户端。
//
// 与非透传非流式路径（handleNonStreamingResponse）的区别只在素材来源：那里假设
// 上游回了 JSON，这里上游必定回 text/event-stream。失败、cyber、usage、工具名
// 与 namespace 还原、responseID / 图片 / 搜索计数的口径保持一致。
func (s *OpenAIGatewayService) handleResponsesBufferedStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	upstreamModel string,
) (*openaiNonStreamingResult, error) {
	requestID := resp.Header.Get("x-request-id")

	finalResponse, usage, acc, priorModels, err := s.readOpenAICompatBufferedTerminal(
		resp, c, account, "openai responses buffered", requestID,
	)
	if err != nil {
		// 读错误按既有 buffered 读失败分类：可分类的传输故障转成 failover，
		// 这样 handler 在尚未写出任何字节时仍可换号。
		return nil, s.newOpenAICompatBufferedReadFailoverError(c, account, resp, requestID, err)
	}
	if finalResponse == nil {
		// 上游流在终止事件前结束：客户端一个字节都还没收到，按既有文案回 502。
		setOpsUpstreamError(c, http.StatusBadGateway, "upstream stream ended without a terminal response event", "")
		writeOpenAIErrorWithCode(c, http.StatusBadGateway, "upstream_error", "Upstream stream ended without a terminal response event", "")
		return nil, fmt.Errorf("upstream stream ended without terminal event")
	}

	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	priorModels.apply(observer)
	observer.Observe(finalResponse.Model, true)
	observer.ObserveServiceTier(finalResponse.ServiceTier, true)

	if strings.TrimSpace(finalResponse.Status) == "failed" {
		payload, _ := json.Marshal(gin.H{"type": "response.failed", "response": finalResponse})
		// cyber_policy 致命不可重试：不 failover，标记后按 Responses 错误格式回写，
		// 由 handler 事后落 tokens=0 的免费用量行。
		if hit, code, msg := detectOpenAICyberPolicy(payload); hit {
			MarkOpsCyberPolicy(c, CyberPolicyMark{
				Code:           code,
				Message:        msg,
				Body:           truncateString(string(payload), 4096),
				UpstreamStatus: http.StatusOK,
				UpstreamInTok:  usage.InputTokens,
				UpstreamOutTok: usage.OutputTokens,
			})
			clientMsg := msg
			if clientMsg == "" {
				clientMsg = "Request blocked by upstream cyber-security policy"
			}
			writeOpenAIErrorWithCode(c, http.StatusBadRequest, "invalid_request_error", clientMsg, "")
			return nil, fmt.Errorf("openai cyber_policy: %s", msg)
		}
		message := openAICompatFailedResponseMessage(finalResponse)
		if openAIStreamFailedEventShouldFailover(payload, message) {
			return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, payload, message, upstreamModel, resp.Header)
		}
		message = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payload, message)
		// response.failed 承载于 HTTP 200 的 SSE 流上，没有真实 HTTP 错误码；
		// 与非流式路径一致地走语义状态推断 + body 归一化，让按错误码配置的
		// 透传规则仍可命中。
		if status, errType, errMsg, matched := applyOpenAIStreamFailedErrorPassthroughRule(
			c, account.Platform, payload, message,
		); matched {
			if errMsg == "" {
				errMsg = message
			}
			MarkResponseCommitted(c)
			writeOpenAIErrorWithCode(c, status, errType, errMsg, "")
			return nil, fmt.Errorf("upstream response failed (passthrough): %s", errMsg)
		}
		setOpsUpstreamError(c, http.StatusBadGateway, message, "")
		writeOpenAIErrorWithCode(c, http.StatusBadGateway, "upstream_error", message, "")
		return nil, fmt.Errorf("upstream response failed: %s", message)
	}
	if strings.TrimSpace(finalResponse.Status) == "completed" && c != nil && c.Request != nil {
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, "response.completed", false)
	}

	// 终止事件的 output 可能为空（只发了 delta）或消息没有可用文本；用累加器补齐。
	acc.SupplementResponseOutput(finalResponse)

	body, marshalErr := json.Marshal(finalResponse)
	if marshalErr != nil {
		return nil, fmt.Errorf("marshal buffered responses body: %w", marshalErr)
	}
	if originalModel != upstreamModel {
		body = s.replaceModelInResponseBody(body, upstreamModel, originalModel)
	}
	// 与非流式 Responses 路径同一套还原链：客户端工具映射、namespace、
	// codex 工具名、instructions 回显，保证内部工具名不泄露给客户端。
	body, err = restoreGrokResponsesClientToolPayload(c, body)
	if err != nil {
		return nil, fmt.Errorf("restore Grok Responses client tool response: %w", err)
	}
	body, err = restoreOpenAIResponsesClientToolPayload(c, body)
	if err != nil {
		return nil, fmt.Errorf("restore OpenAI Responses client tool response: %w", err)
	}
	body, err = restoreOpenAIResponsesNamespacePayload(c, body)
	if err != nil {
		return nil, fmt.Errorf("restore OpenAI namespace response: %w", err)
	}
	body = restoreCodexToolNamesFromContext(c, body)
	body = restoreOpenAIResponsesInstructionsEchoInResponse(c, body)
	body = ensureOpenAIResponseObjectCreatedAt(body)
	body = s.correctToolCallsInResponseBody(body)

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	s.relayOpenAICodexTurnState(c, account, resp.Header)
	// 上游必定回 text/event-stream，其 Content-Type 可能已随过滤后的响应头写入；
	// c.Data 不覆盖已存在的 Content-Type，这里显式改回 JSON，避免下游把聚合结果
	// 当成 SSE 处理。
	const contentType = "application/json; charset=utf-8"
	c.Writer.Header().Set("Content-Type", contentType)
	c.Data(resp.StatusCode, contentType, body)

	return &openaiNonStreamingResult{
		OpenAIUsage:      &usage,
		usage:            &usage,
		responseID:       extractOpenAIResponseIDFromJSONBytes(body),
		imageCount:       countOpenAIResponseImageOutputsFromJSONBytes(body),
		imageOutputSizes: collectOpenAIResponseImageOutputSizesFromJSONBytes(body),
		searchCount:      countGrokNativeSearchCallsFromJSONBytes(body),
	}, nil
}
