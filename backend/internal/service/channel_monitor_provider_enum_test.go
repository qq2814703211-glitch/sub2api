//go:build unit

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// monitorProviderEnumValues 是渠道监控已实现的 provider 集合，必须同时满足四处约束：
//
//  1. ent schema（ent/schema/channel_monitor.go、channel_monitor_request_template.go）
//  2. ent 生成物 ProviderValidator（线上 500 的直接来源）
//  3. service 层 monitorProviders / probeCapableProviders（validateProvider）
//  4. 迁移 931 的 CHECK 约束（channel_monitors_provider_check /
//     channel_monitor_request_templates_provider_check）
//
// 历史上 minimax 与 qwen 都曾只在部分层出现：handler oneof 与 service 白名单放行，
// ent 枚举拒绝，最终 POST 返回 HTTP 500 且 total 为 0。本测试钉住 service 侧集合，
// 任何一层漏加都会在这里失败。
//
// opencode_go 的组织方式与 qwen 相同：账号侧早已完整（PlatformOpenCodeGo、quota
// fetcher 的 fetchCNQuota 分支、monitorAccountQuotaCapability 放行），本卡把它补进
// 渠道监控的 provider 身份与探活 adapter 后，四处约束必须同时接受它。
var monitorProviderEnumValues = []string{
	MonitorProviderOpenAI, MonitorProviderAnthropic, MonitorProviderGemini,
	MonitorProviderGrok, MonitorProviderAntigravity, MonitorProviderKimi,
	MonitorProviderZhipu, MonitorProviderDeepseek, MonitorProviderMiniMax,
	MonitorProviderQwen, MonitorProviderOpenCodeGo, MonitorProviderOllamaCloud,
}

func TestMonitorProvidersAllowlistComplete(t *testing.T) {
	require.Len(t, monitorProviders, len(monitorProviderEnumValues), "monitorProviders size")

	for _, provider := range monitorProviderEnumValues {
		_, ok := monitorProviders[provider]
		require.True(t, ok, "monitorProviders should include %q", provider)
		require.NoError(t, validateProvider(provider), "validateProvider(%q)", provider)
	}

	for _, invalid := range []string{"qwen2", "QWEN", "alibaba", "", "openai "} {
		require.Error(t, validateProvider(invalid), "validateProvider should reject %q", invalid)
		require.ErrorIs(t, validateProvider(invalid), ErrChannelMonitorInvalidProvider, "reject %q", invalid)
	}
}

func TestProbeCapableProvidersExcludeOnlyAntigravity(t *testing.T) {
	// probeCapableProviders = monitorProviders - {antigravity}（无探活 adapter）。
	require.Len(t, probeCapableProviders, len(monitorProviderEnumValues)-1, "probeCapableProviders size")

	for _, provider := range monitorProviderEnumValues {
		if provider == MonitorProviderAntigravity {
			require.False(t, providerSupportsProbe(provider), "antigravity has no probe adapter")
			continue
		}
		require.True(t, providerSupportsProbe(provider), "providerSupportsProbe(%q)", provider)
	}
}

// TestQwenProviderUsableEndToEndAtServiceLayer 走 service 层的真实校验入口，确认
// provider=qwen 在 probe / quota 模式下都不再被任何一层拒绝。
func TestQwenProviderUsableEndToEndAtServiceLayer(t *testing.T) {
	require.Equal(t, "qwen", MonitorProviderQwen)

	require.NoError(t, validateProvider(MonitorProviderQwen))
	require.True(t, providerSupportsProbe(MonitorProviderQwen))

	for _, checkMode := range []string{MonitorCheckModeProbe, MonitorCheckModeQuota, MonitorCheckModeQuotaProbe} {
		require.NoError(t, validateCheckMode(MonitorProviderQwen, checkMode), "check_mode=%s", checkMode)
	}

	// qwen 走 OpenAI 兼容协议：chat_completions 合法，responses 不合法。
	require.NoError(t, validateAPIMode(MonitorProviderQwen, MonitorAPIModeChatCompletions))
	require.ErrorIs(t, validateAPIMode(MonitorProviderQwen, MonitorAPIModeResponses), ErrChannelMonitorInvalidAPIMode)
}

// TestMigration931ProviderCheckMatchesServiceAllowlist 校验迁移 931 的两个具名 CHECK
// 约束各自与 service 白名单一致：DB 层不接受 qwen 时，即使 Go 层放行，落库仍会失败。
//
// 必须按约束逐个解析 IN 列表，不能对整份 SQL 查字符串：该文件里两次 ALTER 的白名单
// 内容相同，整文件匹配会让任意一处漏项被另一处掩盖。
func TestMigration931ProviderCheckMatchesServiceAllowlist(t *testing.T) {
	body, err := readMigrationFile("931_channel_monitor_provider_qwen_ollama_cloud.sql")
	require.NoError(t, err)

	const (
		monitorsCheck  = "channel_monitors_provider_check"
		templatesCheck = "channel_monitor_request_templates_provider_check"
	)

	monitorsValues := migrationProviderCheckValues(t, body, monitorsCheck)
	templatesValues := migrationProviderCheckValues(t, body, templatesCheck)

	// 固定顺序遍历（map 遍历顺序随机，会让漏项时的首条失败信息在两张表之间跳变）。
	for _, c := range []struct {
		constraint string
		values     []string
	}{
		{monitorsCheck, monitorsValues},
		{templatesCheck, templatesValues},
	} {
		require.Contains(t, c.values, MonitorProviderQwen, "%s must accept qwen", c.constraint)
		for _, provider := range monitorProviderEnumValues {
			require.Contains(t, c.values, provider, "%s should list %q", c.constraint, provider)
		}
	}

	// 迁移里两张表共用同一份监控 provider 白名单。
	require.ElementsMatch(t, monitorsValues, templatesValues,
		"both provider CHECK constraints should accept the same provider set")
}

// migrationProviderCheckValues 解析迁移 SQL 中指定具名约束自己的 provider IN (...) 列表。
// 只读取 "ADD CONSTRAINT <name> CHECK (provider IN (...))" 这一段，约束缺失或列表未闭合
// 都直接失败。
func migrationProviderCheckValues(t *testing.T, body, constraint string) []string {
	t.Helper()

	marker := "ADD CONSTRAINT " + constraint + " CHECK (provider IN"
	start := strings.Index(body, marker)
	require.GreaterOrEqual(t, start, 0, "provider migration should define constraint %q", constraint)

	rest := strings.TrimLeft(body[start+len(marker):], " 	\r\n")
	require.True(t, strings.HasPrefix(rest, "("),
		"constraint %q should open a provider IN list, got %q", constraint, strings.SplitN(rest, "\n", 2)[0])
	rest = rest[1:]

	end := strings.Index(rest, ")")
	require.GreaterOrEqual(t, end, 0, "constraint %q provider IN list should be closed with ')'", constraint)

	var values []string
	for _, item := range strings.Split(rest[:end], ",") {
		value := strings.TrimSpace(item)
		require.True(t, len(value) >= 2 && strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'"),
			"constraint %q has a non-quoted list item %q", constraint, value)
		values = append(values, strings.Trim(value, "'"))
	}
	require.NotEmpty(t, values, "constraint %q should list at least one provider", constraint)

	return values
}

// readMigrationFile 读取 backend/migrations 下的迁移文件。
func readMigrationFile(name string) (string, error) {
	path := filepath.Join("..", "..", "migrations", name)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
