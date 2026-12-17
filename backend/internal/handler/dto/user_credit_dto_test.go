package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 授信字段必须出现在用户侧（/auth/me、/user/profile 共用 dto.User）
// 与管理端（AdminUser 内嵌 User）的 JSON 输出里。
func TestUserDTOCreditFieldsJSON(t *testing.T) {
	u := &service.User{
		ID:            7,
		Email:         "credit@test.local",
		Role:          service.RoleUser,
		Balance:       3.5,
		CreditEnabled: true,
		CreditLimit:   100.25,
	}

	userPayload, err := json.Marshal(UserFromService(u))
	require.NoError(t, err)
	var userBody map[string]any
	require.NoError(t, json.Unmarshal(userPayload, &userBody))
	require.Equal(t, true, userBody["credit_enabled"])
	require.InDelta(t, 100.25, userBody["credit_limit"], 1e-12)
	require.NotContains(t, userBody, "notes")

	adminPayload, err := json.Marshal(UserFromServiceAdmin(u))
	require.NoError(t, err)
	var adminBody map[string]any
	require.NoError(t, json.Unmarshal(adminPayload, &adminBody))
	require.Equal(t, true, adminBody["credit_enabled"])
	require.InDelta(t, 100.25, adminBody["credit_limit"], 1e-12)
	require.Contains(t, adminBody, "notes")
}
