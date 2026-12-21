package repository

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestFilterSchedulerCredentialsKeepsSubscriptionPlanType(t *testing.T) {
	filtered := filterSchedulerCredentials(map[string]any{
		"plan_type":     "plus",
		"access_token":  "secret-access-token",
		"refresh_token": "secret-refresh-token",
	})

	require.Equal(t, "plus", filtered["plan_type"])
	require.NotContains(t, filtered, "access_token")
	require.NotContains(t, filtered, "refresh_token")
}

func TestFilterSchedulerCredentialsKeepsGeminiExplicitCacheKeys(t *testing.T) {
	filtered := filterSchedulerCredentials(map[string]any{
		"api_key":              "k",
		"base_url":             "https://gw.example.com",
		"auth_mode":            "apikey",
		"service_account_json": "secret",
		service.GeminiExplicitCacheUpstreamCredentialKey:       true,
		service.GeminiExplicitCacheUpstreamMaxTTLCredentialKey: 3600,
	})

	require.Equal(t, "https://gw.example.com", filtered["base_url"])
	require.Equal(t, "apikey", filtered["auth_mode"])
	require.Equal(t, true, filtered[service.GeminiExplicitCacheUpstreamCredentialKey])
	require.Equal(t, 3600, filtered[service.GeminiExplicitCacheUpstreamMaxTTLCredentialKey])
	require.NotContains(t, filtered, "service_account_json")
}

func TestSchedulerMetadataAccountKeepsOpenAISubscriptionIdentity(t *testing.T) {
	account := service.Account{
		ID:       24,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Credentials: map[string]any{
			"plan_type":    "plus",
			"access_token": "secret-access-token",
		},
	}

	metadata := buildSchedulerMetadataAccount(account)

	require.True(t, metadata.IsOpenAIChatGPTSubscription())
	require.Empty(t, metadata.GetCredential("access_token"))
}

func TestSchedulerMetadataAccountKeepsOpenAIVideoReadBridgeProjection(t *testing.T) {
	account := service.Account{
		ID:       26,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct_video_123",
			"access_token":       "secret-access-token",
			"refresh_token":      "secret-refresh-token",
		},
		Extra: map[string]any{
			service.PlatformOpenAI: map[string]any{
				service.CodexVideoReadBridgeExtraKey: true,
			},
		},
	}

	_, payload, err := marshalSchedulerCacheAccount(account)
	require.NoError(t, err)
	var metadata service.Account
	require.NoError(t, json.Unmarshal([]byte(payload), &metadata))

	require.Equal(t, "acct_video_123", metadata.GetChatGPTAccountID())
	require.Empty(t, metadata.GetCredential("access_token"))
	require.Empty(t, metadata.GetCredential("refresh_token"))
	require.True(t, metadata.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityCodexVideoRead))
	override := metadata.CodexVideoReadBridgeOverride()
	require.NotNil(t, override)
	require.True(t, *override)

	disabled := account
	disabled.Extra = map[string]any{service.CodexVideoReadBridgeExtraKey: false}
	disabledMeta := buildSchedulerMetadataAccount(disabled)
	require.False(t, disabledMeta.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityCodexVideoRead))
	disabledOverride := disabledMeta.CodexVideoReadBridgeOverride()
	require.NotNil(t, disabledOverride)
	require.False(t, *disabledOverride)

	apiKeyOptIn := service.Account{
		ID:       27,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-relay-video",
			"base_url": "https://relay.example.com/v1",
		},
		Extra: map[string]any{
			service.CodexVideoReadBridgeExtraKey: true,
			"openai_passthrough":                 true,
		},
	}
	_, apiKeyPayload, err := marshalSchedulerCacheAccount(apiKeyOptIn)
	require.NoError(t, err)
	var apiKeyMeta service.Account
	require.NoError(t, json.Unmarshal([]byte(apiKeyPayload), &apiKeyMeta))
	require.True(t, apiKeyMeta.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityCodexVideoRead))
	apiKeyOverride := apiKeyMeta.CodexVideoReadBridgeOverride()
	require.NotNil(t, apiKeyOverride)
	require.True(t, *apiKeyOverride)

	apiKeyDefault := apiKeyOptIn
	apiKeyDefault.Extra = nil
	apiKeyDefaultMeta := buildSchedulerMetadataAccount(apiKeyDefault)
	require.False(t, apiKeyDefaultMeta.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityCodexVideoRead))

	apiKeyNoResponses := apiKeyOptIn
	apiKeyNoResponses.Extra = map[string]any{
		service.CodexVideoReadBridgeExtraKey: true,
		"openai_responses_mode":              "force_chat_completions",
	}
	apiKeyNoResponsesMeta := buildSchedulerMetadataAccount(apiKeyNoResponses)
	require.False(t, apiKeyNoResponsesMeta.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityCodexVideoRead))

	apiKeyEmbeddingsOnly := apiKeyOptIn
	apiKeyEmbeddingsOnly.Credentials = map[string]any{
		"api_key":             "sk-relay-video",
		"openai_capabilities": []string{"embeddings"},
	}
	apiKeyEmbeddingsOnlyMeta := buildSchedulerMetadataAccount(apiKeyEmbeddingsOnly)
	require.False(t, apiKeyEmbeddingsOnlyMeta.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityCodexVideoRead))
}

func TestSchedulerMetadataAccountKeepsProArgonQuotaIsolation(t *testing.T) {
	account := service.Account{
		ID: 25, Platform: service.PlatformAntigravity, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"plan_type": "Pro", "access_token": "secret-access-token", "refresh_token": "secret-refresh-token",
		},
		Extra: map[string]any{
			"model_rate_limits": map[string]any{
				"antigravity:gemini:argon": map[string]any{
					"rate_limit_reset_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			},
		},
	}
	_, payload, err := marshalSchedulerCacheAccount(account)
	require.NoError(t, err)
	var metadata service.Account
	require.NoError(t, json.Unmarshal([]byte(payload), &metadata))
	require.Equal(t, "Pro", metadata.GetCredential("plan_type"))
	require.Empty(t, metadata.GetCredential("access_token"))
	require.Empty(t, metadata.GetCredential("refresh_token"))
	require.False(t, metadata.IsSchedulableForModel("gemini-4-argon-low"))
	require.Positive(t, metadata.GetRateLimitRemainingTime("gemini-4-argon-low"))
	require.True(t, metadata.IsSchedulableForModel("gemini-3.8-flash"))
	require.Zero(t, metadata.GetRateLimitRemainingTime("gemini-3.8-flash"))
}
