package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const officialAliyunCacheURL = "https://help.aliyun.com/zh/model-studio/context-cache.md?mode=pure"

func loadOfficialAliyun(ctx context.Context, f modelPricingSyncFetcher) (map[string]PriceSyncQuote, map[string]string, error) {
	price, err := officialFetch(ctx, f, officialAliyunURL)
	if err != nil {
		return nil, nil, err
	}
	var cache []byte
	intro, _, _ := strings.Cut(string(price), "\n## ")
	if strings.Contains(intro, "[上下文缓存](/zh/model-studio/context-cache)") {
		cache, err = officialFetch(ctx, f, officialAliyunCacheURL)
	} else {
		err = fmt.Errorf("pricing document has no link to context-cache")
	}
	quotes, problems := parseOfficialAliyun(price, cache)
	priceEvidence := fmt.Sprintf("region=CN-Beijing; sha256:%x", sha256.Sum256(price))
	cacheEvidence := fmt.Sprintf("; %s sha256:%x", officialAliyunCacheURL, sha256.Sum256(cache))
	for model, q := range quotes {
		q.SourceURL, q.Evidence = officialAliyunURL, priceEvidence
		if q.BillingMode == "token" {
			q.Evidence += cacheEvidence
		}
		quotes[model] = q
	}
	if err != nil {
		err = fmt.Errorf("%s: %w", officialAliyunCacheURL, err)
	}
	return quotes, problems, err
}

// Percentages are taken from 如何计费, never from the examples or the 通常
// comparison table. A missing percentage (including a console-only exception)
// is different from an explicitly free component.
type aliyunCacheMode struct {
	models      map[string]bool
	read, write *float64
	except      map[string]aliyunCacheRates
	err         error
}

type aliyunCacheRates struct {
	read, write    *float64
	fixedHitAnchor string
}

type aliyunCachePolicy struct {
	// unavailable records that the separate context-cache document could not be
	// read. Its rules are then unknown, which is not evidence about any tariff.
	unavailable        bool
	explicit, implicit aliyunCacheMode
}

func aliyunCacheSection(body, title string, level int) (string, error) {
	var start, end int
	found := false
	for _, h := range officialAliyunHeading.FindAllStringSubmatchIndex(body, -1) {
		depth := h[2] - h[0] - 1
		if depth > level {
			continue
		}
		if found && end == len(body) {
			end = h[0]
		}
		name, _, _ := strings.Cut(body[h[2]:h[3]], " <span")
		if depth == level && strings.TrimSpace(name) == title {
			if found {
				return "", fmt.Errorf("duplicate %s section", title)
			}
			found, start, end = true, h[1], len(body)
		}
	}
	if !found {
		return "", fmt.Errorf("missing %s section", title)
	}
	return body[start:end], nil
}

var aliyunCacheModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9./-]*$`)

func aliyunCacheIDs(list string) ([]string, error) {
	ids := strings.Split(list, "、")
	for i, id := range ids {
		id = strings.TrimSpace(id)
		if len(id) >= 2 && id[0] == '`' && id[len(id)-1] == '`' {
			id = id[1 : len(id)-1]
		}
		if !aliyunCacheModelID.MatchString(id) {
			return nil, fmt.Errorf("ambiguous cache model list: %q", list)
		}
		ids[i] = id
	}
	return ids, nil
}

var aliyunCacheGroupLinkRE = regexp.MustCompile(`^\[([^\[\]]+)\]\(/zh/model-studio/[^()]+\)$`)

// aliyunCacheGroupLabel strips the Markdown link the industry-model groups use.
// A linked group is one Alibaba documents as its own first-party SKU family;
// the second return value says the group name came from such a link.
func aliyunCacheGroupLabel(group string) (string, bool) {
	group = strings.TrimSpace(group)
	if match := aliyunCacheGroupLinkRE.FindStringSubmatch(group); match != nil {
		return match[1], true
	}
	return group, false
}

func aliyunBeijingCacheModels(section string) (map[string]bool, error) {
	tab, err := officialAliyunBeijingTab(section)
	if err != nil {
		return nil, err
	}
	models, groups := map[string]bool{}, map[string]bool{}
	for line := range strings.SplitSeq(tab, "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "- ")
		if line == "" {
			continue
		}
		group, list, ok := strings.Cut(line, "：")
		// Alibaba publishes its own SKUs under the 千问 families and, for the
		// industry models, under Markdown-link groups (数据挖掘, 对话分析).
		// Other vendors share the same tab under plain labels with their own
		// cache rules, so a group name alone cannot decide ownership.
		label, linked := aliyunCacheGroupLabel(group)
		if !ok {
			if strings.HasPrefix(line, "千问") {
				return nil, fmt.Errorf("malformed Beijing cache list for %s", line)
			}
			continue
		}
		if !linked && !strings.HasPrefix(label, "千问") {
			continue
		}
		if groups[label] {
			return nil, fmt.Errorf("duplicate Beijing cache list for %s", label)
		}
		groups[label] = true
		ids, err := aliyunCacheIDs(list)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			// Keep the vendor boundary at the SKU: a listed row is only this
			// source's evidence when the model itself is Alibaba's.
			if priceSyncV2ReservedNativeOwner(id) != "alibaba" {
				continue
			}
			if models[id] {
				return nil, fmt.Errorf("duplicate Beijing cache SKU %s", id)
			}
			models[id] = true
		}
	}
	// Losing a list must not turn previously cache-enabled tokens into full-price input.
	for _, group := range []string{"千问 Max", "千问 Plus", "千问 Flash", "千问开源"} {
		if !groups[group] {
			return nil, fmt.Errorf("missing Beijing cache list for %s", group)
		}
	}
	return models, nil
}

const aliyunPct = `([0-9]+(?:\.[0-9]+)?)%`

var (
	aliyunExplicitWrite          = regexp.MustCompile(`^创建缓存：新创建的缓存内容按标准输入单价的 ` + aliyunPct + ` 计费。若新请求的缓存内容包含已有缓存作为前缀，则仅对新增部分计费（即新缓存 Token 数减去已有缓存 Token 数）。$`)
	aliyunExplicitHit            = regexp.MustCompile(`^命中缓存：按标准输入单价的 ` + aliyunPct + ` 计费。$`)
	aliyunExplicitWriteException = regexp.MustCompile(`^创建缓存按标准输入单价的 ` + aliyunPct + ` 计费，但命中缓存的价格不是标准输入单价的 [0-9.]+%。$`)
	aliyunImplicitFixedHit       = regexp.MustCompile(`^命中缓存的输入 Token 按固定单价计费，各地域单价见\[模型价格\]\(/zh/model-studio/model-pricing#([a-zA-Z0-9_-]+)\)。$`)
	aliyunImplicitDiscount       = regexp.MustCompile("^阿里云百炼部署的模型（([^（）]+) 除外）：`cached_token` 单价为 `input_token` 单价的 " + aliyunPct + "$")
)

func aliyunPercent(match string) (*float64, error) {
	n, err := strconv.ParseFloat(match, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid cache percentage %q", match)
	}
	return &n, nil
}

func (m *aliyunCacheMode) explicitTerms(section string) error {
	var exceptions bool
	for line := range strings.SplitSeq(section, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		term := strings.TrimPrefix(line, "- ")
		if exceptions {
			list, rule, ok := strings.Cut(term, "：")
			if !ok {
				return fmt.Errorf("ambiguous explicit cache exception")
			}
			ids, err := aliyunCacheIDs(list)
			if err != nil {
				return err
			}
			// An exception with no recognized numeric clause stays console-only.
			var rates aliyunCacheRates
			if hit := aliyunExplicitWriteException.FindStringSubmatch(rule); hit != nil {
				rates.write, err = aliyunPercent(hit[1])
				if err != nil {
					return err
				}
			}
			for _, id := range ids {
				if _, dup := m.except[id]; dup {
					return fmt.Errorf("duplicate explicit cache exception for %s", id)
				}
				m.except[id] = rates
			}
			continue
		}
		var err error
		switch {
		case aliyunExplicitWrite.MatchString(term) && m.write == nil:
			m.write, err = aliyunPercent(aliyunExplicitWrite.FindStringSubmatch(term)[1])
		case aliyunExplicitHit.MatchString(term) && m.read == nil:
			m.read, err = aliyunPercent(aliyunExplicitHit.FindStringSubmatch(term)[1])
		case term == "其他 Token：未命中且未创建缓存的 Token 按原价计费。":
		case term == "例外：以下模型的显式缓存单价不适用上述通用比例，具体价格请参见百炼控制台。":
			exceptions = true
		default:
			return fmt.Errorf("unrecognized or duplicate explicit cache billing clause")
		}
		if err != nil {
			return err
		}
	}
	if !exceptions || m.read == nil || m.write == nil {
		return fmt.Errorf("incomplete explicit cache billing rules")
	}
	return nil
}

func (m *aliyunCacheMode) implicitTerms(section string) error {
	for line := range strings.SplitSeq(section, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- 阿里云百炼部署的模型") {
			continue
		}
		match := aliyunImplicitDiscount.FindStringSubmatch(strings.TrimPrefix(line, "- "))
		if match == nil || m.read != nil {
			return fmt.Errorf("ambiguous implicit cache hit rule")
		}
		ids, err := aliyunCacheIDs(match[1])
		if err != nil {
			return err
		}
		for _, id := range ids {
			m.except[id] = aliyunCacheRates{}
		}
		m.read, err = aliyunPercent(match[2])
		if err != nil {
			return err
		}
	}
	if m.read == nil || !strings.Contains(section, "未被命中的输入 Token 按标准 `input_token`计费。输出 Token 仍按原价计费。") {
		return fmt.Errorf("incomplete implicit cache billing rules")
	}
	// Also honor separately named overrides, even if the exclusions in the
	// general line are out of sync. Never promote a ratio from another provider.
	named := make(map[string]bool)
	for line := range strings.SplitSeq(section, "\n") {
		list, rule, ok := strings.Cut(strings.TrimSpace(line), "：")
		if !ok || !strings.HasPrefix(list, "- qwen") {
			continue
		}
		ids, err := aliyunCacheIDs(strings.TrimPrefix(list, "- "))
		if err != nil {
			return err
		}
		var rates aliyunCacheRates
		if fixed := aliyunImplicitFixedHit.FindStringSubmatch(rule); fixed != nil {
			rates.fixedHitAnchor = fixed[1]
		}
		for _, id := range ids {
			if named[id] {
				return fmt.Errorf("duplicate implicit cache exception for %s", id)
			}
			named[id] = true
			m.except[id] = rates
		}
	}
	return nil
}

func parseAliyunCacheMode(doc, title string, explicit bool) (m aliyunCacheMode) {
	m.except = map[string]aliyunCacheRates{}
	section, err := aliyunCacheSection(doc, title, 2)
	if err != nil {
		m.err = err
		return
	}
	support, err := aliyunCacheSection(section, "支持的模型", 3)
	if err == nil {
		m.models, err = aliyunBeijingCacheModels(support)
	}
	if err != nil {
		m.err = err
		return
	}
	terms, err := aliyunCacheSection(section, "如何计费", 3)
	if err == nil {
		terms = strings.NewReplacer("<strong>", "", "</strong>", "").Replace(terms)
		if explicit {
			err = m.explicitTerms(terms)
		} else {
			err = m.implicitTerms(terms)
		}
	}
	m.err = err
	return
}

func (m aliyunCacheMode) rates(model string) aliyunCacheRates {
	if override, ok := m.except[model]; ok {
		return override
	}
	return aliyunCacheRates{read: m.read, write: m.write}
}

func (p aliyunCachePolicy) apply(q *PriceSyncQuote, cacheNote bool) string {
	model := q.Model
	for _, mode := range []aliyunCacheMode{p.explicit, p.implicit} {
		if mode.err != nil && (mode.models == nil || mode.models[model]) {
			problem := fmt.Sprintf("Beijing %s context-cache evidence: %v", model, mode.err)
			if p.unavailable {
				return officialUnavailablePrefix + problem
			}
			return problem
		}
	}
	exp, imp := p.explicit.models[model], p.implicit.models[model]
	if !exp && !imp {
		if cacheNote {
			return fmt.Sprintf("expected gap: Beijing %s pricing row advertises cache but neither support list identifies this SKU", model)
		}
		return ""
	}
	var read, write *float64
	var terms []string
	unknown := false
	describe := func(label string, v *float64) {
		if v == nil {
			unknown = true
			terms = append(terms, label+" requires console price")
			return
		}
		terms = append(terms, fmt.Sprintf("%s %g%%", label, *v))
	}
	if exp {
		e := p.explicit.rates(model)
		read, write = e.read, e.write
		describe("explicit write", write)
		describe("explicit hit", read)
	}
	if imp {
		i := p.implicit.rates(model)
		describe("implicit hit", i.read)
		if exp && read != nil && i.read != nil && *read != *i.read {
			unknown = true
		}
		read = i.read
	}
	if unknown {
		// Preserve verified list prices in the diagnostic, outside billable rates.
		band := func(label string, rates map[string]float64) string {
			return fmt.Sprintf("%s input/output=%.12g/%.12g", label, rates[officialInput]*officialMillion, rates[officialOutput]*officialMillion)
		}
		bands := []string{band("base", q.Rates)}
		for _, t := range q.Tiers {
			bands = append(bands, band(fmt.Sprintf(">%d", t.Threshold), t.Rates))
		}
		return fmt.Sprintf("expected gap: Beijing %s cache tariff (%s); %s has one rate for cache hits; verified CNY/MTok: %s", model, strings.Join(terms, ", "), officialCacheRead, strings.Join(bands, ", "))
	}
	apply := func(rates map[string]float64) {
		rates[officialCacheRead] = rates[officialInput] * (*read / 100)
		if write != nil {
			rates[officialCacheWrite] = rates[officialInput] * (*write / 100)
		}
	}
	apply(q.Rates)
	for _, tier := range q.Tiers {
		apply(tier.Rates)
	}
	return ""
}
