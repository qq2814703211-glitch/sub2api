package service

import (
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

type officialAliyunSchema struct {
	heading, mode, field, unit, rule string
	headers                          []string
	models                           []string
}

var officialAliyunSchemas = []officialAliyunSchema{
	{"千问ASR", "per_second", "cost_per_second", "秒", "计费规则：按输入音频的秒数计费，输出不计费。", []string{"模型 ID（Model ID）", "输入单价", "输出单价"}, []string{"qwen3-asr-flash", "qwen3-asr-flash-filetrans"}},
	{"千问ASR-Realtime", "per_second", "cost_per_second", "秒", "计费规则：按输入音频的秒数计费，输出不计费。", []string{"模型 ID（Model ID）", "输入单价"}, []string{"qwen3-asr-flash-realtime"}},
	{"万相文生图", "per_image", "output_cost_per_image", "张", "仅输出计费，计费规则请参见[图像生成]", []string{"模型 ID（Model ID）", "输出单价"}, []string{"wan2.6-t2i", "wan2.5-t2i-preview", "wan2.2-t2i-plus", "wan2.2-t2i-flash", "wanx2.1-t2i-plus", "wanx2.1-t2i-turbo", "wanx2.0-t2i-turbo", "wanx-v1"}},
	{"人物写真生成-FaceChain", "per_request", "cost_per_request", "次", "facechain-finetune：按训练次数计费，请求失败不计费。", []string{"模型 ID（Model ID）", "单价"}, []string{"facechain-finetune"}},
}

var officialAliyunTextModels = func() []string {
	models := []string{aliyunOmniSKU}
	for _, family := range officialAliyunTextFamilies {
		models = append(models, family.models...)
	}
	return models
}()

var officialAliyunTextFamilies = []struct {
	heading string
	models  []string
}{
	{"千问Max", []string{"qwen3-max", "qwen3.7-max", "qwen3.7-max-2026-06-08", "qwen3.7-max-2026-05-20", "qwen3.7-max-preview", "qwen3.7-max-2026-05-17", "qwen3.8-max", "qwen3.8-max-0902"}},
	{"千问Plus", []string{"qwen3.7-plus", "qwen3.7-plus-2026-05-26", "qwen3.6-plus", "qwen3.6-plus-2026-04-02"}},
	{"千问Flash", []string{"qwen3.8-flash", "qwen3.7-flash", "qwen3.7-flash-2026-07-15", "qwen-flash", "qwen-flash-2025-07-28"}},
	{"千问Long", []string{"qwen-long"}},
	{"Qwen3.8", []string{"qwen3.8-2.4t-a95b", "qwen3.8-27b"}},
}

const aliyunUnlisted = "expected gap: no exact Beijing tariff row for "

var officialAliyunGaps = map[string]string{
	"qwen3-max":                 aliyunUnlisted + "qwen3-max; no documented same-price alias",
	"qwen-image-3.0":            "Alibaba prices both input and output images; the single output-image mode cannot represent the complete quote",
	"qwen-image-3.0-pro":        "Alibaba prices both input and output images and different output resolutions; the single output-image mode cannot represent the complete quote",
	"happyoyster-1.0-adventure": "Alibaba lists mixed world-create per-request and experience per-second charges; one billing mode cannot represent the complete quote",
}

var officialAliyunModels = func() []string {
	var models []string
	for _, schema := range officialAliyunSchemas {
		models = append(models, schema.models...)
	}
	for model := range officialAliyunGaps {
		models = append(models, model)
	}
	models = append(models, officialAliyunTextModels...)
	slices.Sort(models)
	return slices.Compact(models)
}()

var officialAliyunHeading = regexp.MustCompile(`(?m)^#{1,3} ([^\r\n]+)$`)
var officialAliyunTab = regexp.MustCompile(`(?s)<Tab\s+title="([^"<>]+)">([^\x00]*?)</Tab>`)

func officialAliyunSections(doc string) map[string][]string {
	sections := make(map[string][]string)
	matches := officialAliyunHeading.FindAllStringSubmatchIndex(doc, -1)
	for i, m := range matches {
		title, _, _ := strings.Cut(doc[m[2]:m[3]], "<span")
		title = strings.TrimSpace(title)
		end := len(doc)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		sections[title] = append(sections[title], doc[m[1]:end])
	}
	return sections
}

type officialAliyunTableRow struct {
	cells           []string
	header, spanned bool
}

// The official Markdown document contains tables as HTML embedded in MDX.
// Tokenize only the Beijing tab. Never inherit a value from a previous row.
func officialAliyunTables(tab string) [][]officialAliyunTableRow {
	z := html.NewTokenizer(strings.NewReader(tab))
	var tables [][]officialAliyunTableRow
	var rows []officialAliyunTableRow
	row := officialAliyunTableRow{}
	var cell []byte
	inTable, inRow, inCell := false, false, false
	for {
		switch z.Next() {
		case html.ErrorToken:
			return tables
		case html.StartTagToken:
			tag := z.Token()
			switch tag.Data {
			case "table":
				inTable = true
				rows = nil
			case "tr":
				if inTable {
					inRow = true
					row = officialAliyunTableRow{}
				}
			case "th", "td":
				if !inRow {
					continue
				}
				inCell = true
				cell = cell[:0]
				if tag.Data == "th" {
					row.header = true
				}
				for _, a := range tag.Attr {
					// The ASR-Realtime table attaches rowspan to a single
					// explicitly labeled row's input unit price. It is safe
					// to read that cell for this row, but not to fill other rows.
					if a.Key == "colspan" || (a.Key == "rowspan" && (row.header || len(row.cells) != 1)) {
						row.spanned = true
					}
				}
			}
		case html.TextToken:
			if inCell {
				cell = append(cell, z.Text()...)
				cell = append(cell, ' ')
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "th", "td":
				if inCell {
					row.cells = append(row.cells, strings.Join(strings.Fields(string(cell)), " "))
					inCell = false
				}
			case "tr":
				if inRow {
					rows = append(rows, row)
					inRow = false
					inCell = false
				}
			case "table":
				if inTable {
					tables = append(tables, rows)
					inTable = false
					inRow = false
					inCell = false
				}
			}
		}
	}
}

func parseOfficialAliyun(body, cache []byte) (map[string]PriceSyncQuote, map[string]string) {
	quotes := make(map[string]PriceSyncQuote)
	problems := make(map[string]string)
	for model, why := range officialAliyunGaps {
		problems[model] = why
	}
	doc := string(body)
	sections := officialAliyunSections(doc)
	policy := aliyunCachePolicy{explicit: parseAliyunCacheMode(string(cache), "显式缓存", true), implicit: parseAliyunCacheMode(string(cache), "隐式缓存", false)}
	for _, schema := range officialAliyunSchemas {
		rows, err := officialAliyunSectionRows(sections[schema.heading], schema)
		for _, model := range schema.models {
			if err != nil {
				problems[model] = err.Error()
				continue
			}
			var matches []officialAliyunTableRow
			for _, row := range rows {
				if len(row.cells) > 0 && row.cells[0] == model {
					matches = append(matches, row)
				}
			}
			if len(matches) != 1 {
				problems[model] = "missing or duplicate exact Beijing SKU row"
				continue
			}
			row := matches[0]
			if row.header || row.spanned || len(row.cells) != len(schema.headers)+1 {
				problems[model] = "Beijing SKU has ambiguous columns or a merged/multidimensional tariff"
				continue
			}
			if len(schema.headers) == 3 && row.cells[2] != "不计费" {
				problems[model] = "ASR has an additional or unknown output charge"
				continue
			}
			rate, ok := officialAmount(row.cells[1], "", "元/"+schema.unit)
			if !ok {
				problems[model] = "missing flat Beijing CNY amount per " + schema.unit
				continue
			}
			quotes[model] = officialQuote(model, "alibaba", "CNY", schema.mode, map[string]float64{schema.field: rate})
		}
	}
	for _, family := range officialAliyunTextFamilies {
		familyQuotes, familyProblems := officialAliyunTextSectionQuotes(sections[family.heading], family, policy)
		for model := range familyQuotes {
			delete(problems, model)
		}
		maps.Copy(quotes, familyQuotes)
		maps.Copy(problems, familyProblems)
	}
	if q, err := officialAliyunOmniQuote(doc, sections["千问Omni"], policy); err != nil {
		problems[aliyunOmniSKU] = err.Error()
	} else {
		quotes[aliyunOmniSKU] = q
	}
	return quotes, problems
}

func officialAliyunBeijingTab(section string) (string, error) {
	var beijing string
	found := false
	for _, tab := range officialAliyunTab.FindAllStringSubmatch(section, -1) {
		if tab[1] == "华北2（北京）" {
			if found {
				return "", fmt.Errorf("duplicate Beijing tab")
			}
			found = true
			beijing = tab[2]
		}
	}
	if beijing == "" {
		return "", fmt.Errorf("missing Beijing tab")
	}
	return beijing, nil
}

func officialAliyunSectionRows(sections []string, schema officialAliyunSchema) ([]officialAliyunTableRow, error) {
	if len(sections) != 1 {
		return nil, fmt.Errorf("missing or ambiguous Alibaba %s pricing section", schema.heading)
	}
	section := sections[0]
	beijing, err := officialAliyunBeijingTab(section)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", schema.heading, err)
	}
	beforeTabs, _, _ := strings.Cut(section, "<Tabs>")
	if !strings.Contains(beforeTabs, schema.rule) && !strings.Contains(beijing, schema.rule) {
		return nil, fmt.Errorf("expected one-meter billing rule missing from Beijing %s pricing", schema.heading)
	}
	tables := officialAliyunTables(beijing)
	if len(tables) != 1 || len(tables[0]) < 2 {
		return nil, fmt.Errorf("missing or ambiguous Beijing %s price table", schema.heading)
	}
	header := tables[0][0]
	want := len(schema.headers)
	if !header.header || header.spanned || len(header.cells) != want+1 || !slices.Equal(header.cells[:want], schema.headers) || !strings.HasPrefix(header.cells[want], "免费额度") {
		return nil, fmt.Errorf("unexpected Beijing %s table columns (refusing incomplete tariff)", schema.heading)
	}
	return tables[0][1:], nil
}

type officialAliyunRichCell struct {
	text             string
	header           bool
	rowspan, colspan int
}

type officialAliyunRichTableRow struct {
	cells []officialAliyunRichCell
}

// The HTML tokenizer keeps only the first attribute of the same name. Inspect
// the raw MDX cell tag as well, so competing spans can't choose a tariff row.
var aliyunRowSpanAttribute = regexp.MustCompile(`(?i)\browspan\b`)
var aliyunColSpanAttribute = regexp.MustCompile(`(?i)\bcolspan\b`)
var officialAliyunListPriceRE = regexp.MustCompile(`^原价\s*([0-9]+(?:\.[0-9]+)?)元(?:\s*（限时[0-9]+(?:\.[0-9]+)?折）)?$`)
var officialAliyunTokenRangeRE = regexp.MustCompile(`^([0-9]+(?:K|M)?)\s*\\<\s*Token\s*≤\s*([0-9]+(?:K|M))$`)

// The text-family tables use MDX HTML, including rowSpan/colSpan and literal
// "\\<Token" range notation. Expand those cells before interpreting a row;
// otherwise a second tier would be mistaken for a new model or a new column.
func officialAliyunRichTables(tab string) ([][]officialAliyunRichTableRow, error) {
	tab = strings.ReplaceAll(tab, `\<Token`, `\&lt;Token`)
	z := html.NewTokenizer(strings.NewReader(tab))
	var tables [][]officialAliyunRichTableRow
	var rows []officialAliyunRichTableRow
	var row officialAliyunRichTableRow
	var cell *officialAliyunRichCell
	var cellText strings.Builder
	tableDepth := 0
	inRow := false
	for {
		switch z.Next() {
		case html.ErrorToken:
			if z.Err() != nil && z.Err() != io.EOF {
				return nil, z.Err()
			}
			return tables, nil
		case html.StartTagToken:
			rawTag := z.Raw()
			tag := z.Token()
			switch tag.Data {
			case "p", "div", "br":
				if cell != nil {
					cellText.WriteByte(' ')
				}
			case "table":
				tableDepth++
				if tableDepth == 1 {
					rows = nil
				}
			case "tr":
				if tableDepth == 1 {
					row = officialAliyunRichTableRow{}
					inRow = true
				}
			case "th", "td":
				if tableDepth != 1 || !inRow || cell != nil {
					continue
				}
				cellText.Reset()
				cell = &officialAliyunRichCell{header: tag.Data == "th", rowspan: 1, colspan: 1}
				for _, attr := range tag.Attr {
					switch strings.ToLower(attr.Key) {
					case "rowspan":
						if len(aliyunRowSpanAttribute.FindAll(rawTag, 2)) > 1 {
							return nil, fmt.Errorf("duplicate Beijing rowspan")
						}
						cell.rowspan = officialAliyunSpan(attr.Val)
					case "colspan":
						if len(aliyunColSpanAttribute.FindAll(rawTag, 2)) > 1 {
							return nil, fmt.Errorf("duplicate Beijing colspan")
						}
						cell.colspan = officialAliyunSpan(attr.Val)
					}
				}
			}
		case html.SelfClosingTagToken:
			name, _ := z.TagName()
			if cell != nil && string(name) == "br" {
				cellText.WriteByte(' ')
			}
		case html.TextToken:
			if cell != nil {
				cellText.Write(z.Text())
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "th", "td":
				if cell != nil {
					cell.text = strings.Join(strings.Fields(cellText.String()), " ")
					row.cells = append(row.cells, *cell)
					cell = nil
				}
			case "tr":
				if tableDepth == 1 && inRow {
					rows = append(rows, row)
					inRow = false
				}
			case "table":
				if tableDepth == 1 {
					tables = append(tables, rows)
					rows = nil
				}
				if tableDepth > 0 {
					tableDepth--
				}
			}
		}
	}
}

// Limits are checked against both the physical table and the expected schema
// before allocating. A rowspan never creates a virtual tier beyond the source.
func officialAliyunSpan(raw string) int {
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		raw = raw[1 : len(raw)-1]
	}
	n, err := strconv.ParseUint(raw, 10, 10)
	if err != nil {
		return 0
	}
	return int(n)
}

func officialAliyunExpandRichTable(table []officialAliyunRichTableRow, width int) ([][]*officialAliyunRichCell, error) {
	if len(table) == 0 || len(table) > 512 || width < 1 || width > 6 {
		return nil, fmt.Errorf("unexpected Beijing table dimensions")
	}
	grid := make([][]*officialAliyunRichCell, len(table))
	for r := range grid {
		grid[r] = make([]*officialAliyunRichCell, width)
	}
	for r, row := range table {
		col := 0
		for i := range row.cells {
			cell := &row.cells[i]
			for col < width && grid[r][col] != nil {
				col++
			}
			if cell.rowspan < 1 || cell.rowspan > len(table)-r || cell.colspan < 1 || cell.colspan > width-col {
				return nil, fmt.Errorf("Beijing row %d exceeds schema width or span bounds", r+1)
			}
			for dr := range cell.rowspan {
				for dc := range cell.colspan {
					if grid[r+dr][col+dc] != nil {
						return nil, fmt.Errorf("overlapping Beijing table spans at row %d", r+1)
					}
					grid[r+dr][col+dc] = cell
				}
			}
			col += cell.colspan
		}
		if slices.Contains(grid[r], nil) {
			return nil, fmt.Errorf("missing column in Beijing row %d", r+1)
		}
	}
	return grid, nil
}

const (
	aliyunModelHeader  = "模型 ID（Model ID）"
	aliyunInputHeader  = "输入单价（每百万Token）"
	aliyunOutputHeader = "输出单价（每百万Token）"
	aliyunQuotaHeader  = "免费额度[（注）](/zh/model-studio/new-free-quota#977b13081ab56) 有效期：自开通百炼/模型发布/申请通过之日起90天内（以较晚者为准）"
)

func officialAliyunTextHeaders(heading string) [][]string {
	switch heading {
	case "千问Long":
		return [][]string{{aliyunModelHeader, aliyunInputHeader, aliyunOutputHeader, aliyunQuotaHeader}}
	case "千问Plus":
		return [][]string{
			{aliyunModelHeader, "单次请求的输入Token范围", aliyunInputHeader, aliyunOutputHeader, aliyunOutputHeader, aliyunQuotaHeader},
			{aliyunModelHeader, "单次请求的输入Token范围", aliyunInputHeader, "非思考模式", "思考模式（思维链+回答）", aliyunQuotaHeader},
		}
	default:
		return [][]string{{aliyunModelHeader, "模式", "单次请求的输入Token数", aliyunInputHeader, aliyunOutputHeader + " > 思维链+回答", aliyunQuotaHeader}}
	}
}

func officialAliyunTextHeaderOK(grid [][]*officialAliyunRichCell, headers [][]string) bool {
	if len(grid) <= len(headers) {
		return false
	}
	for r, header := range headers {
		if len(grid[r]) != len(header) {
			return false
		}
		for c, label := range header {
			cell := grid[r][c]
			if cell == nil || !cell.header || cell.text != label {
				return false
			}
		}
	}
	return true
}

func officialAliyunTextTokenBound(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	multiplier := 1
	switch raw[len(raw)-1] {
	case 'K':
		multiplier = 1000
		raw = strings.TrimSuffix(raw, "K")
	case 'M':
		multiplier = 1000000
		raw = strings.TrimSuffix(raw, "M")
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 || value > int(^uint(0)>>1)/multiplier {
		return 0, false
	}
	return value * multiplier, true
}

func officialAliyunTextRange(raw string) (lower, upper int, ok bool) {
	match := officialAliyunTokenRangeRE.FindStringSubmatch(strings.TrimSpace(raw))
	if len(match) != 3 {
		return 0, 0, false
	}
	lower, ok = officialAliyunTextTokenBound(match[1])
	if !ok {
		return 0, 0, false
	}
	upper, ok = officialAliyunTextTokenBound(match[2])
	return lower, upper, ok && lower < upper
}

func officialAliyunTextAmount(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	decimal, ok := strings.CutSuffix(raw, "元")
	if match := officialAliyunListPriceRE.FindStringSubmatch(raw); match != nil {
		decimal, ok = match[1], true
	}
	decimal = strings.TrimSpace(decimal)
	if !ok || !officialDecimalRE.MatchString(decimal) {
		return 0, false
	}
	// Scale the original decimal before converting to float, avoiding a
	// second rounding when translating million-token prices into token prices.
	rate, err := strconv.ParseFloat(decimal+"e-6", 64)
	return rate, err == nil
}

func officialAliyunTextSectionQuotes(sections []string, family struct {
	heading string
	models  []string
}, policy aliyunCachePolicy) (map[string]PriceSyncQuote, map[string]string) {
	quotes := make(map[string]PriceSyncQuote)
	problems := make(map[string]string)
	setProblem := func(model, problem string) {
		if _, ok := quotes[model]; !ok {
			problems[model] = problem
		}
	}
	if len(sections) != 1 {
		for _, model := range family.models {
			setProblem(model, fmt.Sprintf("missing or ambiguous Alibaba %s pricing section", family.heading))
		}
		return quotes, problems
	}
	section := sections[0]
	if !strings.Contains(section, "计费规则：按输入Token和输出Token计费。") {
		for _, model := range family.models {
			setProblem(model, fmt.Sprintf("expected token billing rule missing from Alibaba %s", family.heading))
		}
		return quotes, problems
	}
	beijing, err := officialAliyunBeijingTab(section)
	if err != nil {
		for _, model := range family.models {
			setProblem(model, fmt.Sprintf("%s: %v", family.heading, err))
		}
		return quotes, problems
	}
	tables, err := officialAliyunRichTables(beijing)
	if err != nil {
		for _, model := range family.models {
			setProblem(model, "cannot parse Alibaba MDX table: "+err.Error())
		}
		return quotes, problems
	}
	headers := officialAliyunTextHeaders(family.heading)
	matches := make(map[string][][]*officialAliyunRichCell)
	schemaSeen := false
	for _, table := range tables {
		// Inspect raw identities before validation: a malformed second copy of a
		// SKU is still ambiguous. Ignore unrelated tables in the same Beijing tab.
		candidates := make(map[string]bool)
		for _, row := range table {
			for _, cell := range row.cells {
				id, _, _ := strings.Cut(cell.text, " ")
				if !cell.header && slices.Contains(family.models, id) {
					candidates[id] = true
				}
			}
		}
		grid, err := officialAliyunExpandRichTable(table, len(headers[0]))
		if err != nil || !officialAliyunTextHeaderOK(grid, headers) {
			for id := range candidates {
				problems[id] = "malformed Beijing " + family.heading + " table columns or spans"
			}
			continue
		}
		schemaSeen = true
		for _, row := range grid[len(headers):] {
			id, _, _ := strings.Cut(row[0].text, " ")
			if !candidates[id] {
				continue
			}
			matches[id] = append(matches[id], row)
		}
	}
	for _, model := range family.models {
		if problems[model] != "" {
			continue
		}
		rows := matches[model]
		if len(rows) == 0 {
			if schemaSeen && policy.explicit.models != nil && policy.implicit.models != nil && !policy.explicit.models[model] && !policy.implicit.models[model] {
				setProblem(model, aliyunUnlisted+model+"; no documented same-price alias")
			} else {
				setProblem(model, fmt.Sprintf("missing or malformed exact Beijing %s SKU row", model))
			}
			continue
		}
		quote, problem := officialAliyunTextQuote(model, family.heading, rows)
		if problem != "" {
			setProblem(model, problem)
			continue
		}
		if why := policy.apply(&quote, strings.Contains(rows[0][0].text, "上下文缓存")); why != "" {
			setProblem(model, why)
			continue
		}
		quotes[model] = quote
		delete(problems, model)
	}
	return quotes, problems
}

func officialAliyunTextQuote(model, heading string, rows [][]*officialAliyunRichCell) (PriceSyncQuote, string) {
	inputIndex, outputIndex, thinkingOutputIndex, rangeIndex := 0, 0, -1, -1
	switch heading {
	case "千问Long":
		if len(rows) != 1 {
			return PriceSyncQuote{}, "ambiguous Beijing flat tariff rows"
		}
		inputIndex, outputIndex = 1, 2
	default:
		rangeIndex = 2
		inputIndex, outputIndex = 3, 4
		if heading == "千问Plus" {
			rangeIndex = 1
			inputIndex, outputIndex, thinkingOutputIndex = 2, 3, 4
		}
	}
	width := len(officialAliyunTextHeaders(heading)[0])
	if len(rows) == 0 {
		return PriceSyncQuote{}, "empty Beijing tariff"
	}
	var base map[string]float64
	var tiers []PriceSyncTier
	previousUpper := 0
	for i, row := range rows {
		if len(row) != width || slices.Contains(row, nil) {
			return PriceSyncQuote{}, "missing or unexpected Beijing tariff column"
		}
		id, annotation, _ := strings.Cut(row[0].text, " ")
		if id != model || (annotation != "" && !strings.HasPrefix(annotation, "> ")) || row[0] != rows[0][0] {
			return PriceSyncQuote{}, "duplicate or ambiguous exact Beijing SKU row"
		}
		for c, cell := range row {
			// Only the model, mode and quota may carry down to another tier.
			if cell.header || cell.colspan != 1 || (cell.rowspan != 1 && c != 0 && c != len(row)-1 && !(rangeIndex == 2 && c == 1)) {
				return PriceSyncQuote{}, "unexpected header or merged Beijing tariff dimension"
			}
		}
		if rangeIndex == 2 {
			switch row[1].text {
			case "非思考和思考模式", "仅思考模式", "仅非思考模式":
			default:
				return PriceSyncQuote{}, "unknown Beijing inference mode"
			}
		}
		input, ok := officialAliyunTextAmount(row[inputIndex].text)
		if !ok {
			return PriceSyncQuote{}, "Alibaba text SKU has missing or invalid CNY input amount"
		}
		output, ok := officialAliyunTextAmount(row[outputIndex].text)
		if !ok {
			return PriceSyncQuote{}, "Alibaba text SKU has missing or invalid CNY output amount"
		}
		if thinkingOutputIndex >= 0 {
			thinking, thinkingOK := officialAliyunTextAmount(row[thinkingOutputIndex].text)
			if !thinkingOK || thinking != output {
				return PriceSyncQuote{}, "Alibaba text SKU has different non-thinking and thinking output prices"
			}
		}
		rates := map[string]float64{"input_cost_per_token": input, "output_cost_per_token": output}
		if rangeIndex >= 0 {
			lower, upper, rangeOK := officialAliyunTextRange(row[rangeIndex].text)
			if !rangeOK || lower != previousUpper {
				return PriceSyncQuote{}, "Alibaba text SKU has invalid or non-contiguous input-token tiers"
			}
			previousUpper = upper
			if i > 0 {
				tiers = append(tiers, PriceSyncTier{Threshold: lower, Rates: rates})
				continue
			}
		}
		base = rates
	}
	quote := officialQuote(model, "alibaba", "CNY", "token", base)
	quote.Tiers = tiers
	return quote, ""
}
