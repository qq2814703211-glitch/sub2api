//go:build unit

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGC320NativeUsdtTxHashCaseRules(t *testing.T) {
	solanaSignature := "3LgGSdMLhDYZxi99Ef7dgkGhVipMvHQBP7TZM1apYYZ5qMfZjzVvK3M6mJuBU9C2AzAWodhtu4MdGhN5w2WXyNh9"
	require.Equal(t, solanaSignature, normalizeNativeUsdtTxHash("solana", "  "+solanaSignature+"  "))
	require.NotEqual(t, strings.ToLower(solanaSignature), normalizeNativeUsdtTxHash("solana", solanaSignature))
	require.Equal(t, []string{solanaSignature}, nativeUsdtTxHashVariants(solanaSignature))
	require.False(t, nativeUsdtTxHashesEqual(solanaSignature, strings.ToLower(solanaSignature)))
	require.NotEqual(t, paymentEvidenceLockKey(solanaSignature), paymentEvidenceLockKey(strings.ToLower(solanaSignature)))
	require.Equal(t, "0xabcdef", normalizeNativeUsdtTxHash("binance", "  0xAbCdEf  "))
	require.Equal(t, "abcdef", normalizeNativeUsdtTxHash("tron", " ABCDEF "))
}
