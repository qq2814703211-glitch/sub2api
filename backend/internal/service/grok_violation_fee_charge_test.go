package service

// gc320 B3·grok 服务层最小验收：从真实拒绝入口进入（不用直调 ChargeGrokViolationFeeIfNeeded）。
//
// 链路：合成 http.Response{403, marker} → OpenAIGatewayService.handleErrorResponse
// → Grok content policy 分支（openai_gateway_upstream_errors.go:635-650）
// → chargeGrokViolationFeeForRefusal → GrokViolationFeeInputFromGin
// → ChargeGrokViolationFeeIfNeeded → usageBillingRepo.Apply → 按结算结果驱逐认证快照。
//
// 失效器走生产同款注入点：svc.SetVideoBillingAuthCache(apiKeyService)（handler.ProvideOpenAIGatewayHandler
// 内的那一次调用），断言不依赖 in.APIKeyService 兜底字段。
//
// 本文件自包含（不引用其他测试文件的 helper），避免与包内既有夹具命名冲突。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const gc320B3GrokMarkerBody = `{"error":{"code":"content_filter","message":"I'm sorry, I can't help with that request. Failed check: SAFETY_CHECK_TYPE"}}`

const gc320B3GrokPlainBody = `{"error":{"code":"content_filter","message":"I'm sorry, I can't help with that request."}}`

type gc320B3GrokSettingRepo struct {
	SettingRepository
	value string
}

func (r gc320B3GrokSettingRepo) GetValue(_ context.Context, key string) (string, error) {
	if key == SettingKeyGrokViolationFeeSettings {
		return r.value, nil
	}
	return "", ErrSettingNotFound
}

// gc320B3GrokCaptureRepo 记录每次 Apply 的 command 并返回预设结算结果。
type gc320B3GrokCaptureRepo struct {
	UsageBillingRepository
	result  *UsageBillingApplyResult
	applied []*UsageBillingCommand
}

func (r *gc320B3GrokCaptureRepo) Apply(_ context.Context, cmd *UsageBillingCommand) (*UsageBillingApplyResult, error) {
	r.applied = append(r.applied, cmd)
	if r.result == nil {
		return &UsageBillingApplyResult{Applied: true}, nil
	}
	return r.result, nil
}

// gc320B3GrokInvalidator 记录认证缓存驱逐调用（实现 APIKeyAuthCacheInvalidator + 团队维度方法），
// 与生产 *APIKeyService 同时具备的接口面一致。
type gc320B3GrokInvalidator struct {
	byTeam     []int64
	byTeamUser [][2]int64
}

func (r *gc320B3GrokInvalidator) InvalidateAuthCacheByKey(context.Context, string)    {}
func (r *gc320B3GrokInvalidator) InvalidateAuthCacheByUserID(context.Context, int64)  {}
func (r *gc320B3GrokInvalidator) InvalidateAuthCacheByGroupID(context.Context, int64) {}
func (r *gc320B3GrokInvalidator) InvalidateAuthCacheByTeamID(_ context.Context, tid int64) {
	r.byTeam = append(r.byTeam, tid)
}
func (r *gc320B3GrokInvalidator) InvalidateAuthCacheByTeamAndUserID(_ context.Context, tid, uid int64) {
	r.byTeamUser = append(r.byTeamUser, [2]int64{tid, uid})
}

func gc320B3GrokErrorCtx(t *testing.T, reqID string, key *APIKey) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, reqID)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	c.Set("api_key", key)
	return c, rec
}

func gc320B3GrokResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"upstream-grok-403"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func gc320B3GrokTestKey(teamID int64) *APIKey {
	tid := teamID
	return &APIKey{
		ID:     4242,
		UserID: 99,
		TeamID: &tid,
		User:   &User{ID: 99},
	}
}

func newGC320B3GrokService(t *testing.T, result *UsageBillingApplyResult) (*OpenAIGatewayService, *gc320B3GrokCaptureRepo, *gc320B3GrokInvalidator) {
	t.Helper()
	settingRepo := gc320B3GrokSettingRepo{value: `{"enabled":true,"amount":1.05}`}
	svc := &OpenAIGatewayService{
		settingService:   NewSettingService(settingRepo, nil),
		usageBillingRepo: &gc320B3GrokCaptureRepo{result: result},
	}
	repo := svc.usageBillingRepo.(*gc320B3GrokCaptureRepo)
	inv := &gc320B3GrokInvalidator{}
	// 生产装配点注入（handler.ProvideOpenAIGatewayHandler → SetVideoBillingAuthCache(apiKeyService)）。
	svc.SetVideoBillingAuthCache(inv)
	return svc, repo, inv
}

// TestGC320B3GrokMarker403HandleErrorResponseChargesAndEvicts 覆盖两个把额度/预算打满的
// 结算结果，以及健康结算不驱逐、无 marker 不收费。
func TestHandleErrorResponse_GrokMarkerChargesViolationFee(t *testing.T) {
	const teamID = int64(9401)
	const memberUserID = int64(99)

	cases := []struct {
		name       string
		result     *UsageBillingApplyResult
		wantTeam   []int64
		wantMember [][2]int64
	}{
		{
			name: "member_quota_exhausted",
			result: &UsageBillingApplyResult{
				Applied:              true,
				PayerTeamID:          gc320B3GrokInt64Ptr(teamID),
				MemberQuotaExhausted: true,
			},
			wantMember: [][2]int64{{teamID, memberUserID}},
		},
		{
			name: "team_budget_exhausted",
			result: &UsageBillingApplyResult{
				Applied:             true,
				PayerTeamID:         gc320B3GrokInt64Ptr(teamID),
				TeamBudgetExhausted: true,
			},
			wantTeam: []int64{teamID},
		},
		{
			name:   "healthy_settlement_no_eviction",
			result: &UsageBillingApplyResult{Applied: true, PayerTeamID: gc320B3GrokInt64Ptr(teamID)},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, inv := newGC320B3GrokService(t, tc.result)
			key := gc320B3GrokTestKey(teamID)
			c, rec := gc320B3GrokErrorCtx(t, "req-b3-grok-"+tc.name, key)
			account := &Account{ID: 9001, Platform: PlatformGrok, Type: AccountTypeOAuth}

			_, err := svc.handleErrorResponse(c.Request.Context(), gc320B3GrokResponse(gc320B3GrokMarkerBody), c, account, nil, "grok-4.6")
			require.Error(t, err)
			require.Equal(t, http.StatusForbidden, rec.Code, "客户端收到 403")

			require.Len(t, repo.applied, 1, "marker 403 必须恰好入账一次")
			cmd := repo.applied[0]
			require.Equal(t, "req-b3-grok-"+tc.name+":violation_fee", cmd.RequestID)
			require.Equal(t, int64(4242), cmd.APIKeyID)
			require.Equal(t, int64(99), cmd.UserID)
			require.Equal(t, "grok-4.6", cmd.Model)
			require.Equal(t, int64(9001), cmd.AccountID)
			require.Equal(t, BillingTypeBalance, cmd.BillingType)
			require.InDelta(t, 1.05, cmd.BalanceCost, 1e-9)
			require.InDelta(t, 1.05, cmd.APIKeyQuotaCost, 1e-9)

			require.Equal(t, tc.wantTeam, inv.byTeam, "团队预算打满→整团驱逐；其它情况不按团驱逐")
			require.Equal(t, tc.wantMember, inv.byTeamUser, "成员配额打满→按(team,user)驱逐；其它情况不按成员驱逐")
		})
	}

	// 正控：无 marker 的普通拒绝不得收费、不得驱逐。
	t.Run("plain_refusal_no_marker_not_charged", func(t *testing.T) {
		svc, repo, inv := newGC320B3GrokService(t, &UsageBillingApplyResult{Applied: true, PayerTeamID: gc320B3GrokInt64Ptr(teamID)})
		c, rec := gc320B3GrokErrorCtx(t, "req-b3-grok-plain", gc320B3GrokTestKey(teamID))
		account := &Account{ID: 9002, Platform: PlatformGrok, Type: AccountTypeOAuth}

		_, err := svc.handleErrorResponse(c.Request.Context(), gc320B3GrokResponse(gc320B3GrokPlainBody), c, account, nil, "grok-4.6")
		require.Error(t, err)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Empty(t, repo.applied, "无 marker 不得入账")
		require.Empty(t, inv.byTeam)
		require.Empty(t, inv.byTeamUser)
	})
}

// TestGC320B3GrokMarker403EvictionSurvivesWithoutAPIKeyServiceField 证明驱逐不依赖
// GrokViolationFeeInput.APIKeyService（生产 GrokViolationFeeInputFromGin 永远不填该字段），
// 只依赖生产装配注入的 service 实例字段。
func TestGC320B3GrokMarker403EvictionSurvivesWithoutAPIKeyServiceField(t *testing.T) {
	svc, repo, inv := newGC320B3GrokService(t, &UsageBillingApplyResult{
		Applied:              true,
		PayerTeamID:          gc320B3GrokInt64Ptr(9402),
		MemberQuotaExhausted: true,
	})
	key := gc320B3GrokTestKey(9402)
	c, rec := gc320B3GrokErrorCtx(t, "req-b3-grok-nil-updater", key)
	account := &Account{ID: 9003, Platform: PlatformGrok, Type: AccountTypeOAuth}

	_, err := svc.handleErrorResponse(c.Request.Context(), gc320B3GrokResponse(gc320B3GrokMarkerBody), c, account, nil, "grok-4.6")
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Len(t, repo.applied, 1)
	require.Equal(t, [][2]int64{{9402, 99}}, inv.byTeamUser,
		"未填 in.APIKeyService 时仍须由 SetVideoBillingAuthCache 注入的失效器驱逐")
}

func gc320B3GrokInt64Ptr(v int64) *int64 { return &v }
