//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
)

// 后台「编辑账号」不携带 openai_responses_force_stream 时，不能把人工打开的
// 开关静默清掉：UpdateAccount 在 input.Extra != nil 时用 normalizedExtra 整体
// 替换 account.Extra，只有「服务端受管键保留清单」里的键会沿用旧值。
// 若把新键从该清单移除，本测试必须变红（已用变异验证）。
func TestUpdateAccountPreservesResponsesForceStreamForUnrelatedEdit(t *testing.T) {
	accountID := int64(9301)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{
		accountID: {
			ID:       accountID,
			Name:     "mdkj-apikey",
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Status:   StatusActive,
			Extra: map[string]any{
				openai_compat.ExtraKeyResponsesForceStream: true,
			},
		},
	}}

	svc := &adminServiceImpl{accountRepo: repo}
	updated, err := svc.UpdateAccount(context.Background(), accountID, &UpdateAccountInput{
		Extra: map[string]any{"custom": "value"},
	})
	require.NoError(t, err)

	// 本次显式提交的键照常生效。
	require.Equal(t, "value", updated.Extra["custom"])
	// 人工开关必须存活。
	require.Equal(t, true, updated.Extra[openai_compat.ExtraKeyResponsesForceStream],
		"an unrelated edit must not silently disable the force-stream switch")
	require.True(t, openai_compat.ResponsesForceStreamEnabled(updated.Extra))
}

// 运营显式关闭时必须能关掉：保留语义只作用于「未提交该键」。
func TestUpdateAccountCanExplicitlyDisableResponsesForceStream(t *testing.T) {
	accountID := int64(9302)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{
		accountID: {
			ID:       accountID,
			Name:     "mdkj-apikey",
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Status:   StatusActive,
			Extra: map[string]any{
				openai_compat.ExtraKeyResponsesForceStream: true,
			},
		},
	}}

	svc := &adminServiceImpl{accountRepo: repo}
	updated, err := svc.UpdateAccount(context.Background(), accountID, &UpdateAccountInput{
		Extra: map[string]any{openai_compat.ExtraKeyResponsesForceStream: false},
	})
	require.NoError(t, err)
	require.False(t, openai_compat.ResponsesForceStreamEnabled(updated.Extra),
		"an explicit false must turn the switch off")
}

// 复制账号时人工开关不继承：新账号的流量形态要重新决定。
func TestDuplicateAccountDropsResponsesForceStream(t *testing.T) {
	src := map[string]any{
		openai_compat.ExtraKeyResponsesForceStream: true,
		"custom": "kept",
	}
	cloned, err := duplicateAccountExtra(src)
	require.NoError(t, err)
	require.NotContains(t, cloned, openai_compat.ExtraKeyResponsesForceStream,
		"a duplicated account must not inherit the manual switch")
	require.Equal(t, "kept", cloned["custom"])
}
