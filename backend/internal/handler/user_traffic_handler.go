package handler

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// 个人在途/已结算请求视图（GLORYCODE 0.3.20、计划 DB01–DB03）。
//
// 数据源有两处，语义不同，必须分开返回：
//   - 在途：service.UsageInflightService / UsageInflightStore.ListByUser。这是请求级
//     快照（request_id / 模型 / 开始时间），只有它才能回答「我这条请求还在不在跑」。
//     绝不能用 Redis 并发槽位数代替——槽位是计数，漏注销时会虚高。
//   - 已结算：usage_logs 里本人已落账的记录，分页走 SQL。
//
// 投影原则（DB01 验收原文「仅当前用户新鲜请求，不返回其他账号、管理员字段、邮箱或凭据」）：
// 响应体只出现请求自身属性，快照里的 Email / Username / UserID 一律不出现在 JSON 里，
// 也不接受任何 user_id 查询参数——身份永远取自已认证主体，伪造 user_id 无法换人。

const (
	// userTrafficDefaultHours 是「已结算」默认回看窗口，避免一次查询扫全表。
	userTrafficDefaultHours = 24
	// userTrafficMaxHours 是窗口上限（7 天）。
	userTrafficMaxHours = 168
	// userTrafficMaxInflightItems 是单次返回的在途条目上限（真的挂起请求不会这么多）。
	userTrafficMaxInflightItems = 200
)

// UserTrafficInflightItem 是一条本人仍在途请求的对外字段（白名单）。
type UserTrafficInflightItem struct {
	RequestID  string    `json:"request_id"`
	APIKeyID   int64     `json:"api_key_id"`
	APIKeyName string    `json:"api_key_name"`
	GroupID    int64     `json:"group_id"`
	Model      string    `json:"model"`
	Stream     bool      `json:"stream"`
	StartedAt  time.Time `json:"started_at"`
	ElapsedMS  int64     `json:"elapsed_ms"`
	State      string    `json:"state"`
}

// UserTrafficSettledItem 是一条本人已结算请求的对外字段（白名单）。
type UserTrafficSettledItem struct {
	ID          int64     `json:"id"`
	RequestID   string    `json:"request_id"`
	APIKeyID    int64     `json:"api_key_id"`
	Model       string    `json:"model"`
	RequestType string    `json:"request_type"`
	Stream      bool      `json:"stream"`
	StartedAt   time.Time `json:"started_at"`
	DurationMS  int       `json:"duration_ms"`
	TotalCost   float64   `json:"total_cost"`
	ActualCost  float64   `json:"actual_cost"`
	State       string    `json:"state"`
}

// UserTrafficInflightBucket 是「在途」分桶：不分页（条目天然很少），带总数。
type UserTrafficInflightBucket struct {
	Items []UserTrafficInflightItem `json:"items"`
	Count int                       `json:"count"`
	// Truncated 表示命中上限被截断（count 只反映返回条数，不是真实总数）。
	Truncated bool `json:"truncated"`
	// Limit 是本次生效的条目上限，便于前端提示。
	Limit int `json:"limit"`
}

// UserTrafficSettledBucket 是「已结算」分桶：分页走 usage_logs。
type UserTrafficSettledBucket struct {
	Items    []UserTrafficSettledItem `json:"items"`
	Total    int64                    `json:"total"`
	Page     int                      `json:"page"`
	PageSize int                      `json:"page_size"`
	Pages    int                      `json:"pages"`
}

// UserTrafficErrorBucket 是「错误记录」分桶：复用已脱敏的用户错误视图。
type UserTrafficErrorBucket struct {
	Items    []*service.UserErrorRequest `json:"items"`
	Total    int64                       `json:"total"`
	Page     int                         `json:"page"`
	PageSize int                         `json:"page_size"`
	Pages    int                         `json:"pages"`
	// Visible 表明管理员是否对本用户开放了错误记录可见性。
	// /usage/errors 关闭时返回 403；本接口不整体失败，但必须让前端能区分
	// 「确实没有错误」与「无权限看错误」，否则角标会误导。
	Visible bool `json:"visible"`
}

// UserTrafficSummary 是三个分桶的计数摘要，用于页签上的角标。
//
// 注意：即使请求用 state= 只取了某一个分桶，三个计数也都会被计算并填充
// （见 Traffic），避免前端角标把「未选中」误读成 0。
type UserTrafficSummary struct {
	Inflight int   `json:"inflight"`
	Settled  int64 `json:"settled"`
	Errors   int64 `json:"errors"`
}

// UserTrafficReport 是 GET /api/v1/usage/traffic 的响应体。
type UserTrafficReport struct {
	Summary               UserTrafficSummary        `json:"summary"`
	Inflight              UserTrafficInflightBucket `json:"inflight"`
	Settled               UserTrafficSettledBucket  `json:"settled"`
	Errors                UserTrafficErrorBucket    `json:"errors"`
	WindowHours           int                       `json:"window_hours"`
	InflightMaxAgeSeconds int                       `json:"inflight_max_age_seconds"`
	GeneratedAt           time.Time                 `json:"generated_at"`
}

// UserTrafficHandler 承载本人流量/在途视图的两个只读接口。
//
// 它只挂依赖 HTTP 服务，不碰并发槽位，也不做任何替他人查询的入口：
// userID 一律来自 GetAuthSubjectFromContext。
type UserTrafficHandler struct {
	inflightService *service.UsageInflightService
	usageService    *service.UsageService
	keyOptions      service.UserTrafficKeyOptionReader
	opsService      *service.OpsService
	settingService  *service.SettingService
}

// NewUserTrafficHandler 构造用户面流量视图 handler。
//
// keyOptions 走专用仓储（含软删 Key），不用 apiKeyService.List —— 后者排除
// deleted_at 非空的行，会让用户删掉 Key 后无法按其筛选历史。见 DB02。
func NewUserTrafficHandler(
	inflightService *service.UsageInflightService,
	usageService *service.UsageService,
	keyOptions service.UserTrafficKeyOptionReader,
	opsService *service.OpsService,
	settingService *service.SettingService,
) *UserTrafficHandler {
	return &UserTrafficHandler{
		inflightService: inflightService,
		usageService:    usageService,
		keyOptions:      keyOptions,
		opsService:      opsService,
		settingService:  settingService,
	}
}

// Traffic 返回本人当前在途请求 + 指定窗口内的已结算记录 + 错误记录。
// GET /api/v1/usage/traffic
//
// 查询参数：
//
//	api_key_id  可选，按本人 API Key 过滤（他人的 key 只会得到空集）
//	model       可选，精确匹配（与 /usage 列表同口径，三个分桶一致）
//	state       可选 all|inflight|settled|error，默认 all：只影响**返回哪些 items**，
//	            不影响 summary 的三个计数
//	hours       可选 1..168，已结算/错误回看窗口，默认 24
//	page/page_size 可选，作用于已结算与错误分桶
//
// 注意：**不读取 user_id 参数**。身份只取自已认证主体，伪造 user_id 不会换人。
func (h *UserTrafficHandler) Traffic(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return
	}

	state := strings.ToLower(strings.TrimSpace(c.DefaultQuery("state", "all")))
	switch state {
	case "all", "inflight", "settled", "error":
	default:
		response.BadRequest(c, "Invalid state, allowed values: all, inflight, settled, error")
		return
	}

	hours := userTrafficDefaultHours
	if raw := strings.TrimSpace(c.Query("hours")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > userTrafficMaxHours {
			response.BadRequest(c, "Invalid hours, allowed range: 1-168")
			return
		}
		hours = n
	}

	var filterAPIKeyID int64
	if raw := strings.TrimSpace(c.Query("api_key_id")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			response.BadRequest(c, "Invalid api_key_id")
			return
		}
		filterAPIKeyID = n
	}
	modelFilter := strings.TrimSpace(c.Query("model"))

	page, pageSize := response.ParsePagination(c)
	params := pagination.PaginationParams{
		Page:      page,
		PageSize:  pageSize,
		SortBy:    "created_at",
		SortOrder: "desc",
	}

	now := time.Now()
	windowStart := now.Add(-time.Duration(hours) * time.Hour)
	ctx := c.Request.Context()

	report := UserTrafficReport{
		WindowHours:           hours,
		InflightMaxAgeSeconds: int(service.UsageInflightMaxAge / time.Second),
		GeneratedAt:           now,
		Inflight: UserTrafficInflightBucket{
			Items: []UserTrafficInflightItem{},
			Limit: userTrafficMaxInflightItems,
		},
		Settled: UserTrafficSettledBucket{Items: []UserTrafficSettledItem{}, Page: page, PageSize: pageSize},
		Errors:  UserTrafficErrorBucket{Items: []*service.UserErrorRequest{}, Page: page, PageSize: pageSize},
	}

	// 三个分桶的计数**始终**计算：state= 只决定 items 是否随响应返回。
	// 否则前端在 state=settled 时会把在途/错误角标显示成 0，误导用户。
	inflightItems, truncated, err := h.userInflightItems(ctx, subject.UserID, filterAPIKeyID, modelFilter, now)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	settledBucket, err := h.userSettledBucket(ctx, subject.UserID, filterAPIKeyID, modelFilter, windowStart, params)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	errorBucket, err := h.userErrorBucket(ctx, subject.UserID, filterAPIKeyID, modelFilter, windowStart, params)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	report.Summary.Inflight = len(inflightItems)
	report.Summary.Settled = settledBucket.Total
	report.Summary.Errors = errorBucket.Total
	report.Inflight.Truncated = truncated
	report.Errors.Visible = errorBucket.Visible

	if state == "all" || state == "inflight" {
		report.Inflight.Items = inflightItems
		report.Inflight.Count = len(inflightItems)
	}
	if state == "all" || state == "settled" {
		report.Settled = settledBucket
	}
	if state == "all" || state == "error" {
		report.Errors = errorBucket
	}

	response.Success(c, report)
}

// TrafficKeys 返回本人可用于筛选的 API Key 选项。
// GET /api/v1/usage/traffic/keys
//
// 与 /usage/traffic 的 api_key_id 过滤一致：**包含已软删的 Key**（deleted=true），
// 因为删除 Key 不该剥夺用户回看自己历史流量的能力。软删行排在后面，active 优先。
// 支持 q=<name 模糊> 与 q=#<id> 精确检索；永不返回 sk- 明文。
func (h *UserTrafficHandler) TrafficKeys(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	if h.keyOptions == nil {
		response.Error(c, http.StatusServiceUnavailable, "API key options service not available")
		return
	}

	options, err := h.keyOptions.TrafficKeyOptions(c.Request.Context(), subject.UserID, c.Query("q"))
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if options == nil {
		options = []service.TrafficKeyOption{}
	}
	response.Success(c, gin.H{"items": options})
}

// userInflightItems 投影本人新鲜在途请求。
//
// 只调 service.UsageInflightService.ListUserInflightRequests（内部就是
// UsageInflightStore.ListByUser + 现有过期过滤），不读并发槽位。
// 返回 truncated 表明命中上限被截断，让前端不把「200 条」当真实总数。
func (h *UserTrafficHandler) userInflightItems(
	ctx context.Context, userID, filterAPIKeyID int64, modelFilter string, now time.Time,
) (items []UserTrafficInflightItem, truncated bool, err error) {
	if h.inflightService == nil {
		return []UserTrafficInflightItem{}, false, nil
	}
	snapshots, err := h.inflightService.ListUserInflightRequests(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	items = make([]UserTrafficInflightItem, 0, len(snapshots))
	for _, snap := range snapshots {
		if filterAPIKeyID > 0 && snap.APIKeyID != filterAPIKeyID {
			continue
		}
		// 与 settled 的 ModelFilterSource=requested 精确口径对齐：
		// 一律精确匹配（忽略大小写），不做前缀/模糊，避免三个分桶口径不一。
		if modelFilter != "" && !strings.EqualFold(snap.Model, modelFilter) {
			continue
		}
		elapsed := int64(0)
		if !snap.StartedAt.IsZero() && now.After(snap.StartedAt) {
			elapsed = now.Sub(snap.StartedAt).Milliseconds()
		}
		if len(items) >= userTrafficMaxInflightItems {
			return items, true, nil
		}
		items = append(items, UserTrafficInflightItem{
			RequestID:  snap.RequestID,
			APIKeyID:   snap.APIKeyID,
			APIKeyName: snap.APIKeyName,
			GroupID:    snap.GroupID,
			Model:      snap.Model,
			Stream:     snap.Stream,
			StartedAt:  snap.StartedAt,
			ElapsedMS:  elapsed,
			State:      "inflight",
		})
	}
	return items, false, nil
}

// userSettledBucket 投影本人窗口内已结算记录（usage_logs 分页）。
func (h *UserTrafficHandler) userSettledBucket(
	ctx context.Context, userID, filterAPIKeyID int64, modelFilter string, windowStart time.Time, params pagination.PaginationParams,
) (UserTrafficSettledBucket, error) {
	bucket := UserTrafficSettledBucket{Items: []UserTrafficSettledItem{}, Page: params.Page, PageSize: params.PageSize}
	if h.usageService == nil {
		return bucket, nil
	}
	filters := usagestats.UsageLogFilters{
		UserID:            userID,
		APIKeyID:          filterAPIKeyID,
		Model:             modelFilter,
		ModelFilterSource: usagestats.ModelSourceRequested,
		StartTime:         &windowStart,
	}
	records, result, err := h.usageService.ListWithFilters(ctx, params, filters)
	if err != nil {
		return bucket, err
	}
	for i := range records {
		rec := &records[i]
		// 展示名与筛选口径同源：上面用 ModelFilterSource=ModelSourceRequested 筛，
		// 这里就必须回「请求名」。dto/mappers.go:738-748（/usage 列表）已是
		// RequestedModel 非空优先、空再回退 Model；usage_log.go:115-117 也声明
		// RequestedModel 为空时按 Model 兼容历史行。此前直接回 rec.Model 会让
		// 存量行（model=解析后模型、requested_model=请求模型）在筛选命中后
		// 展示成另一个名字，与 /usage 同一条 request_id 对不上。
		displayModel := rec.RequestedModel
		if displayModel == "" {
			displayModel = rec.Model
		}
		bucket.Items = append(bucket.Items, UserTrafficSettledItem{
			ID:          rec.ID,
			RequestID:   rec.RequestID,
			APIKeyID:    rec.APIKeyID,
			Model:       displayModel,
			RequestType: rec.EffectiveRequestType().String(),
			Stream:      rec.Stream,
			StartedAt:   rec.CreatedAt,
			DurationMS:  durationMsOrZero(rec.DurationMs),
			TotalCost:   rec.TotalCost,
			ActualCost:  rec.ActualCost,
			State:       "settled",
		})
	}
	if result != nil {
		bucket.Total = result.Total
		bucket.Page = result.Page
		bucket.PageSize = result.PageSize
		bucket.Pages = result.Pages
	}
	return bucket, nil
}

// userErrorBucket 投影本人窗口内错误记录（复用已脱敏的用户错误视图 + 现有可见性开关）。
//
// 与 /usage/errors 同一开关。关闭时不返回条目，但把 Visible=false 带给前端，
// 让 UI 能区分「没有错误」与「无权限看错误」。
func (h *UserTrafficHandler) userErrorBucket(
	ctx context.Context, userID, filterAPIKeyID int64, modelFilter string, windowStart time.Time, params pagination.PaginationParams,
) (UserTrafficErrorBucket, error) {
	bucket := UserTrafficErrorBucket{Items: []*service.UserErrorRequest{}, Page: params.Page, PageSize: params.PageSize}
	if h.opsService == nil {
		return bucket, nil
	}
	// 与 /usage/errors 同一开关：关闭时 fail-closed 不给条目，但标记不可见。
	if h.settingService == nil || !h.settingService.IsUserErrorViewAllowed(ctx) {
		return bucket, nil
	}
	bucket.Visible = true
	filter := &service.OpsErrorLogFilter{
		Page:      params.Page,
		PageSize:  params.PageSize,
		StartTime: &windowStart,
		Model:     modelFilter,
		// 与 settled/inflight 统一为精确匹配（/usage/errors 自身的模糊搜索语义不变）。
		ModelExactMatch: modelFilter != "",
	}
	if filterAPIKeyID > 0 {
		keyID := filterAPIKeyID
		filter.APIKeyID = &keyID
	}
	list, err := h.opsService.ListUserErrorRequests(ctx, userID, filter)
	if err != nil {
		return bucket, err
	}
	if list != nil {
		bucket.Items = list.Items
		bucket.Total = int64(list.Total)
		bucket.Page = list.Page
		bucket.PageSize = list.PageSize
		if list.PageSize > 0 {
			bucket.Pages = int((int64(list.Total) + int64(list.PageSize) - 1) / int64(list.PageSize))
		}
	}
	return bucket, nil
}

func durationMsOrZero(v *int) int {
	if v == nil || *v < 0 {
		return 0
	}
	return *v
}
