package service

import (
	"fmt"
	"slices"
	"strings"
)

const aliyunOmniSKU = "qwen3.8-omni-flash"

// The Beijing Omni tab contains two different schemas. The Markdown table
// sells this SKU by aggregate tokens. The HTML table prices other Omni SKUs
// by modality. Accept the fixed cache hit only from the linked Markdown row.
func officialAliyunOmniQuote(doc string, sections []string, policy aliyunCachePolicy) (PriceSyncQuote, error) {
	if len(sections) != 1 {
		return PriceSyncQuote{}, fmt.Errorf("missing or duplicate Beijing %s price section", aliyunOmniSKU)
	}
	if policy.implicit.err != nil || !policy.implicit.models[aliyunOmniSKU] || policy.explicit.models == nil {
		return PriceSyncQuote{}, fmt.Errorf("Beijing %s lacks verified implicit/explicit cache support lists or billing terms", aliyunOmniSKU)
	}
	if policy.explicit.models[aliyunOmniSKU] {
		return PriceSyncQuote{}, fmt.Errorf("expected gap: Beijing %s also requires explicit write and hit prices", aliyunOmniSKU)
	}
	anchor := policy.implicit.rates(aliyunOmniSKU).fixedHitAnchor
	if anchor == "" || !strings.Contains(doc, "\n### 千问Omni <span id=\""+anchor+"\" />\n") {
		return PriceSyncQuote{}, fmt.Errorf("Beijing %s implicit hit has no verified link to this price section", aliyunOmniSKU)
	}
	beijing, err := officialAliyunBeijingTab(sections[0])
	if err != nil {
		return PriceSyncQuote{}, err
	}
	if strings.Count(beijing, aliyunOmniSKU) != 1 {
		return PriceSyncQuote{}, fmt.Errorf("missing or ambiguous Beijing %s tariff row", aliyunOmniSKU)
	}
	header := []string{"**模型 ID（Model ID）**", "**服务部署范围**", "**输入单价（每百万Token）**", "**缓存命中输入单价（每百万Token）**", "**输出单价（每百万Token）**"}
	lines := strings.Split(beijing, "\n")
	cells := func(line string) []string {
		// Keep empty outer fields observable when rejecting a surplus column.
		line = strings.TrimSpace(line)
		if len(line) < 2 || line[0] != '|' || line[len(line)-1] != '|' {
			return nil
		}
		row := strings.Split(line[1:len(line)-1], "|")
		for i := range row {
			row[i] = strings.TrimSpace(row[i])
		}
		return row
	}
	start := -1
	for i, line := range lines {
		row := cells(line)
		if row == nil {
			start = -1
			continue
		}
		if start < 0 {
			start = i
		}
		if len(row) != len(header) || row[0] != "`"+aliyunOmniSKU+"`" || row[1] != "中国内地" {
			continue
		}
		if i < start+2 || !slices.Equal(cells(lines[start]), header) {
			return PriceSyncQuote{}, fmt.Errorf("unexpected Beijing %s fixed-hit columns", aliyunOmniSKU)
		}
		divider := cells(lines[start+1])
		if len(divider) != len(header) || slices.ContainsFunc(divider, func(cell string) bool { return len(cell) < 3 || strings.Trim(cell, "-") != "" }) {
			return PriceSyncQuote{}, fmt.Errorf("malformed Beijing %s fixed-hit table", aliyunOmniSKU)
		}
		rates := make(map[string]float64, 3)
		for i, key := range []string{officialInput, officialCacheRead, officialOutput} {
			rate, ok := officialAliyunTextAmount(row[i+2])
			if !ok {
				return PriceSyncQuote{}, fmt.Errorf("invalid Beijing %s %s amount", aliyunOmniSKU, key)
			}
			rates[key] = rate
		}
		return officialQuote(aliyunOmniSKU, "alibaba", "CNY", "token", rates), nil
	}
	return PriceSyncQuote{}, fmt.Errorf("missing exact China mainland %s input, implicit hit or output price", aliyunOmniSKU)
}
