package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2QwenErrorCodes(t *testing.T) {
	for code, category := range map[string]string{"DataInspectionFailed": "content_policy", "Arrearage": "quota_or_balance", "Throttling": "rate_or_capacity", "InvalidApiKey": "authentication", "ModelNotFound": "model_unsupported"} {
		input := ChannelMonitorV2ErrorInput{Platform: "qwen", VendorCode: code, StatusCode: 400}
		require.Equal(t, category, ClassifyChannelMonitorV2Error(input))
		input.Platform = "openai"
		require.Equal(t, "other", ClassifyChannelMonitorV2Error(input))
		input.Platform = "qwen"
		input.StatusCode = 429
		require.Equal(t, "rate_or_capacity", ClassifyChannelMonitorV2Error(input))
		input.StatusCode = 529
		require.Equal(t, "upstream_5xx", ClassifyChannelMonitorV2Error(input))
	}
}
