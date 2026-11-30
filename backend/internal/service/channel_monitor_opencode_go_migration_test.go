//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 迁移 926 为 opencode_go 播种一条默认探活模板。这里钉住三件事：
//
//  1. 迁移号是 926 且没有改动 925（925 已被生产应用过，checksum 变更会被
//     migrations_runner 拒绝）。
//  2. 播种的 provider / api_mode / name 与 service 白名单、DB CHECK 一致。
//  3. ON CONFLICT DO NOTHING 存在，重复部署不覆盖用户编辑。
func TestMigration926SeedsOpenCodeGoDefaultTemplate(t *testing.T) {
	body, err := readMigrationFile("926_channel_monitor_opencode_go_default_template.sql")
	require.NoError(t, err)

	// 只插模板表，不碰 channel_monitors（探活模板是纯新增行）。
	require.Contains(t, body, "INSERT INTO channel_monitor_request_templates")
	require.NotContains(t, body, "ALTER TABLE")
	require.NotContains(t, body, "DROP CONSTRAINT",
		"DB CHECK already accepts opencode_go since 925; this migration must not touch constraints")

	// 播种值必须与 Go 侧常量一致：provider 用 opencode_go，api_mode 用 chat_completions。
	require.Contains(t, body, "'"+MonitorProviderOpenCodeGo+"'",
		"seed must use the same provider value as service.MonitorProviderOpenCodeGo")
	require.Contains(t, body, "'"+MonitorAPIModeChatCompletions+"'")
	require.Contains(t, body, "'OpenCode Go 默认检测'")

	// 幂等：ON CONFLICT (provider, name) 是 128 迁移建的唯一索引。
	require.Contains(t, body, "ON CONFLICT (provider, name) DO NOTHING")

	// 模板名与 925 的「Qwen 默认检测」同型，便于前端按 provider 分组展示。
	require.NotContains(t, body, "'Qwen 默认检测'",
		"this migration seeds opencode_go only; the qwen seed stays in 925")
}

// TestMigration925StillOwnsTheQwenSeed 防止有人把 926 的改动顺手合并回 925。
func TestMigration925StillOwnsTheQwenSeed(t *testing.T) {
	body, err := readMigrationFile("925_channel_monitor_qwen_provider_v2_defaults.sql")
	require.NoError(t, err)
	require.Contains(t, body, "'Qwen 默认检测'")
	require.NotContains(t, body, "'OpenCode Go 默认检测'",
		"opencode_go's default template belongs to migration 926, not 925")
	// 925 的 CHECK 必须仍含 opencode_go（DB 层不靠本卡改动）。
	require.Contains(t, body, "'opencode_go'",
		"925 provider CHECK already accepts opencode_go; this card must not need a constraint change")
}
