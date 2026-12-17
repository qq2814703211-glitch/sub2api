//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 授信字段贯通回归：service.User → 认证快照 → L2 JSON 往返 → 还原，
// credit_enabled / credit_limit 必须全程保真（否则计费门槛会拿不到授信口径）。
func TestAPIKeyAuthSnapshotCreditRoundTrip(t *testing.T) {
	svc := &APIKeyService{}
	apiKey := &APIKey{
		ID:      91,
		UserID:  41,
		Name:    "credit-auth-roundtrip",
		Status:  StatusActive,
		User: &User{
			ID:            41,
			Email:         "credit@test.local",
			Status:        StatusActive,
			Balance:       12.5,
			CreditEnabled: true,
			CreditLimit:   100.25,
			Concurrency:   5,
		},
	}

	snapshot := svc.snapshotFromAPIKey(context.Background(), apiKey)
	require.NotNil(t, snapshot)
	require.Equal(t, apiKeyAuthSnapshotVersion, snapshot.Version)
	require.True(t, snapshot.User.CreditEnabled)
	require.InDelta(t, 100.25, snapshot.User.CreditLimit, 1e-12)

	// 与 apiKeyCache.SetAuthCache/GetAuthCache 同构的 JSON 往返。
	payload, err := json.Marshal(&APIKeyAuthCacheEntry{Snapshot: snapshot})
	require.NoError(t, err)
	var restored APIKeyAuthCacheEntry
	require.NoError(t, json.Unmarshal(payload, &restored))

	materialized, used, err := svc.applyAuthCacheEntry(apiKey.Key, &restored)
	require.NoError(t, err)
	require.True(t, used)
	require.NotNil(t, materialized.User)
	require.True(t, materialized.User.CreditEnabled)
	require.InDelta(t, 100.25, materialized.User.CreditLimit, 1e-12)
	require.InDelta(t, 12.5, materialized.User.Balance, 1e-12)

	// 旧版本（30）快照必须被拒，强制回源重建带授信字段的新快照。
	restored.Snapshot.Version = 30
	_, used, err = svc.applyAuthCacheEntry(apiKey.Key, &restored)
	require.NoError(t, err)
	require.False(t, used)
}
