package schema

import (
	"testing"

	"entgo.io/ent/entc/load"
	"github.com/stretchr/testify/require"
)

// channelMonitorProviderValues 是渠道监控 provider 的完整合法集合。
//
// 背景：qwen 在前端、handler 的 oneof 白名单、service 的 monitorProviders 以及迁移 925
// 的 CHECK 约束里都已存在，但 ent schema 的 provider 枚举漏了它，导致
// POST /api/v1/admin/channel-monitors {"provider":"qwen"} 通过 request binding 后
// 被 ent 的 ProviderValidator 拒绝并冒泡成 HTTP 500：
//
//	create channel monitor: ent: validator failed for field "ChannelMonitor.provider":
//	channelmonitor: invalid enum value for provider field: "qwen"
//
// 本测试钉住"ent schema 枚举必须包含 qwen"，防止再次回退。
var channelMonitorProviderValues = []string{
	"openai", "anthropic", "gemini", "grok", "antigravity",
	"kimi", "zhipu", "deepseek", "minimax", "opencode_go", "qwen", "ollama_cloud",
}

// TestChannelMonitorProviderEnumIncludesQwen 校验 schema 声明层的枚举集合。
func TestChannelMonitorProviderEnumIncludesQwen(t *testing.T) {
	spec, err := (&load.Config{Path: "."}).Load()
	require.NoError(t, err)

	enums := map[string]map[string]struct{}{}
	for _, schema := range spec.Schemas {
		if schema.Name != "ChannelMonitor" && schema.Name != "ChannelMonitorRequestTemplate" {
			continue
		}
		for _, field := range schema.Fields {
			if field.Name != "provider" {
				continue
			}
			values := map[string]struct{}{}
			for _, enum := range field.Enums {
				values[enum.V] = struct{}{}
			}
			enums[schema.Name] = values
		}
	}

	for _, schemaName := range []string{"ChannelMonitor", "ChannelMonitorRequestTemplate"} {
		t.Run(schemaName, func(t *testing.T) {
			values, ok := enums[schemaName]
			require.True(t, ok, "%s should declare an enum provider field", schemaName)

			for _, want := range channelMonitorProviderValues {
				_, ok := values[want]
				require.True(t, ok, "%s provider enum should contain %q", schemaName, want)
			}
			// 集合必须精确相等：多出未登记的枚举值同样是缺口。
			require.Len(t, values, len(channelMonitorProviderValues), "%s provider enum value set", schemaName)
		})
	}
}
