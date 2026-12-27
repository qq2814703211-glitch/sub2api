package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// 生图协议本名（发现字段 image_protocols / preferred_image_protocol 的取值）。
const (
	ImageProtocolOpenAI = "openai"
	ImageProtocolGrok   = "grok"
	ImageProtocolGemini = "gemini"
)

// 发现契约里 X-Image-Protocol 提示可用的取值（仅 Images 同路径的两族；Gemini 以原生路径决定）。
const ImageProtocolHintHeader = "X-Image-Protocol"

// CompositeImageProtocol 描述一个公开模型在本复合组「生图发现请求」里的协议可用性。
//
//   - Known=false：没有任何识别依据（未知别名、未配置元数据）。调用方不得把它
//     编码成「无权」（空数组只表示已证实不可用），应省略字段交给用户手选。
//   - Known=true 且 Protocols 为空：已证实该 Key/端点都不可用（例如组级生图开关
//     关闭、或模型是生图模型但本组没有任何合法路径）。
//   - Preferred 为空而 Protocols 非空：多候选歧义，交给用户手选。
type CompositeImageProtocol struct {
	Protocols []string
	Preferred string
	Known     bool
}

// ImageProtocolOptions 承载入口级权限开关，与请求期门禁同源取值。
type ImageProtocolOptions struct {
	// ImagesAllowed 控制 /v1/images/*（openai、grok）是否被该 Key 的分组允许。
	ImagesAllowed bool
	// GeminiAllowed 控制 /v1beta 原生入口（gemini）是否被该 Key 的分组允许。
	GeminiAllowed bool
}

// ImageProtocolOptionsForGroup 取与本请求同源的门禁开关：OpenAI Images 入口在
// 多路由 Key 上绕过分组开关（见 openai_images.go 的 GroupAllowsImageGeneration
// 判定），Gemini v1beta 入口不绕过。发现层与提示校验共用本函数，避免两处口径漂移。
func ImageProtocolOptionsForGroup(group *Group, apiKey *APIKey) ImageProtocolOptions {
	groupAllows := GroupAllowsImageGeneration(group)
	return ImageProtocolOptions{
		ImagesAllowed: groupAllows || (apiKey != nil && apiKey.HasMultipleRoutes()),
		GeminiAllowed: groupAllows,
	}
}

var imageProtocolCanonicalOrder = []string{ImageProtocolOpenAI, ImageProtocolGrok, ImageProtocolGemini}

func imageProtocolForPlatform(platform string) (string, bool) {
	switch strings.TrimSpace(platform) {
	case PlatformOpenAI:
		return ImageProtocolOpenAI, true
	case PlatformGrok:
		return ImageProtocolGrok, true
	case PlatformGemini, PlatformAntigravity:
		return ImageProtocolGemini, true
	}
	return "", false
}

func imageProtocolPlatform(protocol string) (string, bool) {
	switch strings.TrimSpace(protocol) {
	case ImageProtocolOpenAI:
		return PlatformOpenAI, true
	case ImageProtocolGrok:
		return PlatformGrok, true
	case ImageProtocolGemini:
		return PlatformGemini, true
	}
	return "", false
}

// ImageProtocolPlatform 把协议本名映射为承载平台（导出供入口校验复用）。
func ImageProtocolPlatform(protocol string) (string, bool) {
	return imageProtocolPlatform(protocol)
}

func imageProtocolEndpoint(protocol string) string {
	if protocol == ImageProtocolGemini {
		return CompositeRouteEndpointGemini
	}
	return CompositeRouteEndpointImages
}

// imageProtocolCapable 判断某协议在该模型（或路由/账号改写后的上游模型）上是否真的能发出生图请求。
func imageProtocolCapable(protocol, model string) bool {
	switch protocol {
	case ImageProtocolOpenAI:
		return isOpenAIImageGenerationModel(model) || isGeminiCompatibleImageModel(model) || isSeedreamCompatibleImageModel(model)
	case ImageProtocolGrok:
		return isGrokImageGenerationModel(model)
	case ImageProtocolGemini:
		// Gemini 走原生 /v1beta/models/{model}:generateContent，不经过
		// isGeminiCompatibleImageModel 的 /v1/images 校验；nano-banana 家族在本族里
		// 用独立判定，避免为发现能力去放宽 Images 入口的准入谓词。
		return isGeminiCompatibleImageModel(model) || isNanoBananaImageModel(model)
	}
	return false
}

// isNanoBananaImageModel 识别 Gemini 原生生图别名家族（nano-banana 系列）。
func isNanoBananaImageModel(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	normalized = strings.TrimPrefix(normalized, "models/")
	return normalized == "gemini-nano-banana" || strings.HasPrefix(normalized, "gemini-nano-banana-")
}

// imageProtocolFamily 仅按模型本名的已知族判定「原生协议」，不读任何账号配置。
func imageProtocolFamily(model string) (string, bool) {
	platform, ok := DetectModelPlatform(model)
	if !ok {
		return "", false
	}
	return imageProtocolForPlatform(platform)
}

// imageProtocolClaim 是某个账号平台对公开模型的声明（含其改写后的上游模型名）。
type imageProtocolClaim struct {
	platform   string
	upstream   string
	isExplicit bool
}

// accountImageClaims 用同一份账号快照计算某公开模型在组内的声明，复用
// CompositeAccountClaimStrength 与 ResolveMappedModel，不触发任何 SQL。
// 返回强声明平台优先；完全无强声明时回退通配声明（与 ownership 分层同源）。
func accountImageClaims(accounts []Account, model string) map[string]string {
	explicit := make(map[string]string)
	wildcard := make(map[string]string)
	for i := range accounts {
		account := &accounts[i]
		platform := strings.TrimSpace(account.Platform)
		if !isConcreteRequestPlatform(platform) {
			continue
		}
		strength := CompositeAccountClaimStrength(account, model)
		if strength == CompositeClaimNone {
			continue
		}
		upstream := model
		if mapped, matched := account.ResolveMappedModel(model); matched && strings.TrimSpace(mapped) != "" {
			upstream = strings.TrimSpace(mapped)
		}
		target := wildcard
		if strength == CompositeClaimExplicit {
			target = explicit
		}
		if _, exists := target[platform]; !exists {
			target[platform] = upstream
		}
	}
	if len(explicit) > 0 {
		return explicit
	}
	return wildcard
}

func compositeImageProtocolForModel(
	model string,
	routes []CompositeModelRoute,
	accounts []Account,
	opts ImageProtocolOptions,
) CompositeImageProtocol {
	model = strings.TrimSpace(model)
	if model == "" {
		return CompositeImageProtocol{}
	}
	return compositeImageProtocolForModelWithClaims(model, routes, accountImageClaims(accounts, model), opts)
}

func compositeImageProtocolForModelWithClaims(
	model string,
	routes []CompositeModelRoute,
	claims map[string]string,
	opts ImageProtocolOptions,
) CompositeImageProtocol {
	family, familyKnown := imageProtocolFamily(model)
	routeImages, matchedImages := matchCompositeRoute(routes, model, CompositeRouteEndpointImages)
	routeGemini, matchedGemini := matchCompositeRoute(routes, model, CompositeRouteEndpointGemini)

	offered := make(map[string]struct{})
	evidence := (familyKnown && imageProtocolCapable(family, model)) || matchedImages || matchedGemini
	for _, protocol := range imageProtocolCanonicalOrder {
		allowed := opts.ImagesAllowed
		if protocol == ImageProtocolGemini {
			allowed = opts.GeminiAllowed
		}
		if !allowed {
			continue
		}
		endpoint := imageProtocolEndpoint(protocol)
		var matched bool
		var route CompositeModelRoute
		if endpoint == CompositeRouteEndpointGemini {
			matched, route = matchedGemini, routeGemini
		} else {
			matched, route = matchedImages, routeImages
		}
		if matched {
			// 显式路由是该端点的权威结论：路由指向哪个平台就只可能给出那个族的协议，
			// 不回退账号声明（否则通配账号会覆盖显式路由）。
			target, ok := imageProtocolForPlatform(route.TargetPlatform)
			if !ok || target != protocol {
				continue
			}
			// /v1/images/* 只承载 openai 与 grok 两族。
			if endpoint == CompositeRouteEndpointImages && target == ImageProtocolGemini {
				continue
			}
			upstream := strings.TrimSpace(route.UpstreamModel)
			if upstream == "" {
				upstream = model
			}
			if !imageProtocolCapable(target, upstream) {
				continue
			}
			offered[protocol] = struct{}{}
			continue
		}
		// 无显式路由：回退账号声明（别名按账号改写后的上游模型判能力）。
		for platform, upstream := range claims {
			target, ok := imageProtocolForPlatform(platform)
			if !ok || target != protocol {
				continue
			}
			if !imageProtocolCapable(target, upstream) {
				continue
			}
			offered[protocol] = struct{}{}
		}
	}
	if len(offered) > 0 {
		evidence = true
	}
	if !evidence {
		// 纯未知别名/无元数据：不得编码成无权，交给调用方省略字段。
		return CompositeImageProtocol{}
	}

	protocols := make([]string, 0, len(offered))
	for _, protocol := range imageProtocolCanonicalOrder {
		if _, ok := offered[protocol]; ok {
			protocols = append(protocols, protocol)
		}
	}
	result := CompositeImageProtocol{Protocols: protocols, Known: true}
	if len(protocols) == 1 {
		result.Preferred = protocols[0]
	} else if len(protocols) > 1 {
		// 多候选：模型原生族在候选内时按原生族优先，否则留给用户手选。
		for _, protocol := range protocols {
			if familyKnown && protocol == family {
				result.Preferred = protocol
				break
			}
		}
	}
	return result
}

// isKnownImageGenerationModel 报告该模型是否属于任一已知生图族。Grok 媒体入口
// （handler/grok_media.go GrokImages）本身没有模型族谓词，任何模型都会被发往
// 上游；发现层用它界定「是生图模型」的边界，避免把文本/视频模型从名称猜成可用。
func isKnownImageGenerationModel(model string) bool {
	return isOpenAIImageGenerationModel(model) ||
		isGeminiCompatibleImageModel(model) ||
		isSeedreamCompatibleImageModel(model) ||
		isNanoBananaImageModel(model)
}

// concreteImageProtocolCapable 报告某具体平台分组的入口实际能否服务该模型，
// 与请求期入口谓词同源（发现与手选提示共用，避免「发现说可用、手选 400」）：
//   - openai：/v1/images 入口 validateCompatibleImagesModel 接受 gpt-image 生图族、
//     gemini 兼容族与 seedream 族（service/openai_images.go）。
//   - grok：GrokImages 入口无模型族谓词，只按「是否为已知生图模型」界定，文本/
//     视频模型不公布。
//   - gemini/antigravity：原生 /v1beta 只承载 gemini 兼容族与 nano-banana 族。
func concreteImageProtocolCapable(protocol, model string) bool {
	switch protocol {
	case ImageProtocolGrok:
		// GrokImages 入口没有模型族谓词（handler/grok_media.go 无 validate）：任何
		// 模型都会被发往 Grok 上游。这里用「已知生图族」界定边界，使发现与手选同源
		// 覆盖实测可 200 出网的 gpt-image-2，同时不把文本/视频模型猜成可用。
		return isKnownImageGenerationModel(model)
	default:
		return imageProtocolCapable(protocol, model)
	}
}

// ResolveConcreteImageProtocols 处理单一平台分组（openai/grok/gemini/antigravity）
// 的发现请求：协议由「本组平台入口实际能服务该模型」∩「本 Key 允许」决定，
// 不再要求模型名族恰好等于组平台（OpenAI 兼容入口本身就能服务 gemini 兼容族、
// seedream 族与 grok 族）。模型不属于本入口能服务的任何生图族时省略字段（没有
// 依据，不猜也不伪造无权）；已知生图模型但本 Key 的分组生图开关关闭时给 []
// （已证实不可用）。
func ResolveConcreteImageProtocols(platform string, models []string, opts ImageProtocolOptions) map[string]CompositeImageProtocol {
	out := make(map[string]CompositeImageProtocol, len(models))
	protocol, okPlatform := imageProtocolForPlatform(platform)
	if !okPlatform {
		return out
	}
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if _, done := out[model]; done {
			continue
		}
		if !concreteImageProtocolCapable(protocol, model) {
			continue
		}
		allowed := opts.ImagesAllowed
		if protocol == ImageProtocolGemini {
			allowed = opts.GeminiAllowed
		}
		info := CompositeImageProtocol{Known: true}
		if allowed {
			info.Protocols = []string{protocol}
			info.Preferred = protocol
		}
		out[model] = info
	}
	return out
}

// ResolveCompositeImageProtocols 是 A05 的批量入口：请求内一次性读取该组的路由与
// 账号候选（各一次），随后全部在内存里用 matchCompositeRoute / CompositeAccountClaimStrength
// 判定，不逐模型查库、不发起任何远程探测。读取失败返回错误，调用方不得伪造可用性。
func (s *GatewayService) ResolveCompositeImageProtocols(
	ctx context.Context,
	groupID int64,
	models []string,
	opts ImageProtocolOptions,
) (map[string]CompositeImageProtocol, error) {
	if s == nil || groupID <= 0 || len(models) == 0 {
		return map[string]CompositeImageProtocol{}, nil
	}
	routes, err := listCompositeRoutesForSnapshot(ctx, s.compositeResolver, groupID)
	if err != nil {
		return nil, err
	}
	accounts, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, &groupID, compositeOwnershipQueryPlatforms(), false)
	if err != nil {
		return nil, err
	}
	out := make(map[string]CompositeImageProtocol, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if _, done := out[model]; done {
			continue
		}
		out[model] = compositeImageProtocolForModel(model, routes, accounts, opts)
	}
	return out, nil
}

func listCompositeRoutesForSnapshot(ctx context.Context, resolver *CompositeRouteResolver, groupID int64) ([]CompositeModelRoute, error) {
	if resolver == nil || resolver.repo == nil || groupID <= 0 {
		return nil, nil
	}
	return resolver.repo.ListByGroup(ctx, groupID, false)
}

// ImageProtocolHintError 表示 X-Image-Protocol 提示不合法（未知取值、越权或与
// 该模型在此 Key 下的合法候选冲突）。调用方必须明确报错，不能静默忽略。
type ImageProtocolHintError struct {
	Protocol string
	Model    string
	Reason   string
}

func (e *ImageProtocolHintError) Error() string {
	return "image protocol hint rejected: " + e.Reason
}

// checkImageProtocolHintSyntax 做与候选无关的取值校验：空提示免检、模型必填、
// Gemini 只能走原生 /v1beta、取值必须是三族本名之一。
func checkImageProtocolHintSyntax(model, protocol string) error {
	if protocol == "" {
		return nil
	}
	if model == "" {
		return &ImageProtocolHintError{Protocol: protocol, Reason: "request model is required before an image protocol hint can be honoured"}
	}
	// Gemini 由原生 /v1beta 路径决定，不接受同名提示，避免把 Images 入口当成
	// 切到 Gemini 的旁路。
	if protocol == ImageProtocolGemini {
		return &ImageProtocolHintError{Protocol: protocol, Model: model, Reason: "gemini is selected by the native /v1beta path, not by X-Image-Protocol"}
	}
	if _, ok := imageProtocolPlatform(protocol); !ok {
		return &ImageProtocolHintError{Protocol: protocol, Model: model, Reason: fmt.Sprintf("unknown protocol %q", protocol)}
	}
	return nil
}

// checkImageProtocolHintCandidates 断言提示确实落在该模型本 Key 的合法候选内。
// 没有候选依据时不得把提示当成合法（未知元数据不等于授权）。
func checkImageProtocolHintCandidates(model, protocol string, candidates CompositeImageProtocol) error {
	if !candidates.Known {
		return &ImageProtocolHintError{Protocol: protocol, Model: model, Reason: fmt.Sprintf("model %q has no image protocol metadata for this key", model)}
	}
	for _, available := range candidates.Protocols {
		if available == protocol {
			return nil
		}
	}
	return &ImageProtocolHintError{
		Protocol: protocol,
		Model:    model,
		Reason:   fmt.Sprintf("model %q cannot be sent with %q for this key (available: %s)", model, protocol, strings.Join(candidates.Protocols, ", ")),
	}
}

// ValidateConcreteImageProtocolHint 校验单一平台分组（openai/grok）上的
// X-Image-Protocol 提示。具体分组没有多族歧义，本族提示只表示「客户端确认的
// 同一族」，不会改变路由、不会扩大权限；冲突/未知取值必须拒绝。
func ValidateConcreteImageProtocolHint(platform, model, protocol string, opts ImageProtocolOptions) error {
	model = strings.TrimSpace(model)
	protocol = strings.TrimSpace(protocol)
	if err := checkImageProtocolHintSyntax(model, protocol); err != nil || protocol == "" {
		return err
	}
	candidates := ResolveConcreteImageProtocols(platform, []string{model}, opts)[model]
	return checkImageProtocolHintCandidates(model, protocol, candidates)
}

// NarrowImageProtocolHint 校验客户端 X-Image-Protocol 提示：只能在本 Key 该模型
// 的合法候选内收窄，绝不扩大权限、不指定上游账号、不改写显式路由。
func (s *GatewayService) NarrowImageProtocolHint(
	ctx context.Context,
	groupID int64,
	platform string,
	apiKey *APIKey,
	model, protocol string,
	opts ImageProtocolOptions,
) error {
	model = strings.TrimSpace(model)
	protocol = strings.TrimSpace(protocol)
	if err := checkImageProtocolHintSyntax(model, protocol); err != nil || protocol == "" {
		return err
	}
	var candidates CompositeImageProtocol
	if platform == PlatformComposite {
		resolved, err := s.ResolveCompositeImageProtocols(ctx, groupID, []string{model}, opts)
		if err != nil {
			return fmt.Errorf("resolve image protocol candidates: %w", err)
		}
		candidates = resolved[model]
	} else {
		candidates = ResolveConcreteImageProtocols(platform, []string{model}, opts)[model]
	}
	return checkImageProtocolHintCandidates(model, protocol, candidates)
}

// sortedImageProtocols 供测试与日志稳定输出使用。
func sortedImageProtocols(protocols []string) []string {
	out := append([]string(nil), protocols...)
	sort.Strings(out)
	return out
}
