package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// incompleteCompatErrorResult 为「上游已受理并计费、但最终以错误收尾」的兼容路径
// 构造一条可入账的空用量 result。token 保持真实零值，交给计费链打
// usage_incomplete 标记，供对账按 upstream_request_id 回填；这样请求不会在
// usage_logs 里整条消失（grok 内容策略拦截就是这种形态：上游已按 prompt 计费，
// 本站原本一行都不落）。
func (s *OpenAIGatewayService) incompleteCompatErrorResult(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	requestedModel ...string,
) *OpenAIForwardResult {
	model := ""
	if len(requestedModel) > 0 {
		model = strings.TrimSpace(requestedModel[0])
	}
	result := &OpenAIForwardResult{
		Usage:         OpenAIUsage{},
		Model:         model,
		BillingModel:  model,
		UpstreamModel: model,
	}
	if resp != nil {
		result.RequestID = firstNonEmpty(resp.Header.Get("x-request-id"), resp.Header.Get("xai-request-id"))
		result.UpstreamHeaders = resp.Header
	}
	if account != nil {
		result.UpstreamEndpoint = GetActualOpenAIUpstreamEndpoint(c)
	}
	return result
}
