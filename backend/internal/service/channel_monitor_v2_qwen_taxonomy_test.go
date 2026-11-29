package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2QwenErrorCodes(t *testing.T) {
	for code, category := range map[string]string{
		"DataInspectionFailed":   "content_policy",
		"data_inspection_failed": "content_policy",
		"Arrearage":              "quota_or_balance",
		"Throttling":             "rate_or_capacity",
		"InvalidApiKey":          "authentication",
		"invalid_api_key":        "authentication",
		"ModelNotFound":          "model_unsupported",
		"model_not_found":        "model_unsupported",
	} {
		t.Run(code, func(t *testing.T) {
			input := ChannelMonitorV2ErrorInput{Platform: PlatformQwen, VendorCode: code, StatusCode: 400}
			require.Equal(t, category, ClassifyChannelMonitorV2Error(input))
			input.Platform = PlatformOpenAI
			require.Equal(t, "other", ClassifyChannelMonitorV2Error(input))
			input.Platform = PlatformQwen
			input.StatusCode = 429
			require.Equal(t, "rate_or_capacity", ClassifyChannelMonitorV2Error(input))
			input.StatusCode = 529
			require.Equal(t, "upstream_5xx", ClassifyChannelMonitorV2Error(input))
		})
	}
}
