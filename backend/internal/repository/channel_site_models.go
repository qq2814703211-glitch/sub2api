package repository

import (
	"context"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// ChannelSiteModelsProvider 把渠道表投影成「站内模型」清单（B4 定义）。
//
// 站内模型 = 所有渠道 ModelPricing[].Models ∪ 所有渠道 ModelMapping 的键。
// 只读、不新增表、不加迁移：直接复用 ChannelRepository.ListAll 与
// ListModelPricing，语言层面与渠道页面看到的是同一份数据。
type ChannelSiteModelsProvider struct {
	channels service.ChannelRepository
}

// NewChannelSiteModelsProvider 创建站内模型清单读取器。
func NewChannelSiteModelsProvider(channels service.ChannelRepository) service.SiteModelLister {
	return &ChannelSiteModelsProvider{channels: channels}
}

// SiteModels 返回渠道侧的站内模型清单；published 是当前 pricing_v2.models 的键，
// 也并进结果，去重与稳定排序由调用方（service.SiteModelNames）统一收口。
func (l *ChannelSiteModelsProvider) SiteModels(ctx context.Context, published []string) ([]string, error) {
	out := make([]string, 0, len(published))
	if l == nil || l.channels == nil {
		return out, nil
	}
	channels, err := l.channels.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(published))
	add := func(model string) {
		key := strings.TrimSpace(model)
		if key == "" {
			return
		}
		folded := strings.ToLower(key)
		if _, dup := seen[folded]; dup {
			return
		}
		seen[folded] = struct{}{}
		out = append(out, key)
	}
	for _, channel := range channels {
		for _, pricing := range channel.ModelPricing {
			for _, model := range pricing.Models {
				add(model)
			}
		}
		// ModelMapping 是 platform → {src→dst}，键才是站内真实接收的模型名。
		// 平台循环顺序不固定，先排序平台再遍历，保证写法稳定。
		platforms := make([]string, 0, len(channel.ModelMapping))
		for platform := range channel.ModelMapping {
			platforms = append(platforms, platform)
		}
		sort.Strings(platforms)
		for _, platform := range platforms {
			mapping := channel.ModelMapping[platform]
			sources := make([]string, 0, len(mapping))
			for source := range mapping {
				sources = append(sources, source)
			}
			sort.Strings(sources)
			for _, source := range sources {
				add(source)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
