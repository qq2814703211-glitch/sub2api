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

type aliyunTextSchema struct {
	headers [][]string
	mode    int   // column holding 模式, or -1 when the table has no such column
	span    int   // column holding 单次请求的输入Token数/范围, or -1 for a single tariff
	input   int   // column holding 输入单价（每百万Token）
	outputs []int // non-thinking output column, plus the thinking column when split
}

type aliyunTextFamily struct {
	heading string
	schemas []aliyunTextSchema
	models  []string
}

// One tariff row per documented Beijing text SKU. A listed model that the
// captured table stops publishing gets a per-SKU diagnostic, so this list is
// the document contract, not an optimisation.
var officialAliyunTextFamilies = []aliyunTextFamily{
	{"千问Max", []aliyunTextSchema{aliyunModeTextSchema}, []string{
		"qwen4-max", "qwen3.8-max", "qwen3.8-max-0902", "qwen3.7-max",
		"qwen3.7-max-2026-06-08", "qwen3.7-max-2026-05-20",
		"qwen3.7-max-preview", "qwen3.7-max-2026-05-17", "qwen-max",
		// Tracked but absent from the Beijing table; officialAliyunGaps carries
		// the per-SKU reason it cannot be published.
		"qwen3-max",
	}},
	{"千问Plus", []aliyunTextSchema{aliyunSplitOutputTextSchema, aliyunArchivedTextSchema}, []string{
		"qwen3.7-plus", "qwen3.7-plus-2026-05-26", "qwen3.6-plus", "qwen3.6-plus-2026-04-02",
		"qwen3.5-plus", "qwen3.5-plus-2026-04-20", "qwen3.5-plus-2026-02-15",
		"qwen-plus", "qwen-plus-latest", "qwen-plus-2025-12-01", "qwen-plus-2025-07-14",
		"qwen-plus-2025-04-28", "qwen-plus-2025-01-25", "qwen-plus-2025-01-12",
		"qwen-plus-2024-12-20",
	}},
	{"千问Flash", []aliyunTextSchema{aliyunModeTextSchema}, []string{
		"qwen3.8-flash", "qwen3.7-flash", "qwen3.7-flash-2026-07-15",
		"qwen3.6-flash", "qwen3.6-flash-2026-04-16", "qwen3.5-flash",
		"qwen3.5-flash-2026-02-23", "qwen-flash", "qwen-flash-2025-07-28",
	}},
	{"千问Long", []aliyunTextSchema{aliyunFlatTextSchema}, []string{"qwen-long"}},
	{"Qwen3.8", []aliyunTextSchema{aliyunModeTextSchema}, []string{"qwen3.8-2.4t-a95b", "qwen3.8-27b"}},
	{"千问VL", []aliyunTextSchema{aliyunModeTextSchema}, []string{"qwen3-vl-plus"}},
	{"千问OCR", []aliyunTextSchema{aliyunFlatTextSchema}, []string{
		"qwen3.5-ocr", "qwen-vl-ocr", "qwen-vl-ocr-2025-11-20", "qwen-vl-ocr-2024-10-28",
	}},
	{"千问Coder", []aliyunTextSchema{aliyunCoderTextSchema}, []string{
		"qwen3-coder-flash", "qwen3-coder-flash-2025-07-28",
	}},
	{"千问翻译模型", []aliyunTextSchema{aliyunFlatTextSchema}, []string{
		"qwen-mt-plus", "qwen-mt-flash", "qwen-mt-lite",
	}},
	{"千问数据挖掘模型", []aliyunTextSchema{aliyunFlatTextSchema}, []string{"qwen-doc-turbo"}},
	{"千问深入研究模型", []aliyunTextSchema{aliyunFlatTextSchema}, []string{
		"qwen-deep-research", "qwen-deep-research-2025-12-15",
	}},
	{"通义晓蜜对话分析模型", []aliyunTextSchema{aliyunFlatTextSchema}, []string{
		"tongyi-xiaomi-analysis-flash", "tongyi-xiaomi-analysis-pro",
	}},
	{"Qwen3.6", []aliyunTextSchema{aliyunSplitOutputTextSchema}, []string{"qwen3.6-35b-a3b", "qwen3.6-27b"}},
	{"Qwen3.5", []aliyunTextSchema{aliyunSplitOutputTextSchema}, []string{
		"qwen3.5-397b-a17b", "qwen3.5-122b-a10b", "qwen3.5-27b", "qwen3.5-35b-a3b",
	}},
	{"意图理解", []aliyunTextSchema{aliyunFlatTextSchema}, []string{"tongyi-intent-detect-v3"}},
	{"角色扮演", []aliyunTextSchema{aliyunFlatTextSchema}, []string{
		"qwen-plus-character", "qwen-flash-character", "qwen-flash-character-2026-02-26",
	}},
	{"界面交互", []aliyunTextSchema{aliyunFlatTextSchema}, []string{"gui-plus", "gui-plus-2026-02-26"}},
}

const aliyunUnlisted = "expected gap: no exact Beijing tariff row for "

// A Beijing text section whose table bills something the managed token tariff
// has no field for still needs a per-SKU diagnosis; dropping the SKU silently
// is the defect these entries exist to prevent.
const aliyunMultimodalInputGap = "expected gap: Alibaba prices this Beijing row per input modality (it has several separate input columns); the managed token tariff has one input rate"
const aliyunMultimodalRealtimeGap = "expected gap: Alibaba prices this Beijing realtime row per input and per output modality (several separate columns); the managed token tariff has one input and one output rate"
const aliyunFreeTrialGap = "expected gap: Alibaba publishes this Beijing row as free-trial only (no metered CNY rate); there is nothing to bill"
const aliyunPerCharacterGap = "expected gap: Alibaba bills this Beijing row per 10,000 characters, not per token; the managed token tariff cannot represent it"
const aliyunInputOnlyGap = "expected gap: Alibaba publishes only an input rate for this Beijing row; a quote without an output rate would misbill output tokens"

var officialAliyunGaps = map[string]string{
	"qwen3-max":                 aliyunUnlisted + "qwen3-max; no documented same-price alias",
	"qwen-image-3.0":            "Alibaba prices both input and output images; the single output-image mode cannot represent the complete quote",
	"qwen-image-3.0-pro":        "Alibaba prices both input and output images and different output resolutions; the single output-image mode cannot represent the complete quote",
	"happyoyster-1.0-adventure": "Alibaba lists mixed world-create per-request and experience per-second charges; one billing mode cannot represent the complete quote",

	"qwen3.5-omni-plus":                      aliyunMultimodalInputGap,
	"qwen3.5-omni-plus-2026-03-15":           aliyunMultimodalInputGap,
	"qwen3.5-omni-flash":                     aliyunMultimodalInputGap,
	"qwen3.5-omni-flash-2026-03-15":          aliyunMultimodalInputGap,
	"qwen3-omni-flash":                       aliyunMultimodalInputGap,
	"qwen3.8-omni-flash":                     aliyunUnlisted + "qwen3.8-omni-flash; Alibaba publishes only the realtime variant under Beijing 千问Omni",
	"qwen3.8-omni-flash-realtime":            aliyunMultimodalRealtimeGap,
	"qwen3.5-omni-plus-realtime":             aliyunMultimodalRealtimeGap,
	"qwen3.5-omni-plus-realtime-2026-03-15":  aliyunMultimodalRealtimeGap,
	"qwen3.5-omni-flash-realtime":            aliyunMultimodalRealtimeGap,
	"qwen3.5-omni-flash-realtime-2026-03-15": aliyunMultimodalRealtimeGap,
	"qwen3-omni-flash-realtime-2025-09-15":   aliyunMultimodalRealtimeGap,
	"qwen-mt-uni":                            aliyunMultimodalInputGap,

	"qwen-audio-turbo":        aliyunFreeTrialGap,
	"qwen-audio-turbo-latest": aliyunFreeTrialGap,
	"qwen2-audio-instruct":    aliyunFreeTrialGap,
	"qwen-audio-chat":         aliyunFreeTrialGap,
	"decision-model-preview":  aliyunUnlisted + "decision-model-preview; the row is limited-time free with no metered rate",
	"decision-model":          aliyunInputOnlyGap,
	"qwen3-tts-flash":         aliyunPerCharacterGap,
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
	// An absent cache document is a sub-source outage: the rules it would carry
	// are unknown, which is not evidence against any SKU's tariff.
	policy := aliyunCachePolicy{unavailable: len(cache) == 0, explicit: parseAliyunCacheMode(string(cache), "显式缓存", true), implicit: parseAliyunCacheMode(string(cache), "隐式缓存", false)}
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
		for model, problem := range familyProblems {
			// A declared gap states exactly why this SKU has no publishable
			// Beijing row; a generic row lookup cannot supersede it.
			if _, declared := officialAliyunGaps[model]; declared {
				continue
			}
			problems[model] = problem
		}
	}
	if _, declared := officialAliyunGaps[aliyunOmniSKU]; !declared {
		if q, err := officialAliyunOmniQuote(doc, sections["千问Omni"], policy); err != nil {
			problems[aliyunOmniSKU] = err.Error()
		} else {
			quotes[aliyunOmniSKU] = q
		}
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
					// strings.Builder.WriteByte always returns a nil error.
					_ = cellText.WriteByte(' ')
				}
			case "blockquote":
				// A note attached to a SKU (e.g. 通义晓蜜's cache discount) is
				// rendered as a blockquote; keep the Markdown "> " annotation
				// separator the other rows use, so the cell reads
				// "<SKU> > <note>" and the SKU id stays the first token.
				if cell != nil {
					_, _ = cellText.WriteString(" > ")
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
				_ = cellText.WriteByte(' ')
			}
		case html.TextToken:
			if cell != nil {
				_, _ = cellText.Write(z.Text())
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
				return nil, fmt.Errorf("beijing row %d exceeds schema width or span bounds", r+1)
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
	aliyunModelHeader       = "模型 ID（Model ID）"
	aliyunModeHeader        = "模式"
	aliyunSpanCountHeader   = "单次请求的输入Token数"
	aliyunSpanRangeHeader   = "单次请求的输入Token范围"
	aliyunInputHeader       = "输入单价（每百万Token）"
	aliyunOutputHeader      = "输出单价（每百万Token）"
	aliyunPlainOutHeader    = "非思考模式"
	aliyunThinkingOutHeader = "思考模式（思维链+回答）"
	aliyunQuotaHeader       = "免费额度[（注）](/zh/model-studio/new-free-quota#977b13081ab56) 有效期：自开通百炼/模型发布/申请通过之日起90天内（以较晚者为准）"
	// 更多模型 repeats the same tariff columns as a flat table.
	aliyunFlatSpan = "无阶梯计价"
)

// Each Beijing text table shape gets its own column contract; the models of a
// heading may be spread over several tables (tiered + 更多模型).
var (
	aliyunModeTextSchema = aliyunTextSchema{
		headers: [][]string{{aliyunModelHeader, aliyunModeHeader, aliyunSpanCountHeader, aliyunInputHeader, aliyunOutputHeader, aliyunQuotaHeader}},
		mode:    1, span: 2, input: 3, outputs: []int{4},
	}
	aliyunSplitOutputTextSchema = aliyunTextSchema{
		headers: [][]string{
			{aliyunModelHeader, aliyunSpanRangeHeader, aliyunInputHeader, aliyunOutputHeader, aliyunOutputHeader, aliyunQuotaHeader},
			{aliyunModelHeader, aliyunSpanRangeHeader, aliyunInputHeader, aliyunPlainOutHeader, aliyunThinkingOutHeader, aliyunQuotaHeader},
		},
		mode: -1, span: 1, input: 2, outputs: []int{3, 4},
	}
	aliyunArchivedTextSchema = aliyunTextSchema{
		headers: [][]string{{aliyunModelHeader, aliyunSpanRangeHeader, aliyunInputHeader, aliyunOutputHeader, aliyunQuotaHeader}},
		mode:    -1, span: 1, input: 2, outputs: []int{3},
	}
	aliyunFlatTextSchema = aliyunTextSchema{
		headers: [][]string{{aliyunModelHeader, aliyunInputHeader, aliyunOutputHeader, aliyunQuotaHeader}},
		mode:    -1, span: -1, input: 1, outputs: []int{2},
	}
	// 千问Coder prices tiers by request size but publishes no inference-mode
	// column; the mode column is the only difference from aliyunModeTextSchema.
	aliyunCoderTextSchema = aliyunTextSchema{
		headers: [][]string{{aliyunModelHeader, aliyunSpanCountHeader, aliyunInputHeader, aliyunOutputHeader, aliyunQuotaHeader}},
		mode:    -1, span: 1, input: 2, outputs: []int{3},
	}
)

// The document splits the thinking-chain output into a sub-column of its own
// on some tables; that suffix describes the column, not a different tariff.
func officialAliyunHeaderLabel(raw string) string {
	label, _, _ := strings.Cut(raw, " > ")
	return strings.TrimSpace(label)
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
			if cell == nil || !cell.header {
				return false
			}
			// The quota column carries a doc-anchor link whose id changes
			// between revisions; the stable contract is its leading label.
			if c == len(header)-1 && strings.HasPrefix(label, "免费额度") {
				if !strings.HasPrefix(cell.text, "免费额度") {
					return false
				}
				continue
			}
			if officialAliyunHeaderLabel(cell.text) != officialAliyunHeaderLabel(label) {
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

func officialAliyunTextSectionQuotes(sections []string, family aliyunTextFamily, policy aliyunCachePolicy) (map[string]PriceSyncQuote, map[string]string) {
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
	matches := make(map[string][][]*officialAliyunRichCell)
	matched := make(map[string]int)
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
		if len(candidates) == 0 {
			// Still prove the heading publishes a recognizable tariff table, so
			// an absent SKU is reported as unlisted rather than a broken table.
			for _, schema := range family.schemas {
				if grid, err := officialAliyunExpandRichTable(table, len(schema.headers[0])); err == nil && officialAliyunTextHeaderOK(grid, schema.headers) {
					schemaSeen = true
					break
				}
			}
			continue
		}
		tariff := false
		for si, schema := range family.schemas {
			grid, err := officialAliyunExpandRichTable(table, len(schema.headers[0]))
			if err != nil || !officialAliyunTextHeaderOK(grid, schema.headers) {
				continue
			}
			tariff = true
			for _, row := range grid[len(schema.headers):] {
				id, _, _ := strings.Cut(row[0].text, " ")
				if !candidates[id] {
					continue
				}
				// Two tables billing the same SKU under different column
				// contracts cannot both describe its whole tariff.
				if prior, ok := matched[id]; ok && prior != si {
					problems[id] = "ambiguous Beijing " + family.heading + " tariff tables"
					continue
				}
				matched[id] = si
				matches[id] = append(matches[id], row)
			}
			break
		}
		if !tariff {
			for id := range candidates {
				problems[id] = "malformed Beijing " + family.heading + " table columns or spans"
			}
			continue
		}
		schemaSeen = true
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
		quote, problem := officialAliyunTextSchemaQuote(model, family.schemas[matched[model]], rows)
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

// officialAliyunTextQuote keeps the schema-free entry point for the negative
// controls: it picks the column contract that the row width allows.
func officialAliyunTextQuote(model, heading string, rows [][]*officialAliyunRichCell) (PriceSyncQuote, string) {
	for _, family := range officialAliyunTextFamilies {
		if family.heading != heading {
			continue
		}
		for _, schema := range family.schemas {
			if len(rows) > 0 && len(rows[0]) == len(schema.headers[0]) {
				return officialAliyunTextSchemaQuote(model, schema, rows)
			}
		}
	}
	return PriceSyncQuote{}, "missing or unexpected Beijing tariff column"
}

func officialAliyunTextSchemaQuote(model string, schema aliyunTextSchema, rows [][]*officialAliyunRichCell) (PriceSyncQuote, string) {
	width := len(schema.headers[0])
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
			if cell.header || cell.colspan != 1 || (cell.rowspan != 1 && c != 0 && c != len(row)-1 && c != schema.mode) {
				return PriceSyncQuote{}, "unexpected header or merged Beijing tariff dimension"
			}
		}
		if schema.mode >= 0 {
			switch row[schema.mode].text {
			case "非思考和思考模式", "仅思考模式", "仅非思考模式":
			default:
				return PriceSyncQuote{}, "unknown Beijing inference mode"
			}
		}
		input, ok := officialAliyunTextAmount(row[schema.input].text)
		if !ok {
			return PriceSyncQuote{}, "Alibaba text SKU has missing or invalid CNY input amount"
		}
		output, ok := officialAliyunTextAmount(row[schema.outputs[0]].text)
		if !ok {
			return PriceSyncQuote{}, "Alibaba text SKU has missing or invalid CNY output amount"
		}
		if len(schema.outputs) == 2 {
			thinkingRaw := strings.TrimSpace(row[schema.outputs[1]].text)
			thinking, thinkingOK := officialAliyunTextAmount(thinkingRaw)
			switch {
			case !thinkingOK:
				// A column we cannot read is a broken capture, not a statement
				// about the tariff. It must never retire a published quote.
				return PriceSyncQuote{}, "Alibaba text SKU has missing or invalid CNY thinking-mode output amount"
			case thinking != output:
				// Two valid, unequal amounts are a definitive first-party
				// conflict: the managed tariff has one output rate, and the
				// row proves the previously published single rate is wrong for
				// at least one of the two modes. Name both amounts so the
				// publisher can retire the stale projection instead of
				// continuing to bill it.
				return PriceSyncQuote{}, fmt.Sprintf(
					"expected gap: Beijing %s non-thinking and thinking output prices differ (verified CNY/MTok: non-thinking %.12g, thinking %.12g); the managed token tariff has one output rate",
					model, output*officialMillion, thinking*officialMillion)
			}
		}
		rates := map[string]float64{"input_cost_per_token": input, "output_cost_per_token": output}
		switch {
		case schema.span < 0:
			// A table without a token range prices exactly one flat tariff.
			if len(rows) != 1 {
				return PriceSyncQuote{}, "ambiguous Beijing flat tariff rows"
			}
		case strings.TrimSpace(row[schema.span].text) == aliyunFlatSpan:
			// 无阶梯计价 marks the one flat row inside a tiered table.
			if len(rows) != 1 {
				return PriceSyncQuote{}, "ambiguous Beijing flat tariff rows"
			}
		default:
			lower, upper, rangeOK := officialAliyunTextRange(row[schema.span].text)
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
