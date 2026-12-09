package openai_compat

// ExtraKeyResponsesForceStream 是 accounts.extra JSON 中存储「非流式
// /v1/responses 请求强制改走上游流式」的账号级开关键名。
//
// 值类型为 bool，键缺失或类型不匹配均按 false 处理——即保持存量行为：
// 客户端 stream=false 时上游仍收到非流式请求。
//
// 背景：部分第三方 OpenAI 兼容 shim（记录的现网案例为 mdkj）对非流式
// /v1/responses 请求返回泛化的 invalid_request_error 400，而同一账号、同一
// 模型的流式请求大量成功。打开本开关后，网关把上游请求的 stream 改成 true，
// 读完 SSE 再用 terminal response 对象聚合成非流式 JSON 回写给客户端，
// 客户端看到的仍然是 stream=false 的语义。
const ExtraKeyResponsesForceStream = "openai_responses_force_stream"

// ResponsesForceStreamEnabled 判断账号是否打开「非流式 Responses 强制上游流式」。
//
// 只认布尔 true：键缺失、nil、字符串 "true"、数字 1 一律返回 false，
// 保证后台误写脏值时退回存量行为而不是意外改写上游协议。
func ResponsesForceStreamEnabled(extra map[string]any) bool {
	if extra == nil {
		return false
	}
	enabled, ok := extra[ExtraKeyResponsesForceStream].(bool)
	return ok && enabled
}
