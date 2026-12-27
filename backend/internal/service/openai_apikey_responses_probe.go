package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/tidwall/gjson"
)

// openaiResponsesProbeTimeout 是探测请求的超时时长。
// 探测在后台 goroutine 中异步执行,不阻塞账号创建/更新;留出余量给推理型模型
// 先思考再产出 function_call 的往返。超时则保持 unknown,不下结论。
const openaiResponsesProbeTimeout = 15 * time.Second

// responsesProbeMaxBodyBytes 限制读取探测响应体的字节数,够判定 output 项类型即可。
const responsesProbeMaxBodyBytes = 256 * 1024

// openaiResponsesStreamProbeTimeout 是「非流式 2xx 跑完却没有 function_call」时那次
// 流式补探的独立超时预算。探测总时长因此有界在 openaiResponsesProbeTimeout +
// openaiResponsesStreamProbeTimeout 之内,不会无限拉长。
const openaiResponsesStreamProbeTimeout = 15 * time.Second

// responsesProbeStreamMaxBodyBytes 限制流式补探读取的 SSE 字节数。
// 探测请求只给 openaiResponsesProbeMaxOutputTokens 的输出预算,256KB 足够装下
// output_item.done 与 terminal event;超出即截断,按「无 terminal event」保持 unknown。
const responsesProbeStreamMaxBodyBytes = 256 * 1024

// openaiResponsesProbeMaxOutputTokens 是探测请求的输出预算。
// 推理型模型可能把预算全烧在 reasoning 上,还没轮到 function_call 就被截断——
// 那种响应不能用来判定工具能力,见 responsesProbeVerdictIsConclusive。
const openaiResponsesProbeMaxOutputTokens = 512

// openaiResponsesProbePayload 构造探测用的 Responses 请求体。
//
// 关键设计:请求携带一个工具并以 tool_choice=required 强制模型调用它。这样
// 一个真正支持 Responses 工具调用的上游必须在响应里产出 function_call 输出项;
// 而"端点存在、基础补全可用、但工具调用坏掉"的上游(如火山方舟 coding/v3 ×
// kimi-k2.6,只回 reasoning、不产出 function_call)会被这一步暴露出来。
//
// Stream=false 便于一次性读取 output 数组判定。非流式 2xx 跑完却没有 function_call 时,
// 调用方会用 stream=true 的同一载荷再探一次（见 responsesProbeNeedsStreamConfirm）:
// 部分第三方 shim 只在流式模式下真正执行 tool_choice=required。
func openaiResponsesProbePayload(modelID string, stream bool) []byte {
	if strings.TrimSpace(modelID) == "" {
		modelID = openai.DefaultTestModel
	}
	body, _ := json.Marshal(map[string]any{
		"model": modelID,
		"input": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "Call the probe_ping function with ok=true to acknowledge readiness. You must use the tool."},
				},
			},
		},
		"tools": []map[string]any{
			{
				"type":        "function",
				"name":        "probe_ping",
				"description": "Capability probe. Call to acknowledge.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"ok": map[string]any{"type": "boolean"},
					},
					"required": []string{"ok"},
				},
			},
		},
		"tool_choice":       "required",
		"max_output_tokens": openaiResponsesProbeMaxOutputTokens,
		"stream":            stream,
	})
	return body
}

// selectResponsesProbeModel 选出用于探测的上游模型。
//
// 工具能力探测必须用上游真实存在的模型——用占位模型(DefaultTestModel)打第三方
// 上游只会拿到 400 model-not-found,无从判定工具能力。优先取账号 model_mapping
// 的上游模型(值),其中优先通用 GPT 文本模型,同类按字典序取首个具体(非通配符)
// 模型以保证可复现;无映射时回退
// DefaultTestModel(适配 OpenAI 官方 APIKey 账号)。
func selectResponsesProbeModel(account *Account) string {
	mapping := account.GetModelMapping()
	candidates := make([]string, 0, len(mapping))
	for _, upstream := range mapping {
		upstream = strings.TrimSpace(upstream)
		if upstream == "" || strings.Contains(upstream, "*") {
			continue
		}
		candidates = append(candidates, upstream)
	}
	if len(candidates) == 0 {
		return openai.DefaultTestModel
	}
	sort.Strings(candidates)
	// Prefer a general text model over auxiliary entries such as
	// codex-auto-review or image-only models, which cannot prove tool support.
	for _, candidate := range candidates {
		if strings.HasPrefix(candidate, "gpt-") && !isOpenAIImageGenerationModel(candidate) {
			return candidate
		}
	}
	return candidates[0]
}

// ProbeOpenAIAPIKeyResponsesSupport 探测 OpenAI APIKey 账号上游是否支持
// /v1/responses 端点，并将结果持久化到 accounts.extra.openai_responses_supported。
//
// 调用时机：账号创建/更新后，且仅当 platform=openai / 国产供应商 / ollama_cloud
// && type=apikey 时。
//
// 探测策略（参见包文档 internal/pkg/openai_compat）：
//   - 上游 404 / 405 → 端点不存在,写 false
//   - 上游 2xx → 端点存在,进一步看工具能力:响应含 function_call 输出项才写 true;
//     无 function_call 时再用流式补探确认一次(见 responsesProbeNeedsStreamConfirm),
//     只有非流式与流式两次都跑完且都没有 function_call 才写 false
//     (如火山方舟 coding/v3 × kimi-k2.6)
//   - 其他非 2xx（401/422/400/5xx 等）→ 端点存在但无法判定工具能力,保守写 true
//   - 网络层失败（连接错误、超时）→ 不写标记，保持 unknown
//     （后续请求仍按"现状即证据"默认走 Responses）
//
// 例外：国产供应商与 ollama_cloud 不走网络探测，直接按协议落标（见分支内注释）。
//
// 该方法是幂等的：重复调用会以最新探测结果覆盖标记。
//
// 关于失败处理：探测本身的失败不应阻塞账号创建——账号能创建/更新成功就够了，
// 探测结果只影响后续路由优化。所有错误都仅记录日志，不向调用方传播。
func (s *AccountTestService) ProbeOpenAIAPIKeyResponsesSupport(ctx context.Context, accountID int64) {
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		logger.LegacyPrintf("service.openai_probe", "probe_load_account_failed: account_id=%d err=%v", accountID, err)
		return
	}
	if account.Type != AccountTypeAPIKey {
		return
	}
	if account.RoutesProtocolByInbound() {
		// 按入站协议分流的供应商（国产厂商等）默认仅支持 /v1/chat/completions。直接落标 false
		// 走 Chat Completions 直转，跳过网络探测。
		// 例外：deepseek / kimi 的固定 responses 和 adaptive 账号使用官方原生
		// Responses 端点，落标 force_responses；其余协议显式重置为 auto，避免
		// 切换后残留强制模式。
		// ollama_cloud 与 CN 分支同款：C31 落地后 ollama 有原生 Responses 端点
		// （/v1/responses，non-stateful），adaptive / responses 协议直接落标
		// force_responses，无需网络探测（探测的 2xx/404 判定对它无意义）；
		// 显式 chat_completions 锁 CC，重置为 auto 防残留强制模式。
		// 落标失败必须结构化告警（openai_responses_probe_marker_persist_failed）：
		// 静默吞掉会让旧 marker 残留且无任何可观测信号，与运维预期相悖。
		if account.UsesNativeCNResponses() {
			if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{
				openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeForceResponses),
				openai_compat.ExtraKeyResponsesSupported: true,
			}); err != nil {
				slog.Warn("openai_responses_probe_marker_persist_failed",
					"account_id", account.ID,
					"account_name", account.Name,
					"platform", account.Platform,
					"responses_mode", string(openai_compat.ResponsesSupportModeForceResponses),
					"err", err,
				)
			}
			return
		}
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeAuto),
			openai_compat.ExtraKeyResponsesSupported: false,
		}); err != nil {
			slog.Warn("openai_responses_probe_marker_persist_failed",
				"account_id", account.ID,
				"account_name", account.Name,
				"platform", account.Platform,
				"responses_mode", string(openai_compat.ResponsesSupportModeAuto),
				"err", err,
			)
		}
		return
	}
	if account.Platform != PlatformOpenAI {
		// 仅 OpenAI APIKey 账号需要探测；其他账号类型无能力差异。
		return
	}

	// force_responses / force_chat_completions 下 ResolveResponsesSupport 优先读 mode，探测标记不可达，探测只会白跑一次上游调用，直接跳过。
	if mode, _ := account.Extra[openai_compat.ExtraKeyResponsesMode].(string); openai_compat.NormalizeResponsesSupportMode(mode) != openai_compat.ResponsesSupportModeAuto {
		return
	}

	apiKey := account.GetOpenAIApiKey()
	if apiKey == "" {
		logger.LegacyPrintf("service.openai_probe", "probe_skip_no_apikey: account_id=%d", accountID)
		return
	}
	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		logger.LegacyPrintf("service.openai_probe", "probe_invalid_baseurl: account_id=%d base_url=%q err=%v", accountID, baseURL, err)
		return
	}

	probeURL := buildOpenAIResponsesURL(normalizedBaseURL)
	probeModel := selectResponsesProbeModel(account)

	first, stage, err := s.doOpenAIResponsesProbe(ctx, account, probeURL, apiKey, probeModel, false, openaiResponsesProbeTimeout, responsesProbeMaxBodyBytes)
	switch {
	case err == nil:
	case stage == responsesProbeStageBuild:
		logger.LegacyPrintf("service.openai_probe", "probe_build_request_failed: account_id=%d err=%v", accountID, err)
		return
	case stage == responsesProbeStageRead:
		// 响应体读取失败(部分读取/传输错误):按网络层失败处理,保持 unknown,
		// 不写标记——否则可能给一个 2xx 响应误写 supported=false。
		logger.LegacyPrintf("service.openai_probe", "probe_read_body_failed: account_id=%d url=%s err=%v", accountID, probeURL, err)
		return
	default:
		// 网络层失败：不写标记，保持 unknown，下次重试或由网关 fallback 处理
		logger.LegacyPrintf("service.openai_probe", "probe_request_failed: account_id=%d url=%s err=%v", accountID, probeURL, err)
		return
	}

	// 本次响应不足以下结论时保持 unknown，与网络层失败、响应体读取失败一致：
	// 标记一旦写成 false 就会一直粘住（只有下次账号创建/更新才重探），网关会静默
	// 改走 /v1/chat/completions —— 对 Codex 客户端意味着 prompt 缓存前缀被打散。
	// 宁可不写，让请求继续走既有的 Responses 路径。
	if !responsesProbeVerdictIsConclusive(first.status, first.body) {
		logger.LegacyPrintf("service.openai_probe",
			"probe_inconclusive_keep_unknown: account_id=%d base_url=%s probe_model=%s status=%d response_status=%s reason=%s",
			accountID, normalizedBaseURL, probeModel, first.status,
			gjson.GetBytes(first.body, "status").String(),
			gjson.GetBytes(first.body, "incomplete_details.reason").String(),
		)
		return
	}

	supported := decideResponsesProbeSupport(first.status, first.body)
	streamConfirmed := false

	// 非流式 2xx 跑完却没有 function_call 时不得直接判 false。第三方 shim 会在
	// 非流式模式下忽略 tool_choice=required、只回一条普通 message（生产上
	// vip.mdkj.lol 的两个 ChatGPT-Pro 账号即如此），同一上游在流式模式下却能正常
	// 产出 function_call。这里用同一 model/tools/tool_choice 做一次流式补探：
	//   - 补探拿到 function_call      → true
	//   - 补探 2xx 跑到终态也没有     → false（两次证据一致）
	//   - 补探下不了结论（非 2xx/网络错误/无 terminal event/读体失败）→ 保持 unknown
	if responsesProbeNeedsStreamConfirm(first.status, first.body) {
		streamResult, streamStage, streamErr := s.doOpenAIResponsesProbe(ctx, account, probeURL, apiKey, probeModel, true, openaiResponsesStreamProbeTimeout, responsesProbeStreamMaxBodyBytes)
		outcome := responsesStreamProbeUnknown
		if streamErr == nil && streamResult.status >= 200 && streamResult.status < 300 {
			outcome = classifyResponsesProbeStreamBody(streamResult.body)
		}
		switch outcome {
		case responsesStreamProbeHasFunctionCall:
			supported = true
			streamConfirmed = true
		case responsesStreamProbeNoFunctionCall:
			supported = false
		default:
			logger.LegacyPrintf("service.openai_probe",
				"probe_stream_confirm_inconclusive_keep_unknown: account_id=%d base_url=%s probe_model=%s status=%d stage=%d err=%v",
				accountID, normalizedBaseURL, probeModel, streamResult.status, streamStage, streamErr,
			)
			return
		}
	}

	if err := s.accountRepo.UpdateExtra(ctx, accountID, map[string]any{
		openai_compat.ExtraKeyResponsesSupported: supported,
	}); err != nil {
		logger.LegacyPrintf("service.openai_probe", "probe_persist_failed: account_id=%d supported=%v err=%v", accountID, supported, err)
		return
	}

	if !supported {
		// 落标为不支持等于把该账号长期钉在 /v1/chat/completions 上，成本与缓存命中率
		// 都会变化，且不会自动恢复。这条必须能被运维看到（#5371）。
		slog.Warn(
			"openai_responses_probe_marked_unsupported",
			"account_id", accountID,
			"account_name", account.Name,
			"base_url", normalizedBaseURL,
			"probe_model", probeModel,
			"upstream_status", first.status,
		)
	}

	logger.LegacyPrintf("service.openai_probe",
		"probe_done: account_id=%d base_url=%s probe_model=%s status=%d supported=%v stream_confirmed=%v",
		accountID, normalizedBaseURL, probeModel, first.status, supported, streamConfirmed,
	)
}

// openaiResponsesProbeStage 标识一次探测在哪个阶段失败，调用方据此沿用既有的日志键
// （probe_build_request_failed / probe_request_failed / probe_read_body_failed）。
type openaiResponsesProbeStage int

const (
	responsesProbeStageNone openaiResponsesProbeStage = iota
	responsesProbeStageBuild
	responsesProbeStageRequest
	responsesProbeStageRead
)

// openaiResponsesProbeHTTPResult 是一次探测 HTTP 往返的状态码与有界响应体。
type openaiResponsesProbeHTTPResult struct {
	status int
	body   []byte
}

// doOpenAIResponsesProbe 发一次 Responses 探测请求并读回有界响应体。
//
// 两次探测（非流式首探与流式补探）共用这条路径，因此账号代理、TLS 指纹、
// HTTPUpstreamProfile 与账号级 header overrides 对两者完全一致，不会因为补探多出
// 一条「探测特征不同」的上游请求。timeout 与 maxBodyBytes 都由调用方给有界值。
func (s *AccountTestService) doOpenAIResponsesProbe(
	ctx context.Context,
	account *Account,
	probeURL, apiKey, modelID string,
	stream bool,
	timeout time.Duration,
	maxBodyBytes int64,
) (openaiResponsesProbeHTTPResult, openaiResponsesProbeStage, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, probeURL, bytes.NewReader(openaiResponsesProbePayload(modelID, stream)))
	if err != nil {
		return openaiResponsesProbeHTTPResult{}, responsesProbeStageBuild, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	// Official API keys can reject synthetic Codex identity (#9506).
	// Cascaded relays may require it, matching the account connectivity test.
	if !isOfficialOpenAIModelsBaseURL(probeURL) {
		applyOpenAICodexProbeHeaders(req.Header)
	}

	// 账号级请求头覆写：能力探测与真实转发保持一致的最终头
	account.ApplyHeaderOverrides(req.Context(), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
	if err != nil {
		return openaiResponsesProbeHTTPResult{}, responsesProbeStageRequest, err
	}
	if resp == nil {
		// 上游端口实现返回 (nil, nil) 属实现缺陷，但探测不能因此 panic：
		// 按网络层失败处理，保持 unknown。
		return openaiResponsesProbeHTTPResult{}, responsesProbeStageRequest, errors.New("probe upstream returned nil response")
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	// 有界排空剩余响应体:既帮助连接复用,又避免行为异常的上游用超大响应体拖住探测。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyBytes))
	if readErr != nil {
		return openaiResponsesProbeHTTPResult{status: resp.StatusCode}, responsesProbeStageRead, readErr
	}
	return openaiResponsesProbeHTTPResult{status: resp.StatusCode, body: bodyBytes}, responsesProbeStageNone, nil
}

// responsesProbeVerdictIsConclusive 判断本次探测响应是否足以对「上游是否支持带工具的
// Responses 调用」下结论。
//
// 2xx 分支靠「output 里有没有 function_call」下结论，但这只在响应真的跑完时成立：
//
//   - status=incomplete 且 incomplete_details.reason=max_output_tokens：探测请求自己
//     只给了 openaiResponsesProbeMaxOutputTokens 的预算，推理型模型可能把预算全烧在
//     reasoning 上，还没轮到 function_call 就被截断。此时「没有 function_call」是探测
//     预算不足造成的，不是上游能力缺失。
//   - status=failed：HTTP 200 携带的失败响应（上游瞬时故障）同样不构成能力证据。
//
// 其余 2xx 一律可下结论——尤其 status=completed 却只回 reasoning 的上游（火山方舟
// coding/v3 × kimi-k2.6），仍按原逻辑判为不支持。
//
// 明确指向探测模型不可用的 400/404(model_not_found 等)只说明模型不存在,不说明端点
// 能力,不下结论;其余非 2xx 的结论只看状态码、不依赖响应内容，恒可下结论。
// 缺少 status 字段的响应体（含非 JSON）也按可下结论处理，保持既有行为。
func responsesProbeVerdictIsConclusive(status int, body []byte) bool {
	if isResponsesProbeModelUnavailable(status, body) {
		return false
	}
	if status < 200 || status >= 300 {
		return true
	}
	switch strings.TrimSpace(gjson.GetBytes(body, "status").String()) {
	case "failed":
		return false
	case "incomplete":
		return strings.TrimSpace(gjson.GetBytes(body, "incomplete_details.reason").String()) != "max_output_tokens"
	default:
		return true
	}
}

// isResponsesEndpointSupportedByStatus 根据探测响应的 HTTP 状态码判定上游
// 是否暴露 /v1/responses 端点。
//
// 关键观察：第三方 OpenAI 兼容上游（DeepSeek/Kimi 等）对未知端点统一返回 404
// 或 405；而 OpenAI 官方/有 Responses 实现的上游会因为请求体最简（缺字段）
// 返回 400/422 等业务错误，但端点本身存在。
//
// 因此：仅 404 和 405 视为"端点不存在"，其他 status 视为"端点存在"。
//
// 5xx 也视为"端点存在"——上游偶发故障不应误判为不支持。
func isResponsesEndpointSupportedByStatus(status int) bool {
	switch status {
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return false
	}
	return true
}

// decideResponsesProbeSupport 依据探测响应判定上游 /v1/responses 是否真正可用于
// 携带工具的请求。
//
//   - 探测模型不可用的 400/404：与端点能力无关 → true(调用方同时不下结论,不写入)
//   - 其他 404 / 405：端点不存在 → false
//   - 其他非 2xx（401/403/422/5xx 等）：端点存在,但本次无法判定工具能力
//     （鉴权/校验/瞬时故障）→ 保守按 true,保持既有"端点存在即支持"行为
//   - 2xx：探测以 tool_choice=required 强制工具调用,响应含 function_call 输出项
//     才算真正可用;没有 function_call 时这里返回 false,但调用方必须先用流式补探
//     确认（responsesProbeNeedsStreamConfirm),因为第三方 shim 会在非流式模式下
//     忽略 tool_choice→ 直接落 false 会把真正支持工具的上游钉死在 Chat Completions。
func decideResponsesProbeSupport(status int, body []byte) bool {
	if isResponsesProbeModelUnavailable(status, body) {
		return true // The model error says nothing negative about the endpoint.
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return false
	}
	if status < 200 || status >= 300 {
		return true
	}
	return responsesProbeBodyHasFunctionCall(body)
}

// isResponsesProbeModelUnavailable 判断 400/404 是否只是在说探测模型不可用
// (错误码/类型为 model_not_found 等,或错误文案明确说模型不存在/不可用)。
func isResponsesProbeModelUnavailable(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		return false
	}
	for _, path := range []string{"error.code", "error.type", "response.error.code", "response.error.type"} {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, path).String())) {
		case "model_not_found", "model_not_available", "unsupported_model", "invalid_model":
			return true
		}
	}
	return isExplicitOpenAIModelAvailabilityMessage(extractUpstreamErrorMessage(body))
}

// responsesProbeBodyHasFunctionCall 判断非流式 Responses 响应体的 output 数组里
// 是否存在 function_call 输出项。
func responsesProbeBodyHasFunctionCall(body []byte) bool {
	output := gjson.GetBytes(body, "output")
	if !output.IsArray() {
		return false
	}
	for _, item := range output.Array() {
		if strings.TrimSpace(item.Get("type").String()) == "function_call" {
			return true
		}
	}
	return false
}

// responsesProbeNeedsStreamConfirm 判断一次能下结论的 2xx 首探结果是否需要再用流式
// 补探确认工具能力。
//
// 触发条件就是「2xx、能下结论、但 output 里没有 function_call」——这类响应在当前
// 判定下会落到 supported=false。第三方 shim 在非流式模式下忽略 tool_choice=required、
// 只回一条普通 message 是真实存在的上游形态（vip.mdkj.lol 的 ChatGPT-Pro 账号），
// 直接用一次非流式结果落 false 会让网关把 Codex 的 tools 请求降级到 Chat Completions。
func responsesProbeNeedsStreamConfirm(status int, body []byte) bool {
	if status < 200 || status >= 300 {
		return false
	}
	if isResponsesProbeModelUnavailable(status, body) {
		return false
	}
	return !responsesProbeBodyHasFunctionCall(body)
}

// responsesStreamProbeOutcome 是流式补探的三种结论。
type responsesStreamProbeOutcome int

const (
	// responsesStreamProbeUnknown 表示补探没有给出可用证据（非 2xx、网络错误、
	// 无 terminal event、failed、模型/预算截断、读体失败）→ 调用方保持 unknown。
	responsesStreamProbeUnknown responsesStreamProbeOutcome = iota
	// responsesStreamProbeHasFunctionCall 表示补探真的产出了 function_call → supported=true。
	responsesStreamProbeHasFunctionCall
	// responsesStreamProbeNoFunctionCall 表示补探跑到终态也没有 function_call
	// → 与首探一致，允许 supported=false。
	responsesStreamProbeNoFunctionCall
)

// classifyResponsesProbeStreamBody 从流式补探的响应体判定工具能力。
//
// 判定来源按 Responses 协议优先级：
//  1. SSE `response.output_item.done` 的 `item.type=function_call`
//  2. SSE `response.completed` / `response.done` 的 `response.output[]`
//  3. 上游忽略 stream:true、直接回整体 JSON 时，退化为非流式判定（output + status）
//
// 只有在看到 terminal event（response.completed / response.done）且此前没有
// function_call 时才允许下「无工具调用」的结论；`response.failed`、`error`、
// `response.incomplete`（max_output_tokens）与「没有任何 terminal event」一律保持
// unknown，避免把一次失败的补探当成能力缺失的证据。
func classifyResponsesProbeStreamBody(body []byte) responsesStreamProbeOutcome {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return responsesStreamProbeUnknown
	}
	if trimmed[0] == '{' && gjson.ValidBytes(trimmed) {
		// 上游忽略 stream:true：整个响应体就是一个 Responses JSON 对象。
		return classifyResponsesProbeUnaryBody(trimmed)
	}

	outcome := responsesStreamProbeUnknown
	sawTerminal := false

	forEachOpenAISSEFrame(string(trimmed), func(eventType string, data []byte) {
		switch eventType {
		case "response.output_item.done":
			// done 事件里的 function_call 是硬证据：即便事件顺序异常（终态先到），
			// 也不允许它被「无 function_call」的结论吃掉。
			if responsesProbeItemIsFunctionCall(gjson.GetBytes(data, "item")) {
				outcome = responsesStreamProbeHasFunctionCall
			}
		case "response.completed", "response.done", "response.incomplete":
			if outcome == responsesStreamProbeHasFunctionCall || sawTerminal {
				return
			}
			response := gjson.GetBytes(data, "response")
			if !response.IsObject() {
				response = gjson.ParseBytes(data)
			}
			switch strings.TrimSpace(response.Get("status").String()) {
			case "failed", "cancelled", "canceled":
				return // 上游自己失败/取消：不构成能力证据，保持 unknown。
			case "incomplete":
				if strings.TrimSpace(response.Get("incomplete_details.reason").String()) == "max_output_tokens" {
					return
				}
			}
			output := response.Get("output")
			if !output.IsArray() {
				output = gjson.GetBytes(data, "output")
			}
			for _, item := range output.Array() {
				if responsesProbeItemIsFunctionCall(item) {
					outcome = responsesStreamProbeHasFunctionCall
					return
				}
			}
			sawTerminal = true
			outcome = responsesStreamProbeNoFunctionCall
		case "response.cancelled", "response.canceled", "response.failed", "error":
			// 上游在流里失败/取消/报错：没有能力证据，保持 unknown。
			// 已经拿到的 function_call 是硬证据，不被后续失败事件覆盖。
			if outcome != responsesStreamProbeHasFunctionCall {
				outcome = responsesStreamProbeUnknown
			}
			sawTerminal = true
		}
	})

	if outcome == responsesStreamProbeHasFunctionCall {
		return outcome
	}
	if sawTerminal && outcome == responsesStreamProbeNoFunctionCall {
		return responsesStreamProbeNoFunctionCall
	}
	return responsesStreamProbeUnknown
}

// classifyResponsesProbeUnaryBody 对整体 JSON 形态的 Responses 响应做工具能力判定，
// 语义与 responsesProbeVerdictIsConclusive + responsesProbeBodyHasFunctionCall 一致：
// 只有「跑完了且没有 function_call」才下否定结论。
func classifyResponsesProbeUnaryBody(body []byte) responsesStreamProbeOutcome {
	if responsesProbeBodyHasFunctionCall(body) {
		return responsesStreamProbeHasFunctionCall
	}
	switch strings.TrimSpace(gjson.GetBytes(body, "status").String()) {
	case "failed":
		return responsesStreamProbeUnknown
	case "incomplete":
		if strings.TrimSpace(gjson.GetBytes(body, "incomplete_details.reason").String()) == "max_output_tokens" {
			return responsesStreamProbeUnknown
		}
	}
	return responsesStreamProbeNoFunctionCall
}

// responsesProbeItemIsFunctionCall 判断一个 Responses output item 是否为 function_call。
func responsesProbeItemIsFunctionCall(item gjson.Result) bool {
	return item.IsObject() && strings.TrimSpace(item.Get("type").String()) == "function_call"
}
