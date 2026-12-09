//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
)

// /v1/responses + tools + gpt-6.2-sol 的请求在 handler 侧解析为
// OpenAIEndpointCapabilityResponses。这里直接验证调度器的能力过滤：
// chat-only 账号必须被排除，force_responses 账号不被误伤，无 tools /
// 非 Sol 模型请求保持原有可调度行为。

func TestOpenAIGatewayService_SelectAccountWithScheduler_ResponsesToolsCapability(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()

	ctx := context.Background()
	groupID := int64(10149) // 组 149「对公不降智GPT」的现场对应分组

	newSvc := func(accounts []Account) *OpenAIGatewayService {
		cfg := &config.Config{}
		cfg.Gateway.Scheduling.LoadBatchEnabled = false
		return &OpenAIGatewayService{
			accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
			cache:              &schedulerTestGatewayCache{},
			cfg:                cfg,
			concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
		}
	}

	// chatOnly 必须是最优先候选（priority 数值越小越优先）：能力门控一旦失效，
	// 它必被选中，测试才有区分度。
	chatOnly := Account{
		ID: 37101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://upstream.example"},
		Extra: map[string]any{
			openai_compat.ExtraKeyResponsesSupported: false,
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeAuto),
		},
	}
	supported := Account{
		ID: 37102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 5,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://upstream.example"},
		Extra: map[string]any{
			openai_compat.ExtraKeyResponsesSupported: true,
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeAuto),
		},
	}
	// 探测标记为 false，但运营显式强制 Responses：必须仍可调度。
	forced := Account{
		ID: 37103, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://upstream.example"},
		Extra: map[string]any{
			openai_compat.ExtraKeyResponsesSupported: false,
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeForceResponses),
		},
	}
	// 未探测（标记缺失）：保持「现状即证据」可调度。
	unknown := Account{
		ID: 37104, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://upstream.example"},
	}

	selectWith := func(t *testing.T, svc *OpenAIGatewayService) (*AccountSelectionResult, error) {
		t.Helper()
		selection, _, err := svc.SelectAccountWithSchedulerForCapability(
			ctx, &groupID, "", "", "gpt-6.2-sol", nil,
			OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses,
			false, false, false,
		)
		return selection, err
	}

	t.Run("gpt-6.2-sol 要求 Responses 时排除 chat-only 账号", func(t *testing.T) {
		svc := newSvc([]Account{chatOnly, supported})
		selection, err := selectWith(t, svc)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.NotNil(t, selection.Account)
		require.Equal(t, int64(37102), selection.Account.ID,
			"openai_responses_supported=false 且 mode=auto 的账号必须在选号阶段被排除")
	})

	t.Run("只有 chat-only 账号时报无可用账号", func(t *testing.T) {
		svc := newSvc([]Account{chatOnly})
		selection, err := selectWith(t, svc)
		require.Error(t, err)
		require.Nil(t, selection)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Contains(t, err.Error(), "capability_mismatch",
			"排除原因必须出现在调度错误里，便于 ops 归因")
	})

	t.Run("force_responses 账号不被误伤", func(t *testing.T) {
		svc := newSvc([]Account{chatOnly, forced})
		selection, err := selectWith(t, svc)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.NotNil(t, selection.Account)
		require.Equal(t, int64(37103), selection.Account.ID,
			"mode=force_responses 必须解析为 Yes，即使探测标记为 false")
	})

	t.Run("未探测账号保持可调度", func(t *testing.T) {
		svc := newSvc([]Account{chatOnly, unknown})
		selection, err := selectWith(t, svc)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.NotNil(t, selection.Account)
		require.Equal(t, int64(37104), selection.Account.ID,
			"未探测账号按现状即证据放行")
	})

	t.Run("force_responses 账号单独存在时仍可选", func(t *testing.T) {
		svc := newSvc([]Account{forced})
		selection, err := selectWith(t, svc)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.NotNil(t, selection.Account)
		require.Equal(t, int64(37103), selection.Account.ID)
	})

	t.Run("不要求 Responses 时 chat-only 账号仍可选（行为不变）", func(t *testing.T) {
		svc := newSvc([]Account{chatOnly})
		selection, _, err := svc.SelectAccountWithSchedulerForCapability(
			ctx, &groupID, "", "", "gpt-6.2-sol", nil,
			OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions,
			false, false, false,
		)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.NotNil(t, selection.Account)
		require.Equal(t, int64(37101), selection.Account.ID)
	})
}

// TestAccountSupportsOpenAIEndpointCapability_ResponsesSupportMode 固化
// SupportsOpenAIEndpointCapability(Responses) 对三种模式的三态语义，
// 这是调度层排除逻辑的唯一判定入口。
func TestAccountSupportsOpenAIEndpointCapability_ResponsesSupportMode(t *testing.T) {
	base := func(extra map[string]any) *Account {
		return &Account{
			Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "test-key", "base_url": "https://upstream.example"},
			Extra:       extra,
		}
	}

	t.Run("探测确认不支持 → 排除", func(t *testing.T) {
		require.False(t, base(map[string]any{
			openai_compat.ExtraKeyResponsesSupported: false,
		}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	})

	t.Run("探测确认支持 → 放行", func(t *testing.T) {
		require.True(t, base(map[string]any{
			openai_compat.ExtraKeyResponsesSupported: true,
		}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	})

	t.Run("未探测 → 放行", func(t *testing.T) {
		require.True(t, base(nil).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	})

	t.Run("force_responses 覆盖探测为 false → 放行", func(t *testing.T) {
		require.True(t, base(map[string]any{
			openai_compat.ExtraKeyResponsesSupported: false,
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeForceResponses),
		}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	})

	t.Run("force_chat_completions 覆盖探测为 true → 排除", func(t *testing.T) {
		require.False(t, base(map[string]any{
			openai_compat.ExtraKeyResponsesSupported: true,
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeForceChatCompletions),
		}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	})

	t.Run("OAuth 账号不受 APIKey 探测标记影响 → 放行", func(t *testing.T) {
		oauth := &Account{
			Platform:    PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "token"},
			Extra: map[string]any{
				openai_compat.ExtraKeyResponsesSupported: false,
			},
		}
		require.True(t, oauth.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	})
}
