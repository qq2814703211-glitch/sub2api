package schema

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/ent/channelmonitor"
	"github.com/Wei-Shaw/sub2api/ent/channelmonitorrequesttemplate"
)

// TestChannelMonitorProviderValidatorAcceptsQwen 直接调用 ent 生成物里的 ProviderValidator。
//
// 生产 500 正是这个函数返回的（channel_monitor_handler.go:359 冒泡）：
//
//	channelmonitor: invalid enum value for provider field: "qwen"
//
// 只断言 schema 声明不够——schema 与生成物漂移时线上仍然会 500，所以这里钉住生成物本身。
func TestChannelMonitorProviderValidatorAcceptsQwen(t *testing.T) {
	monitorValidator := channelmonitor.ProviderValidator
	templateValidator := channelmonitorrequesttemplate.ProviderValidator

	for _, tc := range []struct {
		name string
		fn   func(string) error
		// provider 常量期望值与字符串一致。
		qwen string
	}{
		{"ChannelMonitor", func(v string) error { return monitorValidator(channelmonitor.Provider(v)) }, string(channelmonitor.ProviderQwen)},
		{"ChannelMonitorRequestTemplate", func(v string) error { return templateValidator(channelmonitorrequesttemplate.Provider(v)) }, string(channelmonitorrequesttemplate.ProviderQwen)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, "qwen", tc.qwen, "%s generated ProviderQwen constant", tc.name)
			require.NoError(t, tc.fn("qwen"), "%s ProviderValidator should accept qwen", tc.name)
			require.NoError(t, tc.fn(tc.qwen), "%s ProviderValidator should accept ProviderQwen constant", tc.name)

			// 其它 provider 行为不变。
			for _, provider := range channelMonitorProviderValues {
				require.NoError(t, tc.fn(provider), "%s ProviderValidator should still accept %q", tc.name, provider)
			}

			// 非法值仍必须报错，且错误信息保留 ent 原始措辞（handler 依赖它排查）。
			for _, invalid := range []string{"qwen2", "QWEN", "alibaba", "", "openai qwen"} {
				err := tc.fn(invalid)
				require.Error(t, err, "%s ProviderValidator should reject %q", tc.name, invalid)
				require.True(t, strings.Contains(err.Error(), "invalid enum value for provider field"),
					"%s rejection message for %q should keep ent wording, got: %v", tc.name, invalid, err)
			}
		})
	}
}
