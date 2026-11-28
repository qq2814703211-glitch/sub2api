package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGroupOCRPriceSurvivesSnapshotAndCopy(t *testing.T) {
	svc := &APIKeyService{}
	for _, price := range []*float64{nil, float64Ptr(0), float64Ptr(2.5)} {
		group := &Group{ID: 36, Platform: PlatformDeepseek, OCRPricePer1kPages: price}
		key := &APIKey{Group: group, GroupID: &group.ID, User: &User{ID: 1}}
		snapshot := svc.snapshotFromAPIKey(t.Context(), key)
		encoded, err := json.Marshal(snapshot)
		require.NoError(t, err)
		var decoded APIKeyAuthSnapshot
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		loaded := svc.snapshotToAPIKey("local-auth-fixture", &decoded)
		require.Equal(t, price, loaded.Group.OCRPricePer1kPages)
		for _, clone := range []*Group{cloneGroupForDuplicate(group, "local-copy")} {
			require.Equal(t, price, clone.OCRPricePer1kPages)
			if price != nil {
				require.NotSame(t, price, clone.OCRPricePer1kPages)
			}
		}
	}
	var legacy APIKeyAuthGroupSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"id":36,"platform":"deepseek","search_provider_config_loaded":true}`), &legacy))
	require.Nil(t, legacy.OCRPricePer1kPages, "old snapshots must use the default, not fail decoding")
	_, used, err := svc.applyAuthCacheEntry("local-auth-fixture", &APIKeyAuthCacheEntry{Snapshot: &APIKeyAuthSnapshot{Version: apiKeyAuthSnapshotVersion, Group: &legacy}})
	require.NoError(t, err)
	require.False(t, used, "legacy DeepSeek snapshots without tool_pricing_config_loaded must reload from DB")

	var current APIKeyAuthGroupSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"id":36,"platform":"deepseek","search_provider_config_loaded":true,"tool_pricing_config_loaded":true}`), &current))
	loaded, used, err := svc.applyAuthCacheEntry("local-auth-fixture", &APIKeyAuthCacheEntry{Snapshot: &APIKeyAuthSnapshot{Version: apiKeyAuthSnapshotVersion, Group: &current}})
	require.NoError(t, err)
	require.True(t, used)
	require.Nil(t, loaded.Group.OCRPricePer1kPages)

}
