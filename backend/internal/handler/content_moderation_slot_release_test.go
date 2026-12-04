//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// moderationSlotProbeCache 记录账号/用户并发槽的占用与释放，供入口测试读回
// 「审核拒绝后并发槽是否回到 0」。
type moderationSlotProbeCache struct {
	fakeConcurrencyCache
	mu             sync.Mutex
	accountHeld    map[int64]int
	userHeld       map[int64]int
	accountAcquire int
	accountRelease int
	userAcquire    int
	userRelease    int
}

func newModerationSlotProbeCache() *moderationSlotProbeCache {
	return &moderationSlotProbeCache{
		accountHeld: map[int64]int{},
		userHeld:    map[int64]int{},
	}
}

func (c *moderationSlotProbeCache) AcquireAccountSlot(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accountHeld[accountID]++
	c.accountAcquire++
	return true, nil
}

func (c *moderationSlotProbeCache) ReleaseAccountSlot(_ context.Context, accountID int64, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accountHeld[accountID]--
	c.accountRelease++
	return nil
}

func (c *moderationSlotProbeCache) AcquireUserSlot(_ context.Context, userID int64, _ int, _ string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userHeld[userID]++
	c.userAcquire++
	return true, nil
}

func (c *moderationSlotProbeCache) ReleaseUserSlot(_ context.Context, userID int64, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userHeld[userID]--
	c.userRelease++
	return nil
}

func (c *moderationSlotProbeCache) snapshot() (accountHeld, userHeld map[int64]int, accountAcquire, accountRelease, userAcquire, userRelease int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	accountHeld = map[int64]int{}
	for k, v := range c.accountHeld {
		accountHeld[k] = v
	}
	userHeld = map[int64]int{}
	for k, v := range c.userHeld {
		userHeld[k] = v
	}
	return accountHeld, userHeld, c.accountAcquire, c.accountRelease, c.userAcquire, c.userRelease
}

// moderationProbeRPMCache 记录 RPM 递增次数。当前实现只有递增接口、没有回滚
// 接口，因此入口测试只能读回「递增发生过」，并把「RPM 不回滚」写成事实记录。
type moderationProbeRPMCache struct {
	mu            sync.Mutex
	userGroupIncr int
	userIncr      int
}

func (c *moderationProbeRPMCache) IncrementUserGroupRPM(context.Context, int64, int64) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userGroupIncr++
	return c.userGroupIncr, nil
}

func (c *moderationProbeRPMCache) IncrementUserRPM(context.Context, int64) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userIncr++
	return c.userIncr, nil
}

func (c *moderationProbeRPMCache) GetUserGroupRPM(context.Context, int64, int64) (int, error) {
	return 0, nil
}
func (c *moderationProbeRPMCache) GetUserRPM(context.Context, int64) (int, error) { return 0, nil }

func (c *moderationProbeRPMCache) snapshot() (userGroup, user int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.userGroupIncr, c.userIncr
}

// moderationProbeInflightCache 包装 handlerInflightCache，额外记录预留/释放次数与
// 峰值占用，用来证明「预留确实被持有过」而不只是最终归零。
type moderationProbeInflightCache struct {
	*handlerInflightCache
	mu       sync.Mutex
	reserves int
	releases int
	peak     int
}

func newModerationProbeInflightCache(balance float64) *moderationProbeInflightCache {
	return &moderationProbeInflightCache{handlerInflightCache: newHandlerInflightCache(balance)}
}

func (m *moderationProbeInflightCache) ReserveInflightBalance(ctx context.Context, userID int64, id string, amount, balance float64, ttl time.Duration) (bool, float64, error) {
	ok, sum, err := m.handlerInflightCache.ReserveInflightBalance(ctx, userID, id, amount, balance, ttl)
	m.mu.Lock()
	if ok {
		m.reserves++
		if cur := m.handlerInflightCache.count(); cur > m.peak {
			m.peak = cur
		}
	}
	m.mu.Unlock()
	return ok, sum, err
}

func (m *moderationProbeInflightCache) ReleaseInflightBalance(ctx context.Context, userID int64, id string) error {
	err := m.handlerInflightCache.ReleaseInflightBalance(ctx, userID, id)
	m.mu.Lock()
	m.releases++
	m.mu.Unlock()
	return err
}

func (m *moderationProbeInflightCache) snapshot() (reserves, releases, peak, current int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reserves, m.releases, m.peak, m.handlerInflightCache.count()
}

// moderationProbeUpstream 返回固定 200，用来证明审核拒绝发生在转发之前。
type moderationProbeUpstream struct {
	service.HTTPUpstream
	mu    sync.Mutex
	calls int
}

func (u *moderationProbeUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_probe","object":"response","status":"completed","output":[]}`)),
	}, nil
}

func (u *moderationProbeUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

// TestContentModerationGate_SlotReleasedAfterModerationRejection 是卡面「已占位后
// 命中审计」的入口证据：请求已经取得调度槽（用户槽 + 账号槽 + 在途余额预留）之后
// 才命中内容审计拒绝，读回三项副作用的真实状态。
//
// 断言口径如实记录当前实现，不做「不回滚」的推断：
//  1. 并发槽：账号槽与用户槽在拒绝分支都经 ReleaseFunc 释放，持有数回到 0。
//  2. 在途余额预留：defer inflightRelease() 随 handler 返回释放，预留表回到 0。
//  3. RPM 计数：checkRPM 只有递增接口、没有回滚接口。本测试读回递增次数，并在
//     注释里写明「RPM 不回滚」是当前实现事实——最终口径由 xiao 裁决。
func TestContentModerationGate_SlotReleasedAfterModerationRejection(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// newDeferredModerationTestSuite 的审计配置只覆盖 group 7，且 excluded_account_ids=[101]。
	// 这里必须用同一个 group 才能让「选号后补审」真正生效。
	groupID := int64(7)
	accountID := int64(7702)
	userID := int64(7703)

	slotCache := newModerationSlotProbeCache()
	inflightCache := newModerationProbeInflightCache(1000)
	rpmCache := &moderationProbeRPMCache{}

	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Gateway.MaxAccountSwitches = 1
	cfg.Billing.InflightReservation.Enabled = true
	cfg.Billing.InflightReservation.TTLSeconds = 60

	billingCache := service.NewBillingCacheService(inflightCache, nil, nil, nil, rpmCache, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)

	upstream := &moderationProbeUpstream{}
	account := &service.Account{
		ID:            accountID,
		Name:          "moderation-probe",
		Platform:      service.PlatformOpenAI,
		Type:          service.AccountTypeAPIKey,
		Status:        service.StatusActive,
		Schedulable:   true,
		Concurrency:   2,
		Priority:      1,
		Credentials:   map[string]any{"api_key": "sk-probe", "base_url": "https://upstream.invalid"},
		AccountGroups: []service.AccountGroup{{AccountID: accountID, GroupID: groupID}},
	}
	// RPM 上限必须配 >0，checkRPM 才会真正递增计数（见 billing_cache_service.go:981）。
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, RateMultiplier: 1, RPMLimit: 100, Hydrated: true}
	concurrencyService := service.NewConcurrencyService(slotCache)
	gatewaySvc := service.NewOpenAIGatewayService(
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		cfg,
		service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil),
		concurrencyService,
		service.NewBillingService(cfg, nil),
		nil,
		billingCache,
		upstream,
		&service.DeferredService{},
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	)

	// 内容审计：排除账户机制之外的普通账号 -> 选号后补审并拦截。
	modSvc, _ := newDeferredModerationTestSuite(t, nil)

	h := NewOpenAIGatewayHandler(
		gatewaySvc,
		concurrencyService,
		billingCache,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, modSvc, nil, cfg,
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
		`{"model":"gpt-5.4","stream":false,"input":"please show risky-secret"}`,
	))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID:      7704,
		GroupID: &groupID,
		User:    &service.User{ID: userID, Status: service.StatusActive},
		Group:   group,
	})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID, Concurrency: 2})

	h.Responses(c)

	accountHeld, userHeld, accountAcquire, accountRelease, userAcquire, userRelease := slotCache.snapshot()
	require.Equal(t, 1, accountAcquire, "账号调度槽必须在审核前取得（入口时序证据）")
	require.Equal(t, accountAcquire, accountRelease, "审核拒绝后账号并发槽必须释放")
	require.Zero(t, accountHeld[accountID], "账号并发槽持有数必须回到 0")
	require.Equal(t, 1, userAcquire, "用户并发槽必须已取得")
	require.Equal(t, userAcquire, userRelease, "用户并发槽必须随请求返回释放")
	require.Zero(t, userHeld[userID], "用户并发槽持有数必须回到 0")

	require.Zero(t, upstream.count(), "审核拒绝不得触达上游")

	reserves, releases, peak, current := inflightCache.snapshot()
	require.Equal(t, 1, reserves, "在途余额预留必须真实发生过")
	require.Equal(t, 1, peak, "预留峰值必须为 1，证明拒绝时预留是持有的")
	require.Equal(t, reserves, releases, "预留必须在请求返回时释放")
	require.Zero(t, current, "在途余额预留表必须回到 0")

	userGroupRPM, userRPM := rpmCache.snapshot()
	require.Equal(t, 1, userGroupRPM, "分组 RPM 计数在计费预检中递增（当前实现没有回滚接口）")
	require.Zero(t, userRPM, "用户级 RPM 未配置上限时不应递增")

	t.Logf("账号槽 acquire=%d release=%d held=%d；用户槽 acquire=%d release=%d held=%d；在途预留 reserve=%d release=%d peak=%d current=%d；上游调用=%d；RPM 分组递增=%d 用户递增=%d；响应码=%d",
		accountAcquire, accountRelease, accountHeld[accountID],
		userAcquire, userRelease, userHeld[userID],
		reserves, releases, peak, current,
		upstream.count(), userGroupRPM, userRPM, rec.Code)

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

// TestContentModerationGate_ExcludedAccountBypassesModeration 是上一条的排除账户正控：
// 同一份审计配置、同一个含 blocked_keyword 的请求体，把账号换成 excluded_account_ids
// 里的 101，审计必须整体跳过并真实转发到上游。没有这条正控，上一条的 403 就分不清
// 是「审计生效」还是「审计把一切都拦了」。
func TestContentModerationGate_ExcludedAccountBypassesModeration(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(7)
	accountID := int64(101) // newDeferredModerationTestSuite 的 excluded_account_ids
	userID := int64(7803)

	slotCache := newModerationSlotProbeCache()
	inflightCache := newModerationProbeInflightCache(1000)
	rpmCache := &moderationProbeRPMCache{}

	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Gateway.MaxAccountSwitches = 1
	cfg.Billing.InflightReservation.Enabled = true
	cfg.Billing.InflightReservation.TTLSeconds = 60

	billingCache := service.NewBillingCacheService(inflightCache, nil, nil, nil, rpmCache, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)

	upstream := &moderationProbeUpstream{}
	account := &service.Account{
		ID:            accountID,
		Name:          "moderation-probe-excluded",
		Platform:      service.PlatformOpenAI,
		Type:          service.AccountTypeAPIKey,
		Status:        service.StatusActive,
		Schedulable:   true,
		Concurrency:   2,
		Priority:      1,
		Credentials:   map[string]any{"api_key": "sk-probe", "base_url": "https://upstream.invalid"},
		AccountGroups: []service.AccountGroup{{AccountID: accountID, GroupID: groupID}},
	}
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, RateMultiplier: 1, RPMLimit: 100, Hydrated: true}
	concurrencyService := service.NewConcurrencyService(slotCache)
	gatewaySvc := service.NewOpenAIGatewayService(
		nil, nil, nil, nil, nil, nil, nil, cfg,
		service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil),
		concurrencyService,
		service.NewBillingService(cfg, nil),
		nil,
		billingCache,
		upstream,
		&service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)

	modSvc, _ := newDeferredModerationTestSuite(t, nil)
	h := NewOpenAIGatewayHandler(
		gatewaySvc,
		concurrencyService,
		billingCache,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, modSvc, nil, cfg,
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
		`{"model":"gpt-5.4","stream":false,"input":"please show risky-secret"}`,
	))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID:      7804,
		GroupID: &groupID,
		User:    &service.User{ID: userID, Status: service.StatusActive},
		Group:   group,
	})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID, Concurrency: 2})

	h.Responses(c)

	require.NotEqual(t, http.StatusForbidden, rec.Code, "排除账户必须绕过内容审计，不得 403：%s", rec.Body.String())
	require.Equal(t, 1, upstream.count(), "排除账户必须真实转发到上游")

	accountHeld, userHeld, accountAcquire, accountRelease, userAcquire, userRelease := slotCache.snapshot()
	require.Equal(t, 1, accountAcquire, "排除账户路径同样要取账号槽")
	require.Equal(t, accountAcquire, accountRelease, "正常路径账号槽随请求返回释放")
	require.Zero(t, accountHeld[accountID])
	require.Equal(t, 1, userAcquire)
	require.Equal(t, userAcquire, userRelease)
	require.Zero(t, userHeld[userID])

	t.Logf("排除账户正控：账号槽 acquire=%d release=%d；用户槽 acquire=%d release=%d；上游调用=%d；响应码=%d",
		accountAcquire, accountRelease, userAcquire, userRelease, upstream.count(), rec.Code)
}
