package service

import "strings"

// OpsSLAOutcomeVersion 标识终因口径版本。写入口径升级时递增；旧行（NULL）按
// 可证明的 owner/phase/source/业务标志做保守兼容，聚合桶记录其构建时的版本。
// Version 2 excludes upstream 403 audit rows from successful requests.
const OpsSLAOutcomeVersion = 2

// OpsSLAOutcome 是一次失败（或恢复尝试）的结构化终因。SLA 只统计“真实网关或
// 上游的终态失败”：Counted() 为 true 的终因进入失败分子；业务拒绝、客户端主动
// 取消与本地策略拒绝保留错误明细但不进入 SLA；证据不足的终因单列为未知，不冒充
// 真实失败也不冒充业务拒绝。
type OpsSLAOutcome string

const (
	// Counted: 真实网关或上游的终态失败。
	OpsSLAOutcomeGatewayError         OpsSLAOutcome = "gateway_error"
	OpsSLAOutcomeRoutingFailure       OpsSLAOutcome = "routing_failure"
	OpsSLAOutcomeUpstreamTimeout      OpsSLAOutcome = "upstream_timeout"
	OpsSLAOutcomeUpstreamFailure      OpsSLAOutcome = "upstream_failure"
	OpsSLAOutcomeUpstreamAccountAuth  OpsSLAOutcome = "upstream_account_auth"
	OpsSLAOutcomeUpstreamCapacity     OpsSLAOutcome = "upstream_capacity"
	OpsSLAOutcomeUpstreamAccountQuota OpsSLAOutcome = "upstream_account_quota"
	OpsSLAOutcomeUpstreamStreamBroken OpsSLAOutcome = "upstream_stream_broken"

	// Excluded: 业务拒绝、客户端主动取消、本地策略/配置拒绝。
	OpsSLAOutcomeClientBalance         OpsSLAOutcome = "client_insufficient_balance"
	OpsSLAOutcomeClientQuota           OpsSLAOutcome = "client_quota_exhausted"
	OpsSLAOutcomeClientSubscription    OpsSLAOutcome = "client_subscription_limit"
	OpsSLAOutcomeClientRateLimited     OpsSLAOutcome = "client_rate_limited"
	OpsSLAOutcomeClientAuth            OpsSLAOutcome = "client_auth_rejected"
	OpsSLAOutcomeClientRequestInvalid  OpsSLAOutcome = "client_request_invalid"
	OpsSLAOutcomeClientModelNotAllowed OpsSLAOutcome = "client_model_not_allowed"
	OpsSLAOutcomeContentPolicyRejected OpsSLAOutcome = "content_policy_rejected"
	OpsSLAOutcomeClientCancelled       OpsSLAOutcome = "client_cancelled"
	OpsSLAOutcomeLocalPolicyDenied     OpsSLAOutcome = "local_policy_denied"
	OpsSLAOutcomeLocalModelConfig      OpsSLAOutcome = "local_model_configuration"
	OpsSLAOutcomeModelPriceUnavailable OpsSLAOutcome = "model_price_unavailable"

	// Non-failure: 重试过程中的上游错误，最终请求已成功。
	OpsSLAOutcomeRecoveredAttempt OpsSLAOutcome = "recovered_attempt"

	// Unknown: 证据不足以归因。
	OpsSLAOutcomeUnknown OpsSLAOutcome = "unknown"
)

// opsSLACountedOutcomes 是进入 SLA 失败分子的终因全集（与 Counted() 保持同步）。
var opsSLACountedOutcomes = []OpsSLAOutcome{
	OpsSLAOutcomeGatewayError,
	OpsSLAOutcomeRoutingFailure,
	OpsSLAOutcomeUpstreamTimeout,
	OpsSLAOutcomeUpstreamFailure,
	OpsSLAOutcomeUpstreamAccountAuth,
	OpsSLAOutcomeUpstreamCapacity,
	OpsSLAOutcomeUpstreamAccountQuota,
	OpsSLAOutcomeUpstreamStreamBroken,
}

// OpsSLACountedOutcomeNames 返回进入失败分子的终因名单（SQL 谓词用）。
func OpsSLACountedOutcomeNames() []string {
	out := make([]string, 0, len(opsSLACountedOutcomes))
	for _, outcome := range opsSLACountedOutcomes {
		out = append(out, string(outcome))
	}
	return out
}

// Counted 报告该终因是否计入 SLA 失败分子。
func (o OpsSLAOutcome) Counted() bool {
	switch o {
	case OpsSLAOutcomeGatewayError,
		OpsSLAOutcomeRoutingFailure,
		OpsSLAOutcomeUpstreamTimeout,
		OpsSLAOutcomeUpstreamFailure,
		OpsSLAOutcomeUpstreamAccountAuth,
		OpsSLAOutcomeUpstreamCapacity,
		OpsSLAOutcomeUpstreamAccountQuota,
		OpsSLAOutcomeUpstreamStreamBroken:
		return true
	}
	return false
}

// Known 报告终因是否已有明确归属（未知或空串不算）。
func (o OpsSLAOutcome) Known() bool {
	return o != "" && o != OpsSLAOutcomeUnknown
}

// NormalizeOpsSLAOutcome 将库中读出的字符串收敛为合法终因，无法识别时归为未知。
func NormalizeOpsSLAOutcome(raw string) OpsSLAOutcome {
	value := OpsSLAOutcome(strings.TrimSpace(raw))
	if value == "" {
		return ""
	}
	switch value {
	case OpsSLAOutcomeGatewayError, OpsSLAOutcomeRoutingFailure, OpsSLAOutcomeUpstreamTimeout,
		OpsSLAOutcomeUpstreamFailure, OpsSLAOutcomeUpstreamAccountAuth, OpsSLAOutcomeUpstreamCapacity,
		OpsSLAOutcomeUpstreamAccountQuota, OpsSLAOutcomeUpstreamStreamBroken,
		OpsSLAOutcomeClientBalance, OpsSLAOutcomeClientQuota, OpsSLAOutcomeClientSubscription,
		OpsSLAOutcomeClientRateLimited, OpsSLAOutcomeClientAuth, OpsSLAOutcomeClientRequestInvalid,
		OpsSLAOutcomeClientModelNotAllowed, OpsSLAOutcomeContentPolicyRejected,
		OpsSLAOutcomeClientCancelled, OpsSLAOutcomeLocalPolicyDenied, OpsSLAOutcomeLocalModelConfig,
		OpsSLAOutcomeModelPriceUnavailable, OpsSLAOutcomeRecoveredAttempt, OpsSLAOutcomeUnknown:
		return value
	}
	return OpsSLAOutcomeUnknown
}

// OpsSLAOutcomeInput 汇总归类所需证据。所有字段都来自可核实的上下文、错误体或
// 上游尝试事件；缺失的证据保持空值，由分类函数归为未知而不是猜测。
type OpsSLAOutcomeInput struct {
	// Explicit 是拒绝源显式登记的终因（余额/订阅/鉴权/额度/缺价等），优先采用。
	Explicit OpsSLAOutcome

	StatusCode int
	ErrorType  string
	Code       string
	Message    string

	Phase  string
	Owner  string
	Source string

	// Recovered 表示该行是重试过程中的上游错误，最终请求已成功。
	Recovered bool
	// StreamFailure 表示 2xx 响应内的带内失败。
	StreamFailure bool
	// RequestScoped 表示失败由请求内容决定（上游归因不参与）。
	RequestScoped bool
	// ContextCancelled 表示请求因客户端取消/断开而终止。
	ContextCancelled bool
	// AccountAuthStage 表示最后一次上游尝试停在网关取凭据/账号鉴权阶段。
	AccountAuthStage bool
	// UpstreamStatusCode/UpstreamMessage 是最终上游尝试的状态与文本（可为空）。
	UpstreamStatusCode *int
	UpstreamMessage    string
	UpstreamAttempted  bool
	// LocalModelConfiguration / RoutingCapacityLimited 是网关本地策略标记。
	LocalModelConfiguration bool
	RoutingCapacityLimited  bool
	// PriceUnavailable 表示本站缺价拒绝。
	PriceUnavailable bool
}

// ClassifyOpsSLAOutcome 按终因归属一次失败。规则顺序：
// 1) 拒绝源显式终因；2) 已恢复尝试；3) 本站缺价与本地模型策略；4) 客户端取消；
// 5) 本地业务限制/入口鉴权/请求参数（按错误码与消息）；6) 内容策略；
// 7) 上游账号鉴权、容量、欠费、超时、故障（按最终上游尝试与文本）；8) 网关/调度。
// 其余归为未知，交由调用方单列量化。
func ClassifyOpsSLAOutcome(in OpsSLAOutcomeInput) OpsSLAOutcome {
	if explicit := NormalizeOpsSLAOutcome(string(in.Explicit)); explicit != "" {
		return explicit
	}
	if in.Recovered {
		return OpsSLAOutcomeRecoveredAttempt
	}
	if in.PriceUnavailable {
		return OpsSLAOutcomeModelPriceUnavailable
	}
	if in.LocalModelConfiguration {
		return OpsSLAOutcomeLocalModelConfig
	}
	if in.ContextCancelled {
		return OpsSLAOutcomeClientCancelled
	}

	code := strings.ToUpper(strings.TrimSpace(in.Code))
	errType := strings.ToLower(strings.TrimSpace(in.ErrorType))
	message := strings.TrimSpace(in.Message)
	lowerMessage := strings.ToLower(message)
	upstreamMessage := strings.TrimSpace(in.UpstreamMessage)
	lowerUpstream := strings.ToLower(upstreamMessage)

	// 入口鉴权与本地业务限制（请求在网关侧被拒，未出网）。
	if outcome, ok := opsSLAOutcomeForLocalRejection(code, lowerMessage); ok {
		return outcome
	}

	// 内容策略拒绝（须与上游账号失效 403 区分：后者见下方上游分支）。
	if opsSLAOutcomeIsContentPolicy(errType, code, lowerMessage) && !in.AccountAuthStage {
		return OpsSLAOutcomeContentPolicyRejected
	}

	// 上游账号取凭据/鉴权阶段失败：真实上游账号鉴权失败，计入。
	if in.AccountAuthStage {
		return OpsSLAOutcomeUpstreamAccountAuth
	}

	// 上游尝试可核实：按最终尝试状态与文本区分容量、欠费、鉴权、超时、故障。
	upstreamStatus := 0
	if in.UpstreamStatusCode != nil {
		upstreamStatus = *in.UpstreamStatusCode
	}
	if in.UpstreamAttempted || upstreamStatus > 0 || lowerUpstream != "" {
		if outcome, ok := opsSLAOutcomeForUpstream(upstreamStatus, lowerUpstream, errType, lowerMessage); ok {
			return outcome
		}
	}
	if in.StreamFailure {
		return OpsSLAOutcomeUpstreamStreamBroken
	}
	if outcome, ok := opsSLAOutcomeForUpstream(0, "", errType, lowerMessage); ok {
		return outcome
	}

	if in.RoutingCapacityLimited {
		// 无可调度账号（模型不支持/容量策略）属本地策略拒绝，不计 SLA。
		return OpsSLAOutcomeClientModelNotAllowed
	}

	switch strings.ToLower(strings.TrimSpace(in.Phase)) {
	case "routing":
		return OpsSLAOutcomeRoutingFailure
	case "network":
		return OpsSLAOutcomeUpstreamTimeout
	case "internal", "upstream", "account_auth":
		return OpsSLAOutcomeGatewayError
	}
	if in.StatusCode >= 400 {
		switch {
		case strings.EqualFold(strings.TrimSpace(in.Owner), "provider"):
			return OpsSLAOutcomeUpstreamFailure
		case strings.EqualFold(strings.TrimSpace(in.Owner), "platform"):
			return OpsSLAOutcomeGatewayError
		}
	}
	return OpsSLAOutcomeUnknown
}

// FinalizeOpsSLAOutcome 在最终上游字段合并后，用落库行字段复核终因。
//
// 顺序遵循“以实际终因和可验证归属优先”：
//  1. 显式终因（拒绝源登记、已恢复尝试）优先，未知允许被最终上游证据补全；
//  2. 内容策略、本站缺价、本地模型策略、客户端取消分别归位；
//  3. 最终上游尝试（含 account_auth 阶段）决定真实失败归属；
//  4. 仍无证据时，按错误码/文本识别本地业务限制；只被旧业务标签命中且归属为
//     客户端的行按本地策略拒绝处理（保留明细、排除 SLA），归属为 provider 的行
//     单列未知，不冒充真实失败。
func FinalizeOpsSLAOutcome(entry *OpsInsertErrorLogInput) OpsSLAOutcome {
	if entry == nil {
		return OpsSLAOutcomeUnknown
	}
	explicit := NormalizeOpsSLAOutcome(string(entry.SLAOutcome))
	if explicit != "" && explicit != OpsSLAOutcomeUnknown {
		return explicit
	}

	errType := strings.ToLower(strings.TrimSpace(entry.ErrorType))
	message := strings.TrimSpace(entry.ErrorMessage)
	code := strings.TrimSpace(entry.ErrorCode)

	// 本站缺价与本地模型策略：由拒绝点或错误码/类型显式表达。
	if outcome, ok := opsSLAOutcomeForLocalRejection(strings.ToUpper(code), strings.ToLower(message)); ok &&
		(outcome == OpsSLAOutcomeModelPriceUnavailable || outcome == OpsSLAOutcomeLocalModelConfig) {
		return outcome
	}
	if errType == string(OpsSLAOutcomeModelPriceUnavailable) || strings.EqualFold(code, string(OpsSLAOutcomeModelPriceUnavailable)) {
		return OpsSLAOutcomeModelPriceUnavailable
	}

	// 最终上游证据（账号鉴权阶段事件、上游状态码与文本）。
	if outcome, ok := opsSLAOutcomeFromFinalUpstream(entry); ok {
		return outcome
	}

	// 网关侧业务限制原因（拒绝源留下的结构化原因）优先于旧布尔标签与状态码。
	if outcome := OpsSLAOutcomeForClientBusinessLimitedReason(entry.ClientBusinessLimitedReason); outcome != "" {
		return outcome
	}

	// 现有分类器已经判断出的本地业务限制 / 内容策略 / 客户端取消。
	if outcome, ok := opsSLAOutcomeForLocalRejection(strings.ToUpper(code), strings.ToLower(message)); ok {
		return outcome
	}
	if opsSLAOutcomeIsContentPolicy(errType, strings.ToUpper(code), strings.ToLower(message)) {
		return OpsSLAOutcomeContentPolicyRejected
	}
	// 本站回写的客户端侧错误类型（参数错误/模型不存在/权限）由请求内容或权限决定。
	if outcome, ok := opsSLAOutcomeForClientErrorType(errType, code); ok {
		return outcome
	}
	// 499：客户端在响应提交前断开，但状态码本身不是取消证据——它也可能来自上游
	// 失败后客户端先离开。三个分支：
	//   1) 有最终上游证据 → 已由上面的上游分支归位（真实上游断流/失败计入）；
	//   2) 无上游证据但有显式取消码或"context canceled"文本 → client_cancelled；
	//   3) 只有 499、无任何取消证据 → 落到末尾按归属判定，provider/platform 仍计入，
	//      其余留给未知，不反推。
	if entry.StatusCode == opsSLAStatusClientClosedRequest &&
		!opsSLAHasFinalUpstreamEvidence(entry) && opsSLAOutcomeIsClientCancelText(message) {
		return OpsSLAOutcomeClientCancelled
	}
	if entry.IsBusinessLimited {
		// 旧业务标签只对客户端归属的行有解释力：客户端归属意味着网关侧拒绝，
		// 不进入 SLA 失败分子。provider/platform 的行必须靠上游证据，否则未知。
		owner := strings.ToLower(strings.TrimSpace(entry.ErrorOwner))
		if owner != "provider" && owner != "platform" {
			if outcome := opsSLAOutcomeForLegacyClientLimit(errType, entry.ErrorPhase); outcome != "" {
				return outcome
			}
			return OpsSLAOutcomeLocalPolicyDenied
		}
	}
	if entry.StatusCode >= 400 {
		switch strings.ToLower(strings.TrimSpace(entry.ErrorOwner)) {
		case "provider":
			return OpsSLAOutcomeUpstreamFailure
		case "platform":
			return OpsSLAOutcomeGatewayError
		}
	}
	return OpsSLAOutcomeUnknown
}

// opsSLAOutcomeIsClientCancelText 报告文本是否给出「客户端主动取消/断开」的确证。
// 必须是显式取消语义，不能由状态码推断。
func opsSLAOutcomeIsClientCancelText(lowerMessage string) bool {
	if strings.TrimSpace(lowerMessage) == "" {
		return false
	}
	for _, token := range []string{
		"context canceled", "context cancelled", "client cancelled", "client canceled",
		"client disconnected", "client closed request", "request canceled by client",
		"request cancelled by client", "client went away",
	} {
		if strings.Contains(lowerMessage, token) {
			return true
		}
	}
	return false
}

// opsSLAStatusClientClosedRequest 是客户端在响应提交前断开时网关记录的状态码。
const opsSLAStatusClientClosedRequest = 499

// opsSLAHasFinalUpstreamEvidence 报告落库行上是否留有最终上游尝试的证据。
func opsSLAHasFinalUpstreamEvidence(entry *OpsInsertErrorLogInput) bool {
	if entry == nil {
		return false
	}
	if entry.UpstreamStatusCode != nil {
		return true
	}
	if entry.UpstreamErrorMessage != nil && strings.TrimSpace(*entry.UpstreamErrorMessage) != "" {
		return true
	}
	for i := len(entry.UpstreamErrors) - 1; i >= 0; i-- {
		if entry.UpstreamErrors[i] != nil {
			return true
		}
	}
	return false
}

// opsSLAOutcomeForLegacyClientLimit 把旧业务标签命中的客户端行映射到具体排除桶，
// 让“业务错误”在分布里仍可分辨，而不是统一压成一个标签。
func opsSLAOutcomeForLegacyClientLimit(errType, phase string) OpsSLAOutcome {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "billing":
		return OpsSLAOutcomeClientBalance
	case "concurrency":
		return OpsSLAOutcomeClientRateLimited
	case "auth":
		return OpsSLAOutcomeClientAuth
	}
	if strings.Contains(errType, "rate_limit") {
		return OpsSLAOutcomeClientRateLimited
	}
	return ""
}

// opsSLAOutcomeFromFinalUpstream 只看落库行上的最终上游证据：账号鉴权阶段事件、
// 上游状态码与文本。内容策略与本地业务拒绝不在此处翻转。
func opsSLAOutcomeFromFinalUpstream(entry *OpsInsertErrorLogInput) (OpsSLAOutcome, bool) {
	errType := strings.ToLower(strings.TrimSpace(entry.ErrorType))
	message := strings.ToLower(strings.TrimSpace(entry.ErrorMessage))
	if opsSLAOutcomeIsContentPolicy(errType, "", message) {
		return "", false
	}
	if outcome, ok := opsSLAOutcomeForLocalRejection("", message); ok && outcome.Known() {
		return "", false
	}
	stage := ""
	for i := len(entry.UpstreamErrors) - 1; i >= 0; i-- {
		if event := entry.UpstreamErrors[i]; event != nil {
			stage = strings.TrimSpace(event.Stage)
			break
		}
	}
	if stage == "account_auth" || strings.EqualFold(strings.TrimSpace(entry.ErrorPhase), "account_auth") {
		return OpsSLAOutcomeUpstreamAccountAuth, true
	}
	upstreamStatus := 0
	if entry.UpstreamStatusCode != nil {
		upstreamStatus = *entry.UpstreamStatusCode
	}
	upstreamMessage := ""
	if entry.UpstreamErrorMessage != nil {
		upstreamMessage = strings.ToLower(strings.TrimSpace(*entry.UpstreamErrorMessage))
	}
	return opsSLAOutcomeForUpstream(upstreamStatus, upstreamMessage, errType, message)
}

// OpsSLAOutcomeForClientBusinessLimitedReason 把网关侧业务限制原因映射为结构化终因。
// 拒绝源在打旧业务标签（is_business_limited）时同步登记终因，落库行因此不依赖
// 状态码或错误文案来猜归属。
func OpsSLAOutcomeForClientBusinessLimitedReason(reason string) OpsSLAOutcome {
	switch strings.TrimSpace(reason) {
	case OpsClientBusinessLimitedReasonLocalModelConfiguration:
		return OpsSLAOutcomeLocalModelConfig
	case OpsClientBusinessLimitedReasonLocalPolicyDenied:
		return OpsSLAOutcomeLocalPolicyDenied
	case OpsClientBusinessLimitedReasonLocalFeatureGate:
		return OpsSLAOutcomeLocalPolicyDenied
	case OpsClientBusinessLimitedReasonIPRestriction:
		return OpsSLAOutcomeClientAuth
	case OpsClientBusinessLimitedReasonAPIKeyGroupUnavailable:
		return OpsSLAOutcomeClientAuth
	case OpsClientBusinessLimitedReasonAPIKeyGroupUnassigned:
		return OpsSLAOutcomeClientAuth
	}
	return ""
}

// opsSLAOutcomeForClientErrorType 按客户端侧错误类型归位：这些类型由本站回写给
// 调用方，失败由请求内容/权限决定，不能计成网关或上游故障。
func opsSLAOutcomeForClientErrorType(errType, code string) (OpsSLAOutcome, bool) {
	for _, value := range []string{errType, strings.ToLower(strings.TrimSpace(code))} {
		switch value {
		case "invalid_request_error", "request_too_large", "not_found_error":
			return OpsSLAOutcomeClientRequestInvalid, true
		case "model_not_found":
			return OpsSLAOutcomeClientModelNotAllowed, true
		case "permission_error", "forbidden_error":
			return OpsSLAOutcomeClientAuth, true
		case "authentication_error":
			return OpsSLAOutcomeClientAuth, true
		}
	}
	return "", false
}

// opsSLAOutcomeKnownErrorType 报告错误类型是否属于本站可识别集合。未识别的类型
// 只说明网关兜底写过一条记录，不能作为“归属已核实”的证据。
func opsSLAOutcomeKnownErrorType(errType string) bool {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "authentication_error", "permission_error", "forbidden_error", "invalid_request_error",
		"not_found_error", "model_not_found", "request_too_large", "billing_error", "subscription_error",
		"rate_limit_error", "upstream_error", "overloaded_error", "api_error", "server_error",
		"internal_error", "service_unavailable_error", "network_error", "timeout_error",
		"content_policy_violation", "cyber_policy_violation":
		return true
	}
	return false
}

func opsSLAOutcomeForLocalRejection(code, lowerMessage string) (OpsSLAOutcome, bool) {
	switch code {
	case "INSUFFICIENT_BALANCE":
		return OpsSLAOutcomeClientBalance, true
	case "CLIENT_CANCELLED", "CLIENT_CANCELED", "CONTEXT_CANCELED", "CONTEXT_CANCELLED", "REQUEST_CANCELLED", "REQUEST_CANCELED":
		return OpsSLAOutcomeClientCancelled, true
	case "API_KEY_QUOTA_EXHAUSTED", "USAGE_LIMIT_EXCEEDED":
		return OpsSLAOutcomeClientQuota, true
	case "SUBSCRIPTION_NOT_FOUND", "SUBSCRIPTION_INVALID":
		return OpsSLAOutcomeClientSubscription, true
	case "API_KEY_EXPIRED", "API_KEY_DISABLED", "API_KEY_REQUIRED", "INVALID_API_KEY",
		"USER_NOT_FOUND", "USER_INACTIVE", "GROUP_DELETED", "GROUP_DISABLED", "GROUP_NOT_ALLOWED",
		"ACCESS_DENIED":
		return OpsSLAOutcomeClientAuth, true
	case "API_KEY_IN_QUERY_DEPRECATED", "API_KEY_QUERY_DEPRECATED":
		return OpsSLAOutcomeClientRequestInvalid, true
	}
	if strings.Contains(lowerMessage, "insufficient account balance") ||
		strings.Contains(lowerMessage, "insufficient balance") {
		// 本地余额拒绝消息（APIKeyAuth 余额阈值回退）。
		return OpsSLAOutcomeClientBalance, true
	}
	if strings.Contains(lowerMessage, "no active subscription found for this group") ||
		strings.Contains(lowerMessage, "subscription is invalid or expired") {
		return OpsSLAOutcomeClientSubscription, true
	}
	if strings.Contains(lowerMessage, "too many pending requests") ||
		strings.Contains(lowerMessage, "concurrency limit exceeded") ||
		strings.Contains(lowerMessage, "requests-per-minute limit exceeded") ||
		strings.Contains(lowerMessage, "image generation concurrency limit exceeded") {
		return OpsSLAOutcomeClientRateLimited, true
	}
	if strings.Contains(lowerMessage, "daily usage limit exceeded") ||
		strings.Contains(lowerMessage, "weekly usage limit exceeded") ||
		strings.Contains(lowerMessage, "monthly usage limit exceeded") ||
		strings.Contains(lowerMessage, "usage quota exhausted for this platform") ||
		strings.Contains(lowerMessage, "额度已用完") ||
		strings.Contains(lowerMessage, "小时限额已用完") ||
		strings.Contains(lowerMessage, "日限额已用完") ||
		strings.Contains(lowerMessage, "天限额已用完") {
		return OpsSLAOutcomeClientQuota, true
	}
	if strings.Contains(lowerMessage, "api key in query parameter is deprecated") ||
		strings.Contains(lowerMessage, "query parameter api_key is deprecated") {
		return OpsSLAOutcomeClientRequestInvalid, true
	}
	return "", false
}

func opsSLAOutcomeIsContentPolicy(errType, code, lowerMessage string) bool {
	if strings.Contains(errType, "cyber_policy") || strings.Contains(errType, "content_policy") {
		return true
	}
	text := strings.ToLower(code + " " + lowerMessage)
	for _, token := range []string{"content policy", "content_policy", "safety policy", "moderation", "blocked keyword", "new_sensitive", "content_filter", "cyber_policy_session_blocked"} {
		if strings.Contains(text, token) {
			return true
		}
	}
	return false
}

func opsSLAOutcomeForUpstream(status int, lowerUpstream, errType, lowerMessage string) (OpsSLAOutcome, bool) {
	text := lowerUpstream + " " + lowerMessage
	if status == 0 {
		// 文本型证据（上游错误上下文缺失状态码时）。
		switch {
		case opsSLAOutcomeUpstreamQuotaText(text):
			return OpsSLAOutcomeUpstreamAccountQuota, true
		case opsSLAOutcomeUpstreamAuthText(text):
			return OpsSLAOutcomeUpstreamAccountAuth, true
		case opsSLAOutcomeTimeoutText(text, errType):
			return OpsSLAOutcomeUpstreamTimeout, true
		case status >= 500:
			return OpsSLAOutcomeUpstreamFailure, true
		}
		return "", false
	}
	switch {
	case opsSLAOutcomeUpstreamQuotaText(text) && (status == 402 || status == 403 || status == 429 || status == 400):
		return OpsSLAOutcomeUpstreamAccountQuota, true
	case opsSLAOutcomeUpstreamAuthText(text) && (status == 401 || status == 403):
		return OpsSLAOutcomeUpstreamAccountAuth, true
	case status == 429 || status == 529:
		// 真实上游容量耗尽/过载造成服务失败，计入；本地限流在更早分支已排除。
		return OpsSLAOutcomeUpstreamCapacity, true
	case status >= 500:
		return OpsSLAOutcomeUpstreamFailure, true
	case status == 408 || opsSLAOutcomeTimeoutText(text, errType):
		return OpsSLAOutcomeUpstreamTimeout, true
	}
	return "", false
}

func opsSLAOutcomeUpstreamAuthText(text string) bool {
	for _, token := range []string{
		"invalid api key", "api key is invalid", "incorrect api key", "api key not valid",
		"api_key_invalid", "authentication failed", "unauthorized", "account has been deactivated",
		"account deactivated", "account disabled", "account suspended", "organization disabled",
		"organization has been disabled", "organization deactivated", "your account has been blocked",
		"permission_error: account", "credential", "invalid x-api-key", "token expired",
	} {
		if strings.Contains(text, token) {
			return true
		}
	}
	return false
}

func opsSLAOutcomeUpstreamQuotaText(text string) bool {
	for _, token := range []string{
		"insufficient_quota", "insufficient quota", "exceeded your current quota", "quota exceeded",
		"billing hard limit", "billing_hard_limit_reached", "us billing", "credit balance is too low",
		"account balance is insufficient", "余额不足", "额度已用尽", "insufficient credits",
		"payment required", "billing not active", "account is overdue", "欠费",
	} {
		if strings.Contains(text, token) {
			return true
		}
	}
	return false
}

func opsSLAOutcomeTimeoutText(text, errType string) bool {
	if strings.Contains(errType, "network") || strings.Contains(errType, "timeout") {
		return true
	}
	for _, token := range []string{"timeout", "timed out", "deadline exceeded", "connection refused", "connection reset", "i/o timeout", "eof", "broken pipe", "no such host"} {
		if strings.Contains(text, token) {
			return true
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────
// 落库口径与聚合谓词（单一来源）
// ─────────────────────────────────────────────────────────────

// OpsSLAFailurePredicateSQL 返回“该行是否计入 SLA 失败分子”的 SQL 谓词。
//
// statusExpr 是被判定的 HTTP 状态表达式（原始表用 `status_code`，预聚合用
// `client_status_code`）。谓词同时服务新行与旧行：
//   - 新行：读落库快照 sla_counted（由 FinalizeOpsSLAOutcome 判定后写入）；
//   - 旧行（sla_counted IS NULL）：只按可证明的 owner 与业务标志兼容——provider/
//     platform 归属且未标业务限制才计入。client 归属的行（用户参数/入口鉴权/余额）
//     不再因“非业务限制”被算成真实失败，也不被改写成成功。
//
// 未知终因（sla_outcome='unknown'）在 sla_counted 里为 FALSE，因此不进分子，
// 由 OpsSLAUnknownPredicateSQL 单独量化，不冒充真实失败也不冒充业务拒绝。
func OpsSLAFailurePredicateSQL(statusExpr string) string {
	return "COALESCE(" + statusExpr + ", 0) >= 400 AND COALESCE(sla_counted, " +
		"CASE WHEN is_business_limited THEN FALSE " +
		"ELSE error_owner IN ('provider', 'platform') END)"
}

// OpsSLAUnknownPredicateSQL 返回“终因无法归因”的 SQL 谓词，用于把归属不足的行
// 单独量化。旧行没有终因记录，不计入未知（它们由旧口径谓词兼容）。
func OpsSLAUnknownPredicateSQL(statusExpr string) string {
	return "COALESCE(" + statusExpr + ", 0) >= 400 AND sla_outcome = 'unknown'"
}

// OpsSLABusinessLimitedPredicateSQL 返回展示用的“业务限制”谓词：保留旧标签语义，
// 与 SLA 分子谓词并列存在，互不改写。
func OpsSLABusinessLimitedPredicateSQL(statusExpr string) string {
	return "COALESCE(" + statusExpr + ", 0) >= 400 AND is_business_limited"
}
