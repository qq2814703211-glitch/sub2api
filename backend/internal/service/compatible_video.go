package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	CompatibleVideoEndpointCreate           GrokMediaEndpoint        = "compatible_video_create"
	CompatibleVideoEndpointStatus           GrokMediaEndpoint        = "compatible_video_status"
	OpenAIEndpointCapabilityCompatibleVideo OpenAIEndpointCapability = "video_generations"

	// compatibleVideoTaskKeyPrefix namespaces the singular protocol's task ids so
	// an OpenAI relay task can never collide with a native Grok task in the shared
	// owner-binding / pending-billing cache.
	compatibleVideoTaskKeyPrefix = "compat-video:"

	// compatibleVideoReferenceImagesField is the singular protocol's reference
	// image array. The native Grok video endpoint takes a single image
	// reference, so the first usable entry becomes image_url.
	compatibleVideoReferenceImagesField = "referenceImages"
)

func (e GrokMediaEndpoint) IsCompatibleVideo() bool {
	return e == CompatibleVideoEndpointCreate || e == CompatibleVideoEndpointStatus
}
func (e GrokMediaEndpoint) IsOpenAIAsyncVideo() bool { return e.IsSeedance() || e.IsCompatibleVideo() }
func CompatibleVideoTaskKey(id string) string {
	return compatibleVideoTaskKeyPrefix + strings.TrimSpace(id)
}

// CompatibleVideoNativeTaskID returns the upstream task id behind a compatible
// video task key. Grok-routed tasks are stored and claimed under the bare
// upstream id, which is also what the plural /v1/videos/{id}[/content] routes
// address, so both observation paths share one billing claim.
func CompatibleVideoNativeTaskID(taskID string) string {
	return strings.TrimPrefix(strings.TrimSpace(taskID), compatibleVideoTaskKeyPrefix)
}

// compatibleVideoGrokMediaEndpoint maps the documented singular compatible-video
// protocol onto the native xAI video endpoints. Anything else returns "" so the
// caller fails loudly instead of guessing a vendor URL.
func compatibleVideoGrokMediaEndpoint(endpoint GrokMediaEndpoint) GrokMediaEndpoint {
	switch endpoint {
	case CompatibleVideoEndpointCreate:
		return GrokMediaEndpointVideosGenerations
	case CompatibleVideoEndpointStatus:
		return GrokMediaEndpointVideoStatus
	default:
		return ""
	}
}

// promoteCompatibleVideoReferenceImage folds referenceImages[0] into the single
// image_url field the native Grok video endpoint accepts, then drops the
// protocol-specific array. An explicit image or image_url always wins: nothing
// is rewritten when the request already carries one, but the array is dropped
// anyway — the native endpoint does not document that field, and forwarding an
// unknown one beside the image that was actually chosen buys no compatibility.
// The promoted body keeps flowing through normalizeGrokMediaForwardBody, i.e.
// through canonicalizeGrokMediaImageURLFields / flattenGrokMediaVideoImageFields.
func promoteCompatibleVideoReferenceImage(body []byte) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	for _, field := range []string{"image", "image_url"} {
		if extractGrokMediaImageURL(gjson.GetBytes(body, field)) != "" {
			return dropCompatibleVideoReferenceImages(body)
		}
	}
	references := gjson.GetBytes(body, compatibleVideoReferenceImagesField)
	if !references.IsArray() {
		return body
	}
	for _, item := range references.Array() {
		imageURL := extractGrokMediaImageURL(item)
		if imageURL == "" {
			continue
		}
		promoted, err := sjson.SetBytes(body, "image_url", imageURL)
		if err != nil {
			return body
		}
		return dropCompatibleVideoReferenceImages(promoted)
	}
	return body
}

// dropCompatibleVideoReferenceImages removes the singular protocol's reference
// image array when the body carries it. Only the grok-routed path calls this:
// on the relay path referenceImages is a protocol field the upstream expects.
func dropCompatibleVideoReferenceImages(body []byte) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) || !gjson.GetBytes(body, compatibleVideoReferenceImagesField).Exists() {
		return body
	}
	dropped, err := sjson.DeleteBytes(body, compatibleVideoReferenceImagesField)
	if err != nil {
		return body
	}
	return dropped
}

// RewriteCompatibleVideoRequestModel replaces the request model with the
// upstream model a composite route resolved (public my-video → upstream
// grok-imagine-video). The relay branch must forward the client's public model
// untouched, so only the grok-routed path calls this. The body is returned
// unchanged when it cannot be rewritten.
func RewriteCompatibleVideoRequestModel(body []byte, upstreamModel string) []byte {
	upstreamModel = strings.TrimSpace(upstreamModel)
	if upstreamModel == "" || len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	if strings.TrimSpace(gjson.GetBytes(body, "model").String()) == upstreamModel {
		return body
	}
	rewritten, err := sjson.SetBytes(body, "model", upstreamModel)
	if err != nil {
		return body
	}
	return rewritten
}

// ForwardCompatibleVideoAsGrokMedia serves the singular compatible-video protocol
// from the native Grok video upstream, for composite groups whose
// composite_model_routes resolve the requested model to grok.
//
// It only translates the profile envelope — endpoint, task-id namespace and the
// reference-image field — and then hands the request to ForwardGrokMedia, so
// forwarding, error handling and billing observation stay on the native path.
// The bare upstream task id is kept as result.ResponseID: the native billing
// claim and the plural /v1/videos/{id}/content route must share one claim key.
func (s *OpenAIGatewayService) ForwardCompatibleVideoAsGrokMedia(ctx context.Context, c *gin.Context, account *Account, endpoint GrokMediaEndpoint, taskID string, body []byte, contentType string) (*OpenAIForwardResult, error) {
	native := compatibleVideoGrokMediaEndpoint(endpoint)
	if native == "" {
		return nil, fmt.Errorf("compatible video endpoint %q has no grok media equivalent", string(endpoint))
	}
	nativeTaskID := ""
	if endpoint == CompatibleVideoEndpointStatus {
		// The singular route addresses the task as compat-video:<id>; the upstream
		// video URL needs the bare id or every status poll 404s.
		nativeTaskID = CompatibleVideoNativeTaskID(taskID)
		if err := validateUpstreamPathSegment("video task ID", nativeTaskID); err != nil || nativeTaskID == "" {
			return nil, fmt.Errorf("invalid video task ID")
		}
		// The native status write happens inside ForwardGrokMedia, so the
		// envelope adapter has to travel on the context to land before the body
		// is published. Only this singular path installs one.
		ctx = ContextWithCompatibleVideoResponseAdapter(ctx, adaptCompatibleVideoStatusResponse)
	}
	if endpoint == CompatibleVideoEndpointCreate {
		body = promoteCompatibleVideoReferenceImage(body)
		ctx = ContextWithCompatibleVideoResponseAdapter(ctx, adaptCompatibleVideoCreateResponse)
	}
	return s.ForwardGrokMedia(ctx, c, account, native, nativeTaskID, body, contentType)
}

// compatibleVideoResponseAdapter rewrites the native Grok envelope into the one
// the singular compatible-video protocol documents, so the same public endpoint
// answers with the same shape whichever upstream served it.
type compatibleVideoResponseAdapter func(body []byte) []byte

type compatibleVideoResponseAdapterKey struct{}

// ContextWithCompatibleVideoResponseAdapter installs the envelope adapter for the
// current request. The plural /v1/videos* routes, the relay compatible-video
// branch and the native Grok endpoints never install one, so their responses
// keep passing through untouched.
func ContextWithCompatibleVideoResponseAdapter(ctx context.Context, adapter compatibleVideoResponseAdapter) context.Context {
	if ctx == nil || adapter == nil {
		return ctx
	}
	return context.WithValue(ctx, compatibleVideoResponseAdapterKey{}, adapter)
}

// applyCompatibleVideoResponseAdapter adapts an upstream body right before it is
// published. Upstream failures return earlier, so 4xx/5xx stay verbatim.
func applyCompatibleVideoResponseAdapter(ctx context.Context, body []byte) []byte {
	if ctx == nil || len(body) == 0 {
		return body
	}
	adapter, ok := ctx.Value(compatibleVideoResponseAdapterKey{}).(compatibleVideoResponseAdapter)
	if !ok || adapter == nil {
		return body
	}
	return adapter(body)
}

// adaptCompatibleVideoCreateResponse gives the native Grok create envelope the
// task id field the compatible-video protocol documents: xAI answers with
// request_id only, and clients of the singular endpoint read id. request_id is
// kept for diagnostics, and an id the upstream already sent is never
// overwritten. The value is the id the gateway itself bound the task and the
// billing snapshot to, so a later poll of the returned id resolves to it.
func adaptCompatibleVideoCreateResponse(body []byte) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return body
	}
	if strings.TrimSpace(gjson.GetBytes(body, "id").String()) != "" {
		return body
	}
	taskID := extractGrokMediaVideoRequestID(body)
	if taskID == "" {
		return body
	}
	adapted, err := sjson.SetBytes(body, "id", taskID)
	if err != nil {
		return body
	}
	return adapted
}

// compatibleVideoStatusWords projects the native Grok status vocabulary onto the
// one the singular endpoint's clients already handle. Values in: xAI's official
// enum pending | done | expired | failed (docs.x.ai, model-capabilities/video/
// generation) plus completed / succeeded observed from relay upstreams on this
// same endpoint (see IsGrokVideoStatusBillable and ForwardCompatibleVideo's
// native-task branch). Values out: the compatible-video protocol's words
// queued | pending | processing | completed | failed. Anything not listed here
// is passed through unchanged rather than guessed.
var compatibleVideoStatusWords = map[string]string{
	"done":      "completed",
	"succeeded": "completed",
	"expired":   "failed",
	"failed":    "failed",
}

// adaptCompatibleVideoStatusResponse projects a native Grok status envelope onto
// the compatible-video shape: the status word is normalized and the finished
// artifact is mirrored into data[0].url, which is where the protocol's clients
// read it. video stays in place, an existing data field is never overwritten,
// and video.url is already the gateway's own /v1/videos/{id}/content URL by the
// time this runs.
func adaptCompatibleVideoStatusResponse(body []byte) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return body
	}
	adapted := body
	if status := strings.TrimSpace(gjson.GetBytes(adapted, "status").String()); status != "" {
		if mapped, ok := compatibleVideoStatusWords[strings.ToLower(status)]; ok && mapped != status {
			if rewritten, err := sjson.SetBytes(adapted, "status", mapped); err == nil {
				adapted = rewritten
			}
		}
	}
	if !gjson.GetBytes(adapted, "data").Exists() {
		// grokVideoStatusURL keeps the documented lookup order: official
		// video.url first, then the top-level shapes relay upstreams use.
		if videoURL := grokVideoStatusURL(adapted); videoURL != "" {
			if withData, err := sjson.SetBytes(adapted, "data", []map[string]string{{"url": videoURL}}); err == nil {
				adapted = withData
			}
		}
	}
	return adapted
}

// CompatibleVideo uses the documented singular /video/generations protocol
// (WhatsTokenAI doc0007), not the xAI plural /videos API or a guessed vendor URL.
func (s *OpenAIGatewayService) ForwardCompatibleVideo(ctx context.Context, c *gin.Context, account *Account, endpoint GrokMediaEndpoint, taskID string, body []byte) (*OpenAIForwardResult, error) {
	if !endpoint.IsCompatibleVideo() || !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCompatibleVideo) {
		return nil, fmt.Errorf("compatible video requires an OpenAI API-key account with a custom base URL")
	}
	base, err := s.validateUpstreamBaseURL(account.GetCredential("base_url"))
	if err != nil {
		return nil, err
	}
	target := buildOpenAIEndpointURL(base, "/v1/video/generations")
	method := http.MethodGet
	model, upstreamModel := "", ""
	if endpoint == CompatibleVideoEndpointCreate {
		if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() || gjson.GetBytes(body, "model").Type != gjson.String {
			return nil, fmt.Errorf("video request requires a JSON object with model")
		}
		model = strings.TrimSpace(gjson.GetBytes(body, "model").String())
		if model == "" {
			return nil, fmt.Errorf("model is required")
		}
		upstreamModel = account.GetMappedModel(model)
		body, err = sjson.SetBytes(body, "model", upstreamModel)
		if err != nil {
			return nil, err
		}
		method = http.MethodPost
	} else {
		id := strings.TrimPrefix(taskID, "compat-video:")
		if err = validateUpstreamPathSegment("video task ID", id); err != nil || id == "" {
			return nil, fmt.Errorf("invalid video task ID")
		}
		target += "/" + id
	}
	token := strings.TrimSpace(account.GetCredential("api_key"))
	if token == "" {
		return nil, fmt.Errorf("video account missing api_key")
	}
	upstreamCtx, release := detachUpstreamContext(ctx)
	defer release()
	started := time.Now()
	req, err := http.NewRequestWithContext(upstreamCtx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	proxy := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxy = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxy, account.ID, account.Concurrency)
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(started).Milliseconds())
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		writeGrokMediaResponse(c, resp, responseBody, s.responseHeaderFilter)
		return nil, fmt.Errorf("video upstream status %d", resp.StatusCode)
	}
	result := &OpenAIForwardResult{Model: model, BillingModel: model, UpstreamModel: upstreamModel, Duration: time.Since(started), ResponseHeaders: resp.Header.Clone()}
	if endpoint == CompatibleVideoEndpointCreate {
		id := firstNonEmpty(gjson.GetBytes(responseBody, "id").String(), gjson.GetBytes(responseBody, "task_id").String())
		if id == "" || mediaResponseHasError(gjson.ParseBytes(responseBody)) {
			writeGrokMediaResponse(c, resp, responseBody, s.responseHeaderFilter)
			return nil, fmt.Errorf("video create response missing successful task ID")
		}
		result.ResponseID = CompatibleVideoTaskKey(id)
		result.MediaUsage = MergeMediaUsage(ExtractMediaRequestUsage(body), extractMediaReferenceResponse(gjson.ParseBytes(responseBody)))
		result.DeferredHTTPStatus = resp.StatusCode
		result.DeferredHTTPBody = append([]byte(nil), responseBody...)
		result.DeferredHTTPHeaders = resp.Header.Clone()
	} else {
		result.ResponseID = taskID
		root := gjson.ParseBytes(responseBody)
		envelope := root
		nativeTask := !root.Get("status").Exists() && root.Get("task").IsObject()
		if nativeTask {
			envelope = root.Get("task")
		}
		result.UpstreamTerminalEvent = envelope.Get("status").String()
		result.MediaUsage = &MediaUsage{}
		if (result.UpstreamTerminalEvent == "completed" || (nativeTask && result.UpstreamTerminalEvent == "succeeded")) && !mediaResponseHasError(root) && !mediaResponseHasError(envelope) {
			var outputSeconds float64
			measuredOutputs := 0
			for _, item := range envelope.Get("data").Array() {
				if strings.TrimSpace(item.Get("url").String()) != "" && !mediaResponseHasError(item) {
					result.MediaUsage.Count++
					if seconds := reportedVideoSeconds(extractMediaDimensions(item), 1); seconds != nil {
						outputSeconds += *seconds
						measuredOutputs++
					}
				}
			}
			if result.MediaUsage.Count == 0 && nativeTask && strings.TrimSpace(envelope.Get("content.url").String()) != "" {
				result.MediaUsage.Count = 1
			}
			if result.MediaUsage.Count > 0 {
				result.UpstreamTerminalEvent = "completed"
				count := result.MediaUsage.Count
				result.MediaUsage = extractMediaDimensions(envelope)
				result.MediaUsage = MergeMediaUsage(result.MediaUsage, extractCompatibleVideoResponseUsage(responseBody))
				result.MediaUsage.Count = count
				switch {
				case result.MediaUsage.TotalDurationSeconds != nil:
					result.ProviderBillableSeconds = mediaCopyPtr(result.MediaUsage.TotalDurationSeconds)
				case measuredOutputs == count:
					result.ProviderBillableSeconds = &outputSeconds
				case measuredOutputs == 0:
					result.ProviderBillableSeconds = reportedVideoSeconds(result.MediaUsage, count)
				}
				result.Usage.OutputTokens = max(0, int(envelope.Get("usage.completion_tokens").Int()))
				result.UpstreamModel = envelope.Get("model").String()
				result.VideoCount = count
			}
		}
	}
	// The handler commits creates after storing their billing snapshot.
	if endpoint != CompatibleVideoEndpointCreate {
		writeGrokMediaResponse(c, resp, responseBody, s.responseHeaderFilter)
	}
	return result, nil
}
