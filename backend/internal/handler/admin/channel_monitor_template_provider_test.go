//go:build unit

package admin

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 回归 channel-monitor-templates 的 provider oneof 白名单：
// 历史缺陷是这里停在 openai/anthropic/gemini/grok/qwen 五值，而 service 层
// validateProvider / monitorProviders 允许 antigravity kimi zhipu deepseek minimax qwen，
// 于是管理端给 kimi/zhipu/deepseek/minimax/antigravity 建监控模板被 400 挡下，
// 而同一 provider 的监控项本身能建。下面两个测试分别锁 tag 内容与真实 binding 行为。

// tplProviderOneofFromBindingTag 从结构体字段的 binding tag 里取出 oneof 取值列表。
// 直接反射真实 tag，避免测试自己再手抄一份白名单（手抄副本同样会漂移）。
func tplProviderOneofFromBindingTag(t *testing.T, target any) []string {
	t.Helper()

	field, ok := reflect.TypeOf(target).FieldByName("Provider")
	require.True(t, ok, "request struct should have a Provider field")

	tag := field.Tag.Get("binding")
	require.NotEmpty(t, tag, "Provider field should carry a binding tag")

	var oneof string
	for _, part := range strings.Split(tag, ",") {
		if strings.HasPrefix(part, "oneof=") {
			oneof = strings.TrimPrefix(part, "oneof=")
		}
	}
	require.NotEmpty(t, oneof, "Provider binding tag should constrain values with oneof=, got %q", tag)

	return strings.Fields(oneof)
}

// TestChannelMonitorTemplateProviderOneofMatchesServiceAllowlist 锁定 handler 的 oneof
// 与 service 层 monitorProviders 逐值相等：service 是唯一真源，任何一侧增删 provider
// 而未同步另一侧都会在这里失败。
func TestChannelMonitorTemplateProviderOneofMatchesServiceAllowlist(t *testing.T) {
	handlerValues := tplProviderOneofFromBindingTag(t, channelMonitorTemplateCreateRequest{})
	serviceValues := service.MonitorProviderValues()

	handlerSorted := append([]string(nil), handlerValues...)
	sort.Strings(handlerSorted)

	require.Equal(t, serviceValues, handlerSorted,
		"channelMonitorTemplateCreateRequest.Provider oneof must equal service monitorProviders")
}

// TestChannelMonitorTemplateProviderOneofKeepsEveryTemplateProvider 逐个断言真实字段值，
// 让失败信息直接点出缺了哪个 provider，并显式钉住 antigravity 必须在白名单内
// （它支持配额模式，模板语义合法；「只允许 quota」是监控侧 check_mode 的约束）。
func TestChannelMonitorTemplateProviderOneofKeepsEveryTemplateProvider(t *testing.T) {
	allowed := tplProviderOneofFromBindingTag(t, channelMonitorTemplateCreateRequest{})

	for _, provider := range []string{
		service.MonitorProviderOpenAI, service.MonitorProviderAnthropic, service.MonitorProviderGemini,
		service.MonitorProviderGrok, service.MonitorProviderAntigravity, service.MonitorProviderKimi,
		service.MonitorProviderZhipu, service.MonitorProviderDeepseek, service.MonitorProviderMiniMax,
		service.MonitorProviderQwen, service.MonitorProviderOpenCodeGo,
	} {
		require.Contains(t, allowed, provider, "template provider oneof should allow %q", provider)
	}

	// opencode_go 曾经是两侧集合的显式差异（模板侧刻意拒绝）。它加入 monitorProviders
	// 之后必须两侧同步放行，否则为它播种的默认模板走不到建模板/编辑路径。
	require.Contains(t, allowed, service.MonitorProviderOpenCodeGo,
		"template provider oneof must allow opencode_go once service.monitorProviders has it")
}

// TestChannelMonitorTemplateProviderBinding 走 gin 的真实绑定路径，确认白名单里的
// provider 都能建模板入参，非法值仍被拒（历史 400 的直接复现点）。
func TestChannelMonitorTemplateProviderBinding(t *testing.T) {
	gin.SetMode(gin.TestMode)

	bind := func(body string) error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var req channelMonitorTemplateCreateRequest
		return c.ShouldBindJSON(&req)
	}

	for _, provider := range service.MonitorProviderValues() {
		t.Run("accept_"+provider, func(t *testing.T) {
			body := fmt.Sprintf(`{"name":"tpl-%s","provider":%q}`, provider, provider)
			require.NoError(t, bind(body), "provider %q should pass template binding", provider)
		})
	}

	// 拼写/大小写变体与未实现的 provider 必须继续被拒。
	for _, provider := range []string{"qwen2", "Kimi", "openai ", "glm", "moonshot", "opencode"} {
		t.Run("reject_"+strings.TrimSpace(provider), func(t *testing.T) {
			body := fmt.Sprintf(`{"name":"tpl-bad","provider":%q}`, provider)
			require.Error(t, bind(body), "provider %q should be rejected by template binding", provider)
		})
	}

	t.Run("reject_missing_provider", func(t *testing.T) {
		require.Error(t, bind(`{"name":"tpl-missing"}`), "provider is required")
	})
}
