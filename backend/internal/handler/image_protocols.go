package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// imageProtocolsIncludeValue 是创意广场发现请求的 include 取值。
const imageProtocolsIncludeValue = "image_protocols"

// imageProtocolDecoratorContextKey 存放 writeModelsListResponse 末端使用的装饰器。
// 只看本请求的 include 与已解析的 Key/模型集，不写全局状态。
const imageProtocolDecoratorContextKey = "gc320.image_protocol_decorator"

// imageProtocolDiscoveryRequested 判断本请求是否是携带 include=image_protocols 的
// 发现请求（支持重复 query 与逗号分隔）。无参请求保持原样。
func imageProtocolDiscoveryRequested(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	for _, raw := range c.QueryArray("include") {
		for _, value := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(value), imageProtocolsIncludeValue) {
				return true
			}
		}
	}
	return false
}

// imageProtocolDiscoveryOptions 取与本请求同源的门禁开关：OpenAI Images 入口在
// 多路由 Key 上绕过分组开关（见 openai_images.go 的 GroupAllowsImageGeneration
// 判定），Gemini v1beta 入口不绕过。
func imageProtocolDiscoveryOptions(group *service.Group, apiKey *service.APIKey) service.ImageProtocolOptions {
	return service.ImageProtocolOptionsForGroup(group, apiKey)
}

// installImageProtocolDecorator 在共用末端 writeModelsListResponse 之前登记本请求的
// 协议装饰器。单模型路径（/v1/models/:model）与 Codex 出口不登记。
func (h *GatewayHandler) installImageProtocolDecorator(c *gin.Context, apiKey *service.APIKey, groupID *int64, platform string) {
	if c == nil || c.Request == nil || h == nil || h.gatewayService == nil {
		return
	}
	if c.Param("model") != "" || !imageProtocolDiscoveryRequested(c) {
		return
	}
	if groupID == nil || *groupID <= 0 {
		return
	}
	group := (*service.Group)(nil)
	if apiKey != nil {
		group = apiKey.Group
	}
	opts := imageProtocolDiscoveryOptions(group, apiKey)
	gid := *groupID
	ctx := c.Request.Context()
	resolve := func(models []string) map[string]service.CompositeImageProtocol {
		if platform == service.PlatformComposite {
			resolved, err := h.gatewayService.ResolveCompositeImageProtocols(ctx, gid, models, opts)
			if err != nil {
				// 账号或路由读取失败：不伪造全可用，也不伪造无权，省略协议字段。
				return nil
			}
			return resolved
		}
		return service.ResolveConcreteImageProtocols(platform, models, opts)
	}
	c.Set(imageProtocolDecoratorContextKey, func(catalog any) any {
		return decorateModelsWithImageProtocols(catalog, resolve)
	})
}

// imageProtocolNarrowedContextKey 记录本请求最终的收窄结果，仅供日志/诊断使用。
const imageProtocolNarrowedContextKey = "gc320.image_protocol_narrowed"

// imageProtocolNarrowedContextKeyType 是请求上下文中记录收窄结果的私有键类型：
// gin 的 c.Set 只接受 string 键（仍用上面的常量），而 context.WithValue 必须使用
// 自定义类型键以避免与其它包的 string 键碰撞。
type imageProtocolNarrowedContextKeyType struct{}

// ApplyImageProtocolHint 校验并应用客户端的 X-Image-Protocol 提示：
//   - 未携带提示：不做任何改动，旧调用完全不变。
//   - 提示不在该 Key/该模型的合法候选内（未知取值、gemini、越权）：返回错误，
//     调用方必须明确报错而不是静默忽略。
//   - 提示合法但与该模型的服务端显式路由冲突：返回错误，显式路由优先。
//   - 提示合法且只是候选池消歧：把选中协议对应的平台写入请求上下文，交给既有
//     处理器分发，绝不扩权、不指定上游账号。
//
// 无论结果如何都会删除该私有请求头，避免它出现在任何上游请求里。
func (h *GatewayHandler) ApplyImageProtocolHint(c *gin.Context, apiKey *service.APIKey, model string) error {
	if h == nil || h.gatewayService == nil || c == nil || c.Request == nil {
		return nil
	}
	protocol := strings.TrimSpace(c.GetHeader(service.ImageProtocolHintHeader))
	if protocol == "" {
		return nil
	}
	// 私有提示只用于本网关决策，绝不转发给上游。
	c.Request.Header.Del(service.ImageProtocolHintHeader)
	if apiKey == nil || apiKey.Group == nil {
		return &service.ImageProtocolHintError{Protocol: protocol, Model: model, Reason: "API key group is required before an image protocol hint can be honoured"}
	}
	groupID := int64(0)
	if apiKey.GroupID != nil {
		groupID = *apiKey.GroupID
	}
	platform := apiKey.Group.Platform
	opts := imageProtocolDiscoveryOptions(apiKey.Group, apiKey)
	ctx := c.Request.Context()
	if err := h.gatewayService.NarrowImageProtocolHint(ctx, groupID, platform, apiKey, model, protocol, opts); err != nil {
		return err
	}
	target, ok := service.ImageProtocolPlatform(protocol)
	if !ok {
		return &service.ImageProtocolHintError{Protocol: protocol, Model: model, Reason: fmt.Sprintf("unknown protocol %q", protocol)}
	}
	// 服务端已解析出具体平台（显式路由、账号归属或内置探测器）时，提示只能
	// 确认同一族，不能把它改到另一个平台。
	if resolved, ok := service.ResolvedTargetPlatformFromContext(ctx); ok {
		if !imageProtocolPlatformMatches(protocol, resolved) {
			return &service.ImageProtocolHintError{
				Protocol: protocol,
				Model:    model,
				Reason:   fmt.Sprintf("model %q is routed to %q by this group; a client hint cannot change the route", model, resolved),
			}
		}
		c.Request = c.Request.WithContext(context.WithValue(ctx, imageProtocolNarrowedContextKeyType{}, protocol))
		c.Set(imageProtocolNarrowedContextKey, protocol)
		return nil
	}
	// 账号池：提示只在既有候选内收窄。
	if candidates, ok := compositeAccountPoolCandidatesForHint(ctx); ok {
		for _, candidate := range candidates {
			if candidate == target {
				c.Request = c.Request.WithContext(service.WithResolvedTargetPlatform(ctx, target))
				c.Set(imageProtocolNarrowedContextKey, protocol)
				return nil
			}
		}
		return &service.ImageProtocolHintError{
			Protocol: protocol,
			Model:    model,
			Reason:   fmt.Sprintf("model %q has no %q account in this group pool", model, protocol),
		}
	}
	// 无显式路由也无候选池时，按协议族落到该平台，由该族处理器按自身语义再校验。
	c.Request = c.Request.WithContext(service.WithResolvedTargetPlatform(ctx, target))
	c.Set(imageProtocolNarrowedContextKey, protocol)
	return nil
}

// compositeAccountPoolCandidatesForHint 读取请求上下文里的 composite 候选池。
func compositeAccountPoolCandidatesForHint(ctx context.Context) ([]string, bool) {
	candidates := service.CompositeCandidatePlatformsFromContext(ctx)
	if len(candidates) == 0 {
		return nil, false
	}
	return candidates, true
}

// imageProtocolPlatformMatches 判断已解析平台是否属于该协议族（gemini 与
// antigravity 共用 Gemini 原生路径）。
func imageProtocolPlatformMatches(protocol, resolvedPlatform string) bool {
	target, ok := service.ImageProtocolPlatform(protocol)
	if !ok {
		return false
	}
	if target == resolvedPlatform {
		return true
	}
	return target == service.PlatformGemini && resolvedPlatform == service.PlatformAntigravity
}

// decorateModelsWithImageProtocols 在既有 DTO 的 JSON 上增补两个可选字段，保留原条目
func decorateModelsWithImageProtocols(catalog any, resolve func([]string) map[string]service.CompositeImageProtocol) any {
	raw, err := json.Marshal(catalog)
	if err != nil {
		return nil
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		var id string
		if err := json.Unmarshal(entry["id"], &id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	protocols := resolve(ids)
	if len(protocols) == 0 {
		return nil
	}
	changed := false
	for _, entry := range entries {
		var id string
		if err := json.Unmarshal(entry["id"], &id); err != nil {
			continue
		}
		info, ok := protocols[id]
		if !ok || !info.Known {
			continue
		}
		list := info.Protocols
		if list == nil {
			list = []string{}
		}
		encodedList, err := json.Marshal(list)
		if err != nil {
			continue
		}
		entry["image_protocols"] = encodedList
		if info.Preferred != "" {
			encodedPreferred, err := json.Marshal(info.Preferred)
			if err != nil {
				continue
			}
			entry["preferred_image_protocol"] = encodedPreferred
		}
		changed = true
	}
	if !changed {
		return nil
	}
	return entries
}

// applyImageProtocolDecorator 在共用末端消费已登记的装饰器；未登记或未命中时
// 返回原 catalog，保证无参请求的响应字节不变。
func applyImageProtocolDecorator(c *gin.Context, catalog any) any {
	if c == nil {
		return catalog
	}
	value, ok := c.Get(imageProtocolDecoratorContextKey)
	if !ok {
		return catalog
	}
	decorator, ok := value.(func(any) any)
	if !ok {
		return catalog
	}
	if decorated := decorator(catalog); decorated != nil {
		return decorated
	}
	return catalog
}
