package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const (
	// videoLookupUnavailableRetryAfterSeconds is how long a polling client should
	// wait before re-reading a task the gateway cannot serve for the moment.
	// Video lookups are idempotent reads, so retrying is always the right advice.
	videoLookupUnavailableRetryAfterSeconds = 5
	// videoLookupAccountUnavailableMessage must never say "not found": the task
	// exists and was already accepted (and billed), only its bound account is
	// temporarily unusable. Telling the client "not found" makes it abandon a
	// task it already paid for.
	videoLookupAccountUnavailableMessage = "Video task exists but its bound account is temporarily unavailable; please retry later"
	// videoLookupRouteGroupUnresolvedMessage keeps the failure visible without
	// claiming the task is missing: a route-group/cache read failure is either
	// transient or a configuration error, never evidence the task does not exist.
	videoLookupRouteGroupUnresolvedMessage = "Video task exists but its route group could not be resolved; please retry later"
)

// GrokImages handles xAI image generation/editing through Grok groups.
func (h *OpenAIGatewayHandler) GrokImages(c *gin.Context) {
	endpoint := service.GrokMediaEndpointImagesGenerations
	if strings.Contains(c.Request.URL.Path, "/images/edits") {
		endpoint = service.GrokMediaEndpointImagesEdits
	}
	h.handleGrokMedia(c, endpoint, "")
}

// GrokVideoGeneration handles xAI video generation through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoGeneration(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosGenerations, "")
}

// GrokVideoEdit handles asynchronous xAI video edits through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoEdit(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosEdits, "")
}

// GrokVideoExtension handles asynchronous xAI video extensions through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoExtension(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosExtensions, "")
}

// GrokVideoStatus handles xAI video status retrieval through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoStatus(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideoStatus, c.Param("request_id"))
}

// GrokVideoContent proxies downloadable video content through the task's upstream account.
func (h *OpenAIGatewayHandler) GrokVideoContent(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideoContent, c.Param("request_id"))
}

func (h *OpenAIGatewayHandler) handleGrokMedia(c *gin.Context, endpoint service.GrokMediaEndpoint, requestID string) {
	platform := service.PlatformGrok
	noAccountCode, noAccountMessage := "grok_media_no_eligible_account", "No eligible Grok media accounts"
	if endpoint.IsOpenAIAsyncVideo() {
		platform = service.PlatformOpenAI
		noAccountCode, noAccountMessage = "seedance_no_eligible_account", "No eligible Seedance accounts"
		if endpoint.IsCompatibleVideo() {
			noAccountCode, noAccountMessage = "video_no_eligible_account", "No eligible compatible video accounts"
		}
	}
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)

	requestStart := time.Now()
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return
	}

	reqLog := requestLogger(
		c,
		"handler.openai_gateway.grok_media",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
		zap.String("endpoint", string(endpoint)),
	)
	// lookupLog is reqLog without the primary-group binding. The two "task
	// exists but cannot be served right now" events below must each serialize
	// exactly one numeric group_id, and that value has to be the group the
	// event is actually about — the candidate route that failed to resolve, or
	// the group used to select the account. Repeating the request-level group
	// under the same key makes collectors attribute the event to either group.
	lookupLog := requestLogger(
		c,
		"handler.openai_gateway.grok_media",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.String("endpoint", string(endpoint)),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	var body []byte
	var err error
	if endpoint.RequiresRequestBody() {
		body, err = pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil {
			if handleRequestBodyReadError(c, reqLog, err) {
				return
			}
			status, message := requestBodyReadFailure(reqLog, c.Request, err)
			h.errorResponse(c, status, "invalid_request_error", message)
			return
		}
		if len(body) == 0 {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Request body is empty")
			return
		}
	}

	contentType := c.GetHeader("Content-Type")
	requestInfo := service.ParseGrokMediaRequest(contentType, body)
	if endpoint == service.SeedanceEndpointCreate {
		requestInfo, err = service.ParseSeedanceRequest(body)
		if err != nil {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
	}
	requestModel := requestInfo.Model
	routingModel := service.NormalizeGrokMediaModelForEndpoint(endpoint, requestModel, requestInfo.HasInputImage())
	if endpoint.IsGenerationRequest() && strings.TrimSpace(requestModel) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if endpoint.IsVideoLookupRequest() && strings.TrimSpace(requestID) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "request_id is required")
		return
	}

	reqLog = reqLog.With(zap.String("model", requestModel))
	lookupLog = lookupLog.With(zap.String("model", requestModel))
	setOpsRequestContext(c, requestModel, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))

	// The singular compatible-video protocol is served by OpenAI relay accounts by
	// default. A composite group decides instead: only an explicit
	// composite_model_routes decision that resolves the requested model to grok
	// moves the request onto the native Grok video upstream, so it reaches the
	// grok accounts the group actually has. Every other resolution — no route, a
	// route to another platform, the built-in model-name detector, account
	// ownership — keeps the existing relay behaviour untouched.
	compatibleVideoOnGrok := false
	if endpoint.IsCompatibleVideo() && apiKey.Group != nil && apiKey.Group.Platform == service.PlatformComposite {
		if upstreamModel, onGrok := h.compositeCompatibleVideoGrokUpstreamModel(reqLog, c, apiKey.Group.ID, requestModel); onGrok {
			platform = service.PlatformGrok
			compatibleVideoOnGrok = true
			// A route may rename the model (public my-video → upstream
			// grok-imagine-video). The native path must schedule and forward with
			// the route's upstream model; the relay branch below keeps the public
			// model in the body byte for byte.
			if upstreamModel != "" && upstreamModel != requestModel {
				reqLog = reqLog.With(zap.String("upstream_model", upstreamModel))
				reqLog.Info("grok_media.composite_route_upstream_model",
					zap.String("public_model", requestModel),
					zap.String("upstream_model", upstreamModel),
				)
				body = service.RewriteCompatibleVideoRequestModel(body, upstreamModel)
				requestInfo = service.ParseGrokMediaRequest(contentType, body)
				requestModel = upstreamModel
				routingModel = service.NormalizeGrokMediaModelForEndpoint(endpoint, requestModel, requestInfo.HasInputImage())
			}
		}
	}

	// GC320 F03/F04: pricing admission for billable Grok media generation happens after
	// the scheduler picks the account (see inside the selection loop below) because the
	// billed identity is the selected account's own mapped model, exactly like
	// settlement (account.GetMappedModel + catalogBillingModel). Checking the
	// channel/routing model before selection rejected priced mappings and could admit
	// requests by borrowing a sibling account's price. Status/content lookups are unbilled.
	if endpoint.IsGenerationRequest() {
		if !service.GroupAllowsImageGeneration(apiKey.Group) {
			h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
			return
		}
		if moderationBody := requestInfo.ModerationBody(); len(moderationBody) > 0 {
			decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIImages, requestModel, moderationBody)
			if decision != nil && !decision.AllowNextStage {
				h.openAISecurityAuditError(c, decision)
				return
			}
		}
		imageReleaseFunc, acquired := h.acquireImageGenerationSlot(c, streamStarted)
		if !acquired {
			return
		}
		if imageReleaseFunc != nil {
			defer imageReleaseFunc()
		}
	}

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	routeState := newKeyRouteAdmissionState(c, apiKey, h.gatewayService, h.billingCacheService)
	defer routeState.Close()
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	userReleaseFunc, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	if quotaPlatform == "" {
		quotaPlatform = platform
	}
	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, quotaPlatform); err != nil {
		reqLog.Info("grok_media.billing_eligibility_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.errorResponse(c, status, code, message)
		return
	}

	sessionSeed := body
	if len(sessionSeed) == 0 && strings.TrimSpace(requestID) != "" {
		sessionSeed = []byte(requestID)
	}
	sessionHash := h.gatewayService.GenerateExplicitSessionHash(c, sessionSeed)
	boundLookupAccountID := int64(0)
	var durableVideoJob *service.VideoBillingJob
	if endpoint.IsVideoLookupRequest() {
		sessionHash = service.GrokMediaVideoRequestSessionHash(requestID, subject.UserID, apiKey.ID)
		if h.gatewayService.HasDurableVideoBilling() {
			for _, gid := range apiKey.CandidateGroupIDs() {
				job, loadErr := h.gatewayService.LoadVideoBillingJob(c.Request.Context(), requestID, subject.UserID, apiKey.ID, gid)
				if loadErr != nil {
					h.errorResponse(c, http.StatusServiceUnavailable, "billing_unavailable", "Video task storage unavailable")
					return
				}
				if job == nil {
					continue
				}
				routed, routeErr := h.gatewayService.ResolveAPIKeyRouteGroup(c.Request.Context(), apiKey, gid)
				if routeErr != nil {
					// The durable job exists (it was loaded just above for this
					// exact owner tuple), so the task is not missing: the key's
					// route group could not be resolved. That is a cache/DB read
					// failure or a configuration drift, both retryable — never a
					// 404, which would make the client abandon a billed task.
					lookupLog.Warn("grok_media.video_lookup_route_group_unresolved",
						zap.Int64("key_id", apiKey.ID),
						// Never a second group_id: the request-level primary
						// is carried under its own name, and group_id stays
						// the candidate route the durable job was found under.
						zap.Int64("group_id", gid),
						zap.Int64("primary_group_id", derefGroupID(apiKey.GroupID)),
						zap.Error(routeErr),
					)
					c.Header("Retry-After", strconv.Itoa(videoLookupUnavailableRetryAfterSeconds))
					h.errorResponse(c, http.StatusServiceUnavailable, "service_unavailable", videoLookupRouteGroupUnresolvedMessage)
					return
				}
				apiKey = routed
				durableVideoJob = job
				boundLookupAccountID = job.AccountID
				c.Request = c.Request.WithContext(service.ContextWithAPIKeyRoute(c.Request.Context(), apiKey))
				break
			}
		}
		if durableVideoJob == nil {
			boundLookupAccountID, err = h.gatewayService.ResolveGrokMediaVideoRequestAccount(c.Request.Context(), apiKey.GroupID, requestID, subject.UserID, apiKey.ID)
			if apiKey.HasMultipleRoutes() {
				for _, gid := range apiKey.CandidateGroupIDs() {
					boundID, lookupErr := h.gatewayService.ResolveGrokMediaVideoRequestAccount(c.Request.Context(), &gid, requestID, subject.UserID, apiKey.ID)
					if lookupErr != nil || boundID <= 0 {
						continue
					}
					routed, routeErr := h.gatewayService.ResolveAPIKeyRouteGroup(c.Request.Context(), apiKey, gid)
					if routeErr != nil {
						continue
					}
					apiKey = routed
					boundLookupAccountID = boundID
					err = nil
					c.Request = c.Request.WithContext(service.ContextWithAPIKeyRoute(c.Request.Context(), apiKey))
					break
				}
			}
		}
		if err != nil || boundLookupAccountID <= 0 {
			reqLog.Info("grok_media.video_lookup_owner_binding_missing", zap.Error(err))
			h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video request not found")
			return
		}
	}
	if boundLookupAccountID > 0 && apiKey.HasMultipleRoutes() {
		if bindErr := routeState.bind(c, h.gatewayService, h.billingCacheService, apiKey, apiKey, &subscription, nil, routingModel, body); bindErr != nil {
			h.errorResponse(c, http.StatusForbidden, "permission_error", "Video task group is no longer available")
			return
		}
	}
	// Status polls carry no model, so composite_model_routes cannot resolve their
	// target platform. Follow the account that owns the task instead: it is the
	// only upstream that can answer the poll, and the binding already records it.
	if endpoint == service.CompatibleVideoEndpointStatus && !compatibleVideoOnGrok &&
		apiKey.Group != nil && apiKey.Group.Platform == service.PlatformComposite &&
		h.gatewayService.GrokMediaVideoRequestPlatform(c.Request.Context(), boundLookupAccountID) == service.PlatformGrok {
		platform = service.PlatformGrok
		compatibleVideoOnGrok = true
	}
	// Grok 媒体（图片/视频生成与视频查询）按媒体倍率计费，不在 token 利润门
	// 范围内：显式豁免，防止 service 层防御性装门按文本 D 误过滤媒体请求，
	// 也防止已计费的在途视频任务因绑定账号被门排除而查询返回伪 404。
	requestCtx := service.WithOpenAIProfitControlSuppressed(c.Request.Context())
	if apiKey.Group != nil && apiKey.Group.Platform == service.PlatformComposite {
		requestCtx = service.WithResolvedTargetPlatform(service.WithoutCompositeRouteContext(requestCtx), platform)
	}
	c.Request = c.Request.WithContext(requestCtx)
	profitVetoCount := 0
	failedAccountIDs := make(map[int64]struct{})
	sameAccountRetryCount := make(map[int64]int)
	var lastFailoverErr *service.UpstreamFailoverError
	var oauth429FailoverState service.OpenAIOAuth429FailoverState
	mediaEligibilityRejected := false
	switchCount := 0
	videoCreateStartedAt := ""
	if isGrokVideoCreateEndpoint(endpoint) {
		videoCreateStartedAt = service.GrokVideoPendingCreatedAtNow()
	}
	maxAccountSwitches := h.maxAccountSwitches
	if maxAccountSwitches <= 0 {
		maxAccountSwitches = 3
	}
	routingStart := time.Now()
	requiredCapability := grokMediaRequiredCapability(endpoint)
	if compatibleVideoOnGrok {
		requiredCapability = service.OpenAIEndpointCapabilityGrokMediaGeneration
	}
	var accountReleaseFunc func()
	var inflightDone func()
	defer func() {
		if inflightDone != nil {
			inflightDone()
		}
	}()
	releaseAccount := func() {
		if accountReleaseFunc != nil {
			accountReleaseFunc()
			accountReleaseFunc = nil
		}
	}
	defer releaseAccount()

	for {
		releaseAccount()
		if failoverClientGone(c) {
			return
		}
		var selection *service.AccountSelectionResult
		var scheduleDecision service.OpenAIAccountScheduleDecision
		if boundLookupAccountID > 0 {
			selection, scheduleDecision, err = h.gatewayService.SelectMediaVideoRequestAccount(
				requestCtx, apiKey.GroupID, sessionHash, boundLookupAccountID, routingModel, platform,
			)
		} else {
			var routedKey *service.APIKey
			selection, scheduleDecision, routedKey, err = h.gatewayService.SelectAccountWithSchedulerForCapabilityAlongKeyRoutes(requestCtx, apiKey, "", sessionHash, routingModel, failedAccountIDs, service.OpenAIUpstreamTransportHTTPSSE, requiredCapability, false, false, false, platform)
			if err == nil {
				if bindErr := routeState.bind(c, h.gatewayService, h.billingCacheService, apiKey, routedKey, &subscription, nil, routingModel, body); bindErr != nil {
					releaseRejectedKeyRouteSelection(selection)
					c.AbortWithStatusJSON(403, gin.H{"error": gin.H{"message": bindErr.Error()}})
					return
				}
				apiKey = routedKey
				requestCtx = c.Request.Context()
			}
		}
		// Own an eagerly acquired slot before any rejection or eligibility probe.
		// Forwarding takes over the same once-only release after admission.
		if selection != nil && selection.Acquired {
			selection.ReleaseFunc = wrapReleaseOnDone(requestCtx, selection.ReleaseFunc)
			accountReleaseFunc = selection.ReleaseFunc
		}
		if err != nil {
			if failoverClientGone(c) {
				reqLog.Info("grok_media.account_select_aborted_client_disconnected", zap.Error(err))
				return
			}
			if boundLookupAccountID > 0 && errors.Is(err, service.ErrNoAvailableAccounts) {
				// The task binding exists, but sticky selection (PreserveStickyBinding:
				// true, DisableStickyEscape: true) refused the bound account this
				// instant — rate limited, paused, unschedulable, at concurrency, or
				// under a scheduling threshold. The task is done and already billed.
				// This branch used to answer 404 with no log at all: clients stopped
				// polling a finished task and nothing in the logs explained why.
				lookupLog.Warn("grok_media.video_lookup_no_available_account",
					zap.Int64("bound_account_id", boundLookupAccountID),
					// apiKey.GroupID is the group the selection was made in:
					// after a durable route hit it is that route, not the
					// inbound primary. exactly one group_id per record.
					zap.Int64("group_id", derefGroupID(apiKey.GroupID)),
					zap.Error(err),
				)
				c.Header("Retry-After", strconv.Itoa(videoLookupUnavailableRetryAfterSeconds))
				h.errorResponse(c, http.StatusServiceUnavailable, "service_unavailable", videoLookupAccountUnavailableMessage)
				return
			}
			reqLog.Warn("grok_media.account_select_failed",
				zap.Error(err),
				zap.Int("excluded_account_count", len(failedAccountIDs)),
			)
			if endpoint.IsGenerationRequest() && errors.Is(err, service.ErrNoAvailableAccounts) &&
				((len(failedAccountIDs) == 0 && !errors.Is(err, service.ErrChannelModelRestricted)) || (mediaEligibilityRejected && lastFailoverErr == nil)) {
				markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				h.errorResponse(c, http.StatusServiceUnavailable, noAccountCode, noAccountMessage)
				return
			}
			if len(failedAccountIDs) == 0 {
				cls := classifyNoAccountSelectionErrorFromGin(c, h.gatewayService, apiKey, routingModel, requestModel, platform, err)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
				return
			}
			if lastFailoverErr != nil {
				h.handleFailoverExhausted(c, lastFailoverErr, false)
			} else {
				h.errorResponse(c, http.StatusBadGateway, "api_error", "Upstream request failed")
			}
			return
		}
		if selection == nil || selection.Account == nil {
			if endpoint.IsGenerationRequest() {
				markOpsRoutingCapacityLimited(c)
				h.errorResponse(c, http.StatusServiceUnavailable, noAccountCode, noAccountMessage)
				return
			}
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, routingModel, requestModel, platform)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
			return
		}
		if failoverClientGone(c) {
			return
		}
		if boundLookupAccountID > 0 && selection.Account.ID != boundLookupAccountID {
			reqLog.Warn("grok_media.video_lookup_bound_account_unavailable",
				zap.Int64("bound_account_id", boundLookupAccountID),
				zap.Int64("selected_account_id", selection.Account.ID),
			)
			// The task exists; scheduling produced a different account than the
			// one owning it. Polling must be retried (or wait for the binding to
			// become schedulable again), not abandoned as a missing task.
			c.Header("Retry-After", strconv.Itoa(videoLookupUnavailableRetryAfterSeconds))
			h.errorResponse(c, http.StatusServiceUnavailable, "service_unavailable", videoLookupAccountUnavailableMessage)
			return
		}

		reqLog.Debug("grok_media.account_schedule_decision",
			zap.String("layer", scheduleDecision.Layer),
			zap.Bool("sticky_session_hit", scheduleDecision.StickySessionHit),
			zap.Int("candidate_count", scheduleDecision.CandidateCount),
			zap.Int("top_k", scheduleDecision.TopK),
			zap.Int64("latency_ms", scheduleDecision.LatencyMs),
			zap.Float64("load_skew", scheduleDecision.LoadSkew),
		)
		if boundLookupAccountID > 0 && scheduleDecision.Layer == service.OpenAIScheduleLayerTaskOwnerCredentialOnly {
			// The scheduler refused the task owner for new traffic, so this lookup
			// went straight to the owner's credential. The task is done and billed;
			// record that the poll was served by the bypass rather than absorbed by
			// the pool, so the next incident does not have to re-derive it.
			// lookupLog carries no group_id, so exactly one numeric group_id is
			// serialized per record.
			lookupLog.Info("grok_media.video_lookup_task_owner_bypass",
				zap.Int64("bound_account_id", boundLookupAccountID),
				zap.Int64("group_id", derefGroupID(apiKey.GroupID)),
				zap.String("layer", scheduleDecision.Layer),
			)
			// The forward path reads the token through getRequestCredential too.
			// Carry the same marker so the credential read that actually polls the
			// upstream is unlocked by the same decision, not re-vetoed by the
			// scheduling gate a second time.
			requestCtx = service.WithTaskOwnerCredentialOnly(requestCtx)
			c.Request = c.Request.WithContext(requestCtx)
		}

		account := selection.Account
		if endpoint.IsGenerationRequest() && (!endpoint.IsOpenAIAsyncVideo() || compatibleVideoOnGrok) {
			eligible, eligibilityReason, eligibilityErr := h.ensureGrokMediaAccountEligibility(requestCtx, account)
			if !eligible {
				releaseAccount()
				mediaEligibilityRejected = true
				failedAccountIDs[account.ID] = struct{}{}
				reqLog.Warn("grok_media.account_eligibility_rejected",
					zap.Int64("account_id", account.ID),
					zap.String("reason", eligibilityReason),
					zap.Bool("probe_failed", eligibilityErr != nil),
				)
				if switchCount >= maxAccountSwitches {
					markOpsRoutingCapacityLimited(c)
					h.errorResponse(c, http.StatusServiceUnavailable, "grok_media_no_eligible_account", "No eligible Grok media accounts")
					return
				}
				switchCount++
				continue
			}
		}
		if failoverClientGone(c) {
			return
		}
		// GC320 F03/F04: admit the request under the selected account's own billing
		// identity (account mapping → catalog unit override, the same rule
		// settlement applies in RecordUsage) before any in-flight reservation,
		// durable task or upstream call. Status/content lookups are unbilled.
		if endpoint.IsGenerationRequest() {
			billingModel, _ := h.gatewayService.OpenAIBillingIdentityForAccount(requestCtx, apiKey, account, routingModel)
			input := service.PriceCheckInput{Model: billingModel, MediaMeter: service.MediaMeterVideo}
			if endpoint == service.GrokMediaEndpointImagesGenerations || endpoint == service.GrokMediaEndpointImagesEdits {
				input.MediaMeter = service.MediaMeterImage
				input.SizeTier = requestInfo.SizeTier
				input.RequestCount = requestInfo.N
			} else {
				input.SizeTier = requestInfo.Resolution
			}
			if h.admitOpenAIPrice(c, apiKey, input, writeOpenAIPriceError) {
				releaseAccount()
				return
			}
			// 余额模式在途预留（与计费同口径估算；计费任务扣减余额缓存后才释放）。
			if inflightDone != nil {
				inflightDone()
				inflightDone = nil
			}
			estimate := grokMediaInflightEstimate(endpoint, billingModel, requestInfo, body)
			estimate.SelectedBillingModel = true
			done, inflightErr := reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, estimate)
			if inflightErr != nil {
				status, code, message, retryAfter := billingErrorDetails(inflightErr)
				if retryAfter > 0 {
					c.Header("Retry-After", strconv.Itoa(retryAfter))
				}
				h.errorResponse(c, status, code, message)
				return
			}
			inflightDone = done
			requestCtx = c.Request.Context()
		}
		if rejectSelectedAccountIfModerated(c, account.ID, selectionReleaseFunc(selection), h.openAISecurityAuditError) {
			return
		}
		sessionHash = ensureOpenAIPoolModeSessionHash(sessionHash, account)
		setOpsSelectedAccount(c, account.ID, account.Platform)

		admissionSessionHash := sessionHash
		if boundLookupAccountID > 0 {
			// Waiting must not replace the video ownership TTL with text sticky TTL.
			admissionSessionHash = ""
		}
		var slotResult openAISlotAcquireResult
		accountReleaseFunc, slotResult = h.acquireResponsesAccountSlot(c, apiKey.GroupID, admissionSessionHash, selection, false, &streamStarted, reqLog)
		if slotResult == openAISlotAcquireProfitVetoed {
			// 媒体路径已显式豁免利润门（suppress 标记），此分支仅防御性兜底，
			// 同样受否决上限约束。
			if !recordOpenAIProfitVeto(failedAccountIDs, account.ID, &profitVetoCount) {
				h.handleOpenAIProfitVetoExhausted(c, streamStarted, reqLog, profitVetoCount)
				return
			}
			continue
		}
		if slotResult != openAISlotAcquireOK {
			return
		}
		if !acceptAsyncImage(c) {
			return
		}

		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		forwardCtx := requestCtx
		// The durable worker polls the native Grok/Ark protocols. Compatible
		// tasks use their own status adapter and persisted pending/ledger key.
		if isGrokVideoCreateEndpoint(endpoint) && !endpoint.IsCompatibleVideo() && h.gatewayService.HasDurableVideoBilling() {
			provider := "grok"
			if endpoint.IsSeedance() {
				provider = "seedance"
			}
			createInfo, infoErr := service.VideoBillingCreateInfo(endpoint, body, contentType, account)
			if infoErr != nil {
				h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Invalid video request")
				return
			}
			pending := service.GrokVideoPendingBilling{Model: requestModel, BillingModel: createInfo.Model,
				UpstreamModel: account.GetMappedModel(createInfo.Model), VideoResolution: createInfo.Resolution,
				VideoDurationSeconds: createInfo.DurationSeconds, OriginalModel: clientRequestedModel(c, requestModel), CreatedAt: videoCreateStartedAt}
			if !createInfo.DurationSpecified {
				pending.VideoDurationSeconds = 0
			}
			durableVideoJob, err = h.gatewayService.BeginVideoBillingJob(requestCtx, &service.OpenAIRecordUsageInput{
				Result: &service.OpenAIForwardResult{Model: requestModel, BillingModel: pending.BillingModel, UpstreamModel: pending.UpstreamModel},
				APIKey: apiKey, User: apiKey.User, Account: account, Subscription: subscription, APIKeyService: h.apiKeyService,
				PricingAt: requestStart, QuotaPlatform: service.QuotaPlatform(requestCtx, apiKey),
				InboundEndpoint: GetInboundEndpoint(c), UpstreamEndpoint: GetUpstreamEndpoint(c, account.Platform),
				ChannelUsageFields: service.ChannelUsageFields{OriginalModel: pending.OriginalModel, ChannelMappedModel: requestModel},
			}, pending, provider)
			if err != nil {
				h.errorResponse(c, http.StatusServiceUnavailable, "billing_unavailable", "Video task storage or pricing unavailable")
				return
			}
			forwardCtx = service.ContextWithVideoBeforePublish(requestCtx, func(ctx context.Context, result *service.OpenAIForwardResult) error {
				return h.gatewayService.SubmitVideoBillingJob(ctx, durableVideoJob, result.ResponseID)
			})
		}
		forwardStart := time.Now()
		writerSizeBeforeForward := c.Writer.Size()
		result, err := func() (*service.OpenAIForwardResult, error) {
			defer releaseAccount()
			if endpoint.IsCompatibleVideo() {
				if compatibleVideoOnGrok {
					return h.gatewayService.ForwardCompatibleVideoAsGrokMedia(forwardCtx, c, account, endpoint, requestID, body, contentType)
				}
				return h.gatewayService.ForwardCompatibleVideo(requestCtx, c, account, endpoint, requestID, body)
			}
			if endpoint.IsSeedance() {
				return h.gatewayService.ForwardSeedance(forwardCtx, c, account, endpoint, requestID, body)
			}
			return h.gatewayService.ForwardGrokMedia(forwardCtx, c, account, endpoint, requestID, body, contentType)
		}()

		forwardDurationMs := time.Since(forwardStart).Milliseconds()
		upstreamLatencyMs, _ := getContextInt64(c, service.OpsUpstreamLatencyMsKey)
		responseLatencyMs := forwardDurationMs
		if upstreamLatencyMs > 0 && forwardDurationMs > upstreamLatencyMs {
			responseLatencyMs = forwardDurationMs - upstreamLatencyMs
		}
		service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, responseLatencyMs)

		if err != nil {
			var validationErr *service.GrokMediaInputValidationError
			if errors.As(err, &validationErr) {
				h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", validationErr.Error())
				return
			}
			var rejectedCreate *service.UpstreamFailoverError
			createDefinitelyRejected := errors.As(err, &rejectedCreate) && (rejectedCreate.IsCredentialFailure() || rejectedCreate.CreateRequestRejected)
			if isGrokVideoCreateEndpoint(endpoint) && createDefinitelyRejected {
				if rejectErr := h.gatewayService.RejectVideoBillingCreate(requestCtx, durableVideoJob); rejectErr != nil {
					h.errorResponse(c, http.StatusServiceUnavailable, "billing_unavailable", "Video create rejection could not be saved")
					return
				}
				durableVideoJob = nil
			}
			if isGrokVideoCreateEndpoint(endpoint) && !createDefinitelyRejected {
				if !service.IsResponseCommitted(c) && !c.Writer.Written() {
					h.errorResponse(c, http.StatusBadGateway, "video_create_failed", "Video create could not be accepted; the gateway will not resend it")
				}
				return
			}
			var failoverErr *service.UpstreamFailoverError
			if errors.As(err, &failoverErr) {
				if failoverClientGone(c) {
					reqLog.Info("grok_media.failover_aborted_client_disconnected",
						zap.Int64("account_id", account.ID),
						zap.Int("upstream_status", failoverErr.StatusCode),
					)
					return
				}
				if failoverErr.ShouldReportAccountScheduleFailure() {
					h.gatewayService.ReportOpenAIAccountScheduleResult(account, grokMediaScheduleModel(account, routingModel, nil), false, nil)
				}
				if c.Writer.Size() != writerSizeBeforeForward {
					h.handleFailoverExhausted(c, failoverErr, true)
					return
				}
				if !failoverErr.ShouldRetryNextAccount() {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				if endpoint.IsVideoLookupRequest() {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				if failoverErr.RetryableOnSameAccount {
					retryLimit := effectiveSameAccountRetryLimit(failoverErr, account)
					if sameAccountRetryAllowed(failoverErr, sameAccountRetryCount[account.ID], retryLimit) {
						sameAccountRetryCount[account.ID]++
						retryDelay := sameAccountRetryDelayFor(failoverErr, sameAccountRetryCount[account.ID])
						reqLog.Warn("grok_media.pool_mode_same_account_retry",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
							zap.Int("retry_limit", sameAccountRetryLogLimit(failoverErr, retryLimit)),
							zap.Int("retry_count", sameAccountRetryCount[account.ID]),
							zap.Duration("retry_delay", retryDelay),
							zap.Duration("retry_budget_remaining", sameAccountRetryBudgetRemaining(failoverErr)),
						)
						select {
						case <-requestCtx.Done():
							return
						case <-time.After(retryDelay):
						}
						continue
					}
				}
				h.gatewayService.RecordOpenAIAccountSwitch()
				failedAccountIDs[account.ID] = struct{}{}
				lastFailoverErr = failoverErr
				if switchCount >= maxAccountSwitches {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				switchCount++
				if h.gatewayService.ShouldStopOpenAIOAuth429Failover(account, failoverErr, switchCount, &oauth429FailoverState) {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				reqLog.Warn("grok_media.upstream_failover_switching",
					zap.Int64("account_id", account.ID),
					zap.Int("upstream_status", failoverErr.StatusCode),
					zap.Int("switch_count", switchCount),
					zap.Int("max_switches", maxAccountSwitches),
				)
				continue
			}
			h.gatewayService.ReportOpenAIAccountScheduleResult(account, grokMediaScheduleModel(account, routingModel, nil), false, nil)
			if !service.IsResponseCommitted(c) && c.Writer.Size() == writerSizeBeforeForward {
				h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream request failed")
			}
			reqLog.Warn("grok_media.forward_failed",
				zap.Int64("account_id", account.ID),
				zap.Error(err),
			)
			return
		}

		h.gatewayService.ReportOpenAIAccountScheduleResult(account, grokMediaScheduleModel(account, routingModel, result), true, nil)
		if durableVideoJob == nil && isGrokVideoCreateEndpoint(endpoint) && strings.TrimSpace(result.ResponseID) != "" {
			bindingErr := h.gatewayService.BindGrokMediaVideoRequestAccount(requestCtx, apiKey.GroupID, result.ResponseID, subject.UserID, apiKey.ID, account.ID)
			if bindingErr != nil {
				reqLog.Warn("grok_media.bind_video_request_account_failed", zap.Int64("account_id", account.ID), zap.String("request_id", result.ResponseID), zap.Error(bindingErr))
				h.errorResponse(c, http.StatusServiceUnavailable, "billing_state_unavailable", "Could not safely persist the async video owner binding")
				return
			}
			if compatibleVideoOnGrok {
				// The singular route addresses the task as compat-video:<id> while the
				// native billing claim and the plural /v1/videos/{id}[/content] routes
				// use the bare upstream id. Bind both so every entry point resolves the
				// same owner instead of one of them 404-ing.
				aliasKey := service.CompatibleVideoTaskKey(result.ResponseID)
				if aliasErr := h.gatewayService.BindGrokMediaVideoRequestAccount(requestCtx, apiKey.GroupID, aliasKey, subject.UserID, apiKey.ID, account.ID); aliasErr != nil {
					reqLog.Warn("grok_media.bind_video_request_account_alias_failed", zap.Int64("account_id", account.ID), zap.String("request_id", aliasKey), zap.Error(aliasErr))
					h.errorResponse(c, http.StatusServiceUnavailable, "billing_state_unavailable", "Could not safely persist the async video owner binding")
					return
				}
			}
			// Persist the create-time pricing snapshot before exposing the task ID.
			pending := service.GrokVideoPendingBilling{
				Model:                requestModel,
				BillingModel:         firstNonEmptyString(result.BillingModel, requestModel),
				UpstreamModel:        result.UpstreamModel,
				VideoResolution:      result.VideoResolution,
				VideoDurationSeconds: result.VideoDurationSeconds,
				OriginalModel:        clientRequestedModel(c, requestModel),
				MediaUsage:           result.MediaUsage,
				// Wall-clock start for usage duration_ms: create accepted → first done discovery.
				CreatedAt: videoCreateStartedAt,
			}
			if err := h.gatewayService.FreezeVideoCatalogQuote(requestCtx, apiKey, subject.UserID, &pending); err != nil {
				reqLog.Error("video_billing.catalog_quote_failed", zap.Error(err))
				h.errorResponse(c, http.StatusServiceUnavailable, "billing_unavailable", "Could not freeze the video unit price")
				return
			}
			pendingStoreErr := h.gatewayService.StoreGrokVideoPendingBilling(requestCtx, result.ResponseID, subject.UserID, apiKey.ID, pending)
			if pendingStoreErr != nil {
				reqLog.Warn("grok_media.store_video_pending_billing_failed_retrying",
					zap.Int64("account_id", account.ID),
					zap.String("request_id", result.ResponseID),
					zap.Error(pendingStoreErr),
				)
				if err2 := h.gatewayService.StoreGrokVideoPendingBilling(requestCtx, result.ResponseID, subject.UserID, apiKey.ID, pending); err2 != nil {
					reqLog.Error("grok_media.store_video_pending_billing_failed",
						zap.Int64("account_id", account.ID),
						zap.String("request_id", result.ResponseID),
						zap.Error(err2),
					)
					h.errorResponse(c, http.StatusServiceUnavailable, "billing_state_unavailable", "Could not safely persist the async video billing snapshot")
					return
				}
			}
		}
		// Every successful create must expose its response, including Grok relays
		// that return an immediate artifact without a task ID.
		h.gatewayService.CommitDeferredMediaCreateResponse(c, result)
		// Status poll OR content download can observe official done+video.url.
		// Both paths share the same claim key so the customer is charged once.
		if durableVideoJob != nil && endpoint.IsVideoLookupRequest() {
			settleCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 20*time.Second)
			if err := h.gatewayService.ObserveVideoBilling(settleCtx, durableVideoJob, result); err != nil {
				reqLog.Warn("video_billing.observation_deferred")
			}
			cancel()
		} else if endpoint == service.CompatibleVideoEndpointStatus && compatibleVideoOnGrok {
			// Grok-routed compatible video bills through the native observation
			// path: it is the only one that reads the grok status body, and it
			// claims under the bare upstream task id so the plural
			// /v1/videos/{id}/content observation shares one claim owner.
			taskID := service.CompatibleVideoNativeTaskID(requestID)
			if billResult := prepareGrokVideoCompletionBilling(requestCtx, h, reqLog, apiKey, subject, taskID, result); billResult != nil {
				recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, billResult, billResult.Model, body, taskID)
			}
		} else if endpoint == service.CompatibleVideoEndpointStatus {
			if billResult := prepareCompatibleVideoCompletionBilling(requestCtx, h, apiKey, subject, requestID, result); billResult != nil {
				recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, billResult, billResult.Model, body, requestID)
			}
		} else if endpoint == service.SeedanceEndpointStatus {
			if billResult := prepareSeedanceCompletionBilling(requestCtx, h, apiKey, subject, requestID, result); billResult != nil {
				recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, billResult, billResult.Model, body, requestID)
			}
		} else if endpoint == service.GrokMediaEndpointVideoStatus || endpoint == service.GrokMediaEndpointVideoContent {
			taskID := strings.TrimSpace(requestID)
			if billResult := prepareGrokVideoCompletionBilling(requestCtx, h, reqLog, apiKey, subject, taskID, result); billResult != nil {
				recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, billResult, billResult.Model, body, taskID)
			}
		} else if shouldRecordGrokMediaUsage(endpoint, requestModel, result) {
			recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, result, requestModel, body, requestID)
		}
		reqLog.Debug("grok_media.request_completed",
			zap.Int64("account_id", account.ID),
			zap.Int("switch_count", switchCount),
		)
		return
	}
}

func (h *OpenAIGatewayHandler) ensureGrokMediaAccountEligibility(ctx context.Context, account *service.Account) (bool, string, error) {
	if account == nil {
		return false, "missing_account", errors.New("grok media account is required")
	}
	eligible, reason := account.GrokMediaGenerationEligibility()
	if eligible || reason != "billing_unobserved" {
		return eligible, reason, nil
	}
	if h == nil || h.grokMediaEligibilityProber == nil {
		return false, "billing_probe_unavailable", errors.New("grok media eligibility probe is not configured")
	}
	return h.grokMediaEligibilityProber.ProbeMediaEligibility(ctx, account.ID)
}

// compositeCompatibleVideoGrokUpstreamModel decides whether a compatible-video
// request in a composite group must be served by the native Grok video upstream
// and, when it must, which upstream model it has to be sent as.
//
// Only an explicit composite_model_routes decision may move a request off the
// relay path. CompositeRouteResolver.Resolve falls back to the built-in
// model-name detector (grok-* → grok) and to account ownership when the group
// has no route for the model, and neither of those is the group's configured
// routing: a model without a grok route keeps the compatible-video relay
// behaviour exactly as it was.
func (h *OpenAIGatewayHandler) compositeCompatibleVideoGrokUpstreamModel(reqLog *zap.Logger, c *gin.Context, groupID int64, requestModel string) (string, bool) {
	if c == nil || c.Request == nil || groupID <= 0 {
		return "", false
	}
	ctx := c.Request.Context()
	model := strings.TrimSpace(requestModel)
	if publicModel, ok := service.RequestedPublicModelFromContext(ctx); ok && strings.TrimSpace(publicModel) != "" {
		model = strings.TrimSpace(publicModel)
	}
	// compositeTargetPlatformMiddleware already resolved this request, so reuse
	// its decision instead of resolving again — but check where it came from:
	// the middleware stores detector and account-ownership matches the same way.
	if platform, ok := service.ResolvedTargetPlatformFromContext(ctx); ok {
		if source, _ := service.CompositeRouteSourceFromContext(ctx); platform != service.PlatformGrok || source != service.CompositeRouteSourceExplicit {
			return "", false
		}
		if upstreamModel, ok := service.ResolvedUpstreamModelFromContext(ctx); ok {
			return upstreamModel, true
		}
		return model, true
	}
	if model == "" {
		return "", false
	}
	decision, err := h.compositeResolver.Resolve(ctx, groupID, model, service.CompositeRouteEndpointAny)
	if err != nil {
		if reqLog != nil {
			reqLog.Warn("grok_media.composite_route_resolve_failed", zap.String("model", model), zap.Error(err))
		}
		return "", false
	}
	if !decision.Matched || decision.Source != service.CompositeRouteSourceExplicit || decision.TargetPlatform != service.PlatformGrok {
		return "", false
	}
	if upstreamModel := strings.TrimSpace(decision.UpstreamModel); upstreamModel != "" {
		return upstreamModel, true
	}
	return model, true
}

func grokMediaRequiredCapability(endpoint service.GrokMediaEndpoint) service.OpenAIEndpointCapability {
	if endpoint.IsCompatibleVideo() {
		return service.OpenAIEndpointCapabilityCompatibleVideo
	}
	if endpoint.IsSeedance() {
		return service.OpenAIEndpointCapabilitySeedance
	}
	if endpoint.IsGenerationRequest() {
		return service.OpenAIEndpointCapabilityGrokMediaGeneration
	}
	return ""
}

func grokMediaScheduleModel(account *service.Account, routingModel string, result *service.OpenAIForwardResult) string {
	if result != nil && strings.TrimSpace(result.UpstreamModel) != "" {
		return result.UpstreamModel
	}
	if account == nil {
		return strings.TrimSpace(routingModel)
	}
	return account.GetMappedModel(routingModel)
}

func isGrokVideoCreateEndpoint(endpoint service.GrokMediaEndpoint) bool {
	switch endpoint {
	case service.CompatibleVideoEndpointCreate, service.SeedanceEndpointCreate, service.GrokMediaEndpointVideosGenerations,
		service.GrokMediaEndpointVideosEdits,
		service.GrokMediaEndpointVideosExtensions:
		return true
	default:
		return false
	}
}

// shouldRecordGrokMediaUsage gates usage writes for immediate (image) generation.
// Async video create never bills here — status polling does on official
// status=done with video.url (docs.x.ai Video Generation).
// Status/content polls, empty model, and failed generations with zero billable
// image units never bill via this helper.
func shouldRecordGrokMediaUsage(endpoint service.GrokMediaEndpoint, requestModel string, result *service.OpenAIForwardResult) bool {
	if result == nil {
		return false
	}
	if isGrokVideoCreateEndpoint(endpoint) || endpoint.IsVideoLookupRequest() {
		return false
	}
	if !endpoint.IsGenerationRequest() || strings.TrimSpace(requestModel) == "" {
		return false
	}
	return result.ImageCount > 0
}

// prepareGrokVideoCompletionBilling claims one-shot billing for official done+video.url
// observations (status poll or content download). Duration/model prefer status body;
// resolution uses create-time request (status response does not document resolution).
func prepareGrokVideoCompletionBilling(
	ctx context.Context,
	h *OpenAIGatewayHandler,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	taskRequestID string,
	statusResult *service.OpenAIForwardResult,
) *service.OpenAIForwardResult {
	if h == nil || h.gatewayService == nil || apiKey == nil || statusResult == nil {
		return nil
	}
	// Forward already set VideoCount only when status=done && video.url (official).
	if statusResult.VideoCount <= 0 {
		return nil
	}
	taskRequestID = strings.TrimSpace(firstNonEmptyString(taskRequestID, statusResult.ResponseID))
	if taskRequestID == "" {
		return nil
	}
	// Load create-time snapshot before claim so we can fail-closed without burning the claim
	// when Redis lost pending and status cannot price the job.
	pending, loadErr := h.gatewayService.LoadGrokVideoPendingBilling(ctx, taskRequestID, subject.UserID, apiKey.ID)
	if loadErr != nil {
		reqLog.Warn("grok_media.video_pending_billing_load_failed", zap.String("request_id", taskRequestID), zap.Error(loadErr))
	}
	if pending == nil {
		// Status omits resolution; without pending we would silently default to 480p and underbill.
		// Allow billing only when official status carries duration (still may default resolution).
		if statusResult.VideoDurationSeconds <= 0 {
			reqLog.Error("grok_media.video_billing_skipped_missing_pending",
				zap.String("request_id", taskRequestID),
				zap.String("reason", "no create-time snapshot and status has no video.duration"),
			)
			return nil
		}
		reqLog.Error("grok_media.video_billing_without_pending",
			zap.String("request_id", taskRequestID),
			zap.Int("status_duration_seconds", statusResult.VideoDurationSeconds),
			zap.String("note", "resolution falls back to default 480p; investigate pending store failures"),
		)
	}
	owner, err := h.gatewayService.ClaimGrokVideoBilling(ctx, taskRequestID, subject.UserID, apiKey.ID)
	if err != nil {
		reqLog.Warn("grok_media.video_billing_claim_failed", zap.String("request_id", taskRequestID), zap.Error(err))
		return nil
	}
	if owner == "" {
		reqLog.Debug("grok_media.video_billing_already_claimed", zap.String("request_id", taskRequestID))
		return nil
	}
	// Re-merge with pending: resolution is request-only; model/duration fill gaps.
	merged := *statusResult
	merged.BillingClaimOwner = owner
	if pending != nil {
		merged.FrozenVideoQuote = pending.CatalogQuote
		merged.MediaUsage = service.MergeMediaUsage(pending.MediaUsage, statusResult.MediaUsage)
		if strings.TrimSpace(merged.Model) == "" {
			merged.Model = firstNonEmptyString(pending.BillingModel, pending.Model, pending.OriginalModel)
		}
		if strings.TrimSpace(merged.BillingModel) == "" {
			merged.BillingModel = firstNonEmptyString(pending.BillingModel, pending.Model, merged.Model)
		}
		if strings.TrimSpace(merged.UpstreamModel) == "" {
			merged.UpstreamModel = pending.UpstreamModel
		}
		// Official status omits resolution — always prefer create request.
		if strings.TrimSpace(pending.VideoResolution) != "" {
			merged.VideoResolution = pending.VideoResolution
		}
		if merged.VideoDurationSeconds <= 0 {
			merged.VideoDurationSeconds = pending.VideoDurationSeconds
		}
		if strings.TrimSpace(merged.ResponseID) == "" {
			merged.ResponseID = taskRequestID
		}
	}
	if strings.TrimSpace(merged.Model) == "" {
		merged.Model = "grok-imagine-video"
	}
	if strings.TrimSpace(merged.BillingModel) == "" {
		merged.BillingModel = merged.Model
	}
	// Always force durable task id so usage_billing_dedup survives multi-poll +
	// context-local request ids (do not prefer empty-only fill).
	merged.RequestID = service.StableGrokVideoBillingRequestID(firstNonEmptyString(merged.ResponseID, taskRequestID))
	merged.ResponseID = firstNonEmptyString(merged.ResponseID, taskRequestID)
	merged.BillingClaimOwner = owner
	merged.VideoCount = 1
	// Pure video: do not keep legacy ImageCount (avoids image-path heuristics).
	merged.ImageCount = 0
	// Official default resolution is 480p when the create request omitted it.
	merged.VideoResolution = service.NormalizeVideoBillingResolutionOrDefault(merged.VideoResolution)
	// Billed duration follows what the upstream actually produced; the create
	// request only fills the gap when the status body omits duration (relay
	// upstreams such as 91topgo never report video.duration).
	merged.VideoDurationSeconds = service.NormalizeVideoBillingDurationSecondsOrDefault(merged.VideoDurationSeconds)
	// E2E latency for async video: create accept → this discovery of done+url.
	// Bill on discovery (status/content), not after further client polls; duration
	// must not be only the single discovery hop (~hundreds of ms).
	if pending != nil {
		if e2e := service.GrokVideoE2EDuration(pending.CreatedAt, time.Now()); e2e > 0 {
			merged.Duration = e2e
		}
	}
	return &merged
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func recordGrokMediaUsage(
	c *gin.Context,
	h *OpenAIGatewayHandler,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	subscription *service.UserSubscription,
	account *service.Account,
	result *service.OpenAIForwardResult,
	requestModel string,
	body []byte,
	requestID string,
) {
	userAgent := c.GetHeader("User-Agent")
	clientIP := ip.GetClientIP(c)
	sessionID := service.ExtractClientSessionID(c)
	payloadForHash := body
	if len(payloadForHash) == 0 && strings.TrimSpace(requestID) != "" {
		payloadForHash = []byte(requestID)
	}
	inboundEndpoint := GetInboundEndpoint(c)
	upstreamEndpoint := GetUpstreamEndpoint(c, account.Platform)
	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	// OriginalModel 记录客户端请求的模型：composite 分组下 body 已被改写为具体模型，
	// 公开别名需从 context 取回，与其他端点的用量归因口径一致（计费不受影响：
	// BillingModelSource 为空不会触发来源覆盖）。
	channelUsageFields := service.ChannelUsageFields{
		OriginalModel:      clientRequestedModel(c, requestModel),
		ChannelMappedModel: requestModel,
	}
	// Async video: force durable task request id and release claim if billing fails.
	videoTaskID := ""
	if result != nil && (result.VideoCount > 0 || strings.HasPrefix(result.ResponseID, "seedance:") || strings.HasPrefix(result.ResponseID, "compat-video:")) {
		videoTaskID = strings.TrimSpace(firstNonEmptyString(requestID, result.ResponseID))
		if stable := service.StableGrokVideoBillingRequestID(firstNonEmptyString(result.ResponseID, requestID)); stable != "" {
			result.RequestID = stable
		}
		// Prefer task id hash for payload fingerprint stability across status/content.
		if len(body) == 0 && videoTaskID != "" {
			payloadForHash = []byte(videoTaskID)
		}
	}
	requestPayloadHash := service.HashUsageRequestPayload(payloadForHash)
	// This path only submits generated images and claimed video completions.
	// Seedance bills completion tokens with VideoCount == 0, so the generic
	// media-count check would silently drop a claimed task on queue overflow.
	h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
		if err := h.gatewayService.RecordUsage(ctx, &service.OpenAIRecordUsageInput{
			Result:             result,
			APIKey:             apiKey,
			User:               apiKey.User,
			Account:            account,
			Subscription:       subscription,
			InboundEndpoint:    inboundEndpoint,
			UpstreamEndpoint:   upstreamEndpoint,
			UserAgent:          userAgent,
			IPAddress:          clientIP,
			RequestPayloadHash: requestPayloadHash,
			APIKeyService:      h.apiKeyService,
			QuotaPlatform:      quotaPlatform,
			SessionID:          sessionID,
			ChannelUsageFields: channelUsageFields,
		}); err != nil {
			if videoTaskID != "" && result != nil && strings.TrimSpace(result.BillingClaimOwner) != "" {
				// A detached billing write can outlive the worker's deadline.
				// Give claim cleanup its own short, bounded retry window.
				releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				defer cancel()
				if releaseErr := h.gatewayService.ReleaseGrokVideoBilling(releaseCtx, videoTaskID, subject.UserID, apiKey.ID, result.BillingClaimOwner); releaseErr != nil {
					reqLog.Warn("grok_media.video_billing_claim_release_failed",
						zap.String("request_id", videoTaskID),
						zap.Error(releaseErr),
					)
				}
			}
			logger.L().With(zap.String("component", "handler.openai_gateway.grok_media"), zap.Int64("user_id", subject.UserID), zap.Int64("api_key_id", apiKey.ID), zap.Any("group_id", apiKey.GroupID), zap.String("model", requestModel), zap.Int64("account_id", account.ID)).Error("grok_media.record_usage_failed", zap.Error(err))
			reqLog.Debug("grok_media.record_usage_failed", zap.Error(err))
		}
	})
}
