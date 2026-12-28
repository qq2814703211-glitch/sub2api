package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"go.uber.org/zap"
)

var (
	// aboveTierPricePattern 匹配 LiteLLM 长上下文绝对价字段名
	// （input_cost_per_token_above_272k_tokens / output_cost_per_token_above_200k_tokens 等）。
	// 带 _flex/_priority 服务档后缀的变体与 cache 侧字段不参与阈值/倍率折算。
	aboveTierPricePattern = regexp.MustCompile(`^(input|output)_cost_per_token_above_(\d+)k_tokens$`)
	// cacheTierPricePattern 匹配 cache 侧的长上下文绝对价字段名
	// （cache_creation_input_token_cost_above_200k_tokens、cache_read_input_token_cost_above_272k_tokens_priority、
	// cache_creation_input_token_cost_above_1hr_above_200k_tokens 等）。
	// 组 1 为基础价字段名主干，组 2 为 1h 缓存时长段（可为空），组 3 为服务档后缀（可为空）。
	cacheTierPricePattern = regexp.MustCompile(`^(cache_(?:creation|read)_input_token_cost)(_above_1hr)?_above_\d+k_tokens((?:_[a-z]+)?)$`)
	// Official GPT Image 2.5 token rates (2026-09-08):
	// https://developers.openai.com/api/docs/pricing#image-generation-models
	openAIGPTImage25FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:       5e-06,
		CacheReadInputTokenCost: 1.25e-06,
		InputCostPerImageToken:  8e-06, CacheReadInputImageTokenCost: 2e-06,
		OutputCostPerImageToken: 3e-05,
		LiteLLMProvider:         "openai",
		Mode:                    "image_generation",
		SupportsPromptCaching:   true,
	}
	openAIGPT54FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:       2.5e-06, // $2.5 per MTok
		OutputCostPerToken:      1.5e-05, // $15 per MTok
		CacheReadInputTokenCost: 2.5e-07, // $0.25 per MTok
		LiteLLMProvider:         "openai",
		Mode:                    "chat",
		SupportsPromptCaching:   true,
	}
	openAIGPT6AstraFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   1e-05,
		InputCostPerTokenPriority:           2e-05,
		OutputCostPerToken:                  5e-05,
		OutputCostPerTokenPriority:          1e-04,
		CacheCreationInputTokenCost:         1.25e-05,
		CacheCreationInputTokenCostPriority: 2.5e-05,
		CacheReadInputTokenCost:             1e-06,
		CacheReadInputTokenCostPriority:     2e-06,
		LongContextInputTokenThreshold:      272_000,
		LongContextInputCostMultiplier:      2,
		LongContextOutputCostMultiplier:     1.5,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT61TerraFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   1e-6,
		InputCostPerTokenPriority:           2e-6,
		OutputCostPerToken:                  5e-6,
		OutputCostPerTokenPriority:          10e-6,
		CacheCreationInputTokenCost:         1.25e-6,
		CacheCreationInputTokenCostPriority: 2.5e-6,
		CacheReadInputTokenCost:             0.05e-6,
		CacheReadInputTokenCostPriority:     0.1e-6,
		LongContextInputTokenThreshold:      272_000,
		LongContextInputCostMultiplier:      2,
		LongContextOutputCostMultiplier:     1.5,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT62AstraFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   8e-6,
		InputCostPerTokenPriority:           16e-6,
		OutputCostPerToken:                  40e-6,
		OutputCostPerTokenPriority:          80e-6,
		CacheCreationInputTokenCost:         10e-6,
		CacheCreationInputTokenCostPriority: 20e-6,
		CacheReadInputTokenCost:             0.4e-6,
		CacheReadInputTokenCostPriority:     0.8e-6,
		LongContextInputTokenThreshold:      272_000,
		LongContextInputCostMultiplier:      2,
		LongContextOutputCostMultiplier:     1.5,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT61SolFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   2e-6,
		InputCostPerTokenPriority:           4e-6,
		OutputCostPerToken:                  10e-6,
		OutputCostPerTokenPriority:          20e-6,
		CacheCreationInputTokenCost:         2.5e-6,
		CacheCreationInputTokenCostPriority: 5e-6,
		CacheReadInputTokenCost:             0.1e-6,
		CacheReadInputTokenCostPriority:     0.2e-6,
		LongContextInputTokenThreshold:      272_000,
		LongContextInputCostMultiplier:      2,
		LongContextOutputCostMultiplier:     1.5,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT6SolFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   2e-6,
		InputCostPerTokenPriority:           4e-6,
		OutputCostPerToken:                  10e-6,
		OutputCostPerTokenPriority:          20e-6,
		CacheCreationInputTokenCost:         2.5e-6,
		CacheCreationInputTokenCostPriority: 5e-6,
		CacheReadInputTokenCost:             0.2e-6,
		CacheReadInputTokenCostPriority:     0.4e-6,
		LongContextInputTokenThreshold:      272_000,
		LongContextInputCostMultiplier:      2,
		LongContextOutputCostMultiplier:     1.5,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT6LunaFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   0.1e-6,
		InputCostPerTokenPriority:           0.2e-6,
		OutputCostPerToken:                  0.5e-6,
		OutputCostPerTokenPriority:          1e-6,
		CacheCreationInputTokenCost:         0.125e-6,
		CacheCreationInputTokenCostPriority: 0.25e-6,
		CacheReadInputTokenCost:             0.01e-6,
		CacheReadInputTokenCostPriority:     0.02e-6,
		LongContextInputTokenThreshold:      272_000,
		LongContextInputCostMultiplier:      2,
		LongContextOutputCostMultiplier:     1.5,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	// Fable/Mythos 5.2 share the official price card, including both cache TTLs:
	// https://platform.claude.com/docs/en/about-claude/pricing
	claude52FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken: 8e-6, OutputCostPerToken: 40e-6,
		CacheCreationInputTokenCost: 10e-6, CacheCreationInputTokenCostAbove1hr: 16e-6,
		CacheReadInputTokenCost: 0.2e-6,
		LiteLLMProvider:         "anthropic", Mode: "chat", SupportsPromptCaching: true,
	}
	claudeOpus55FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken: 4e-6, OutputCostPerToken: 20e-6,
		CacheCreationInputTokenCost: 5e-6, CacheCreationInputTokenCostAbove1hr: 8e-6,
		CacheReadInputTokenCost:   0.2e-6,
		InputCostPerTokenPriority: 8e-6, OutputCostPerTokenPriority: 40e-6,
		CacheCreationInputTokenCostPriority: 10e-6, CacheReadInputTokenCostPriority: 0.4e-6,
		SupportsServiceTier: true, LiteLLMProvider: "anthropic", Mode: "chat", SupportsPromptCaching: true,
	}
	claudeSonnet55FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken: 2e-6, OutputCostPerToken: 10e-6,
		CacheCreationInputTokenCost: 2.5e-6, CacheCreationInputTokenCostAbove1hr: 4e-6,
		CacheReadInputTokenCost: 0.1e-6,
		LiteLLMProvider:         "anthropic", Mode: "chat", SupportsPromptCaching: true,
	}
	claudeHaiku55FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken: 1e-7, OutputCostPerToken: 5e-7,
		CacheCreationInputTokenCost: 1.25e-7, CacheCreationInputTokenCostAbove1hr: 2e-7,
		CacheReadInputTokenCost:        1e-8,
		LongContextInputTokenThreshold: 100000,
		LongContextInputCostMultiplier: 5, LongContextOutputCostMultiplier: 5,
		LiteLLMProvider: "anthropic", Mode: "chat", SupportsPromptCaching: true,
	}
	openAIGPT56SolFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   5e-06,
		InputCostPerTokenPriority:           1e-05,
		OutputCostPerToken:                  3e-05,
		OutputCostPerTokenPriority:          6e-05,
		CacheCreationInputTokenCost:         6.25e-06,
		CacheCreationInputTokenCostPriority: 1.25e-05,
		CacheReadInputTokenCost:             5e-07,
		CacheReadInputTokenCostPriority:     1e-06,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT56TerraFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   2e-06,
		InputCostPerTokenPriority:           4e-06,
		OutputCostPerToken:                  1.2e-05,
		OutputCostPerTokenPriority:          2.4e-05,
		CacheCreationInputTokenCost:         2.5e-06,
		CacheCreationInputTokenCostPriority: 5e-06,
		CacheReadInputTokenCost:             2e-07,
		CacheReadInputTokenCostPriority:     4e-07,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT56LunaFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   2e-07,
		InputCostPerTokenPriority:           4e-07,
		OutputCostPerToken:                  1.2e-06,
		OutputCostPerTokenPriority:          2.4e-06,
		CacheCreationInputTokenCost:         2.5e-07,
		CacheCreationInputTokenCostPriority: 5e-07,
		CacheReadInputTokenCost:             2e-08,
		CacheReadInputTokenCostPriority:     4e-08,
		SupportsServiceTier:                 true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
		SupportsPromptCaching:               true,
	}
	openAIGPT54MiniFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:       7.5e-07,
		OutputCostPerToken:      4.5e-06,
		CacheReadInputTokenCost: 7.5e-08,
		LiteLLMProvider:         "openai",
		Mode:                    "chat",
		SupportsPromptCaching:   true,
	}
	openAIGPT54NanoFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:       2e-07,
		OutputCostPerToken:      1.25e-06,
		CacheReadInputTokenCost: 2e-08,
		LiteLLMProvider:         "openai",
		Mode:                    "chat",
		SupportsPromptCaching:   true,
	}
	// GPT-5.5 有自己的官方价（$5/$30 per MTok，Fast 为标准价 2.5 倍），
	// 与 BillingService.fallbackPrices["gpt-5.5"] 同一口径。旧实现在目录缺行时
	// 让 gpt-5.5* 落回 GPT-5.4 的 $2.5/$15 卡片（GC320D04）。
	openAIGPT55FallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:                   5e-06,
		InputCostPerTokenPriority:           12.5e-06,
		OutputCostPerToken:                  30e-06,
		OutputCostPerTokenPriority:          75e-06,
		CacheCreationInputTokenCost:         5e-06,
		CacheCreationInputTokenCostPriority: 12.5e-06,
		CacheReadInputTokenCost:             0.5e-06,
		CacheReadInputTokenCostPriority:     1.25e-06,
		SupportsServiceTier:                 true,
		SupportsPromptCaching:               true,
		LiteLLMProvider:                     "openai",
		Mode:                                "chat",
	}
	openAIGPT55ProFallbackPricing = &LiteLLMModelPricing{
		InputCostPerToken:           30e-06,
		OutputCostPerToken:          180e-06,
		CacheCreationInputTokenCost: 30e-06,
		CacheReadInputTokenCost:     30e-06,
		SupportsPromptCaching:       true,
		LiteLLMProvider:             "openai",
		Mode:                        "chat",
	}
)

// tokenPriceOverrides tracks explicit nonnegative rates from pricing.override_file.
// Keep this provenance with the parsed card so billing never rereads the file.
type tokenPriceOverrides struct {
	input, output, cacheRead     bool
	cacheWrite30m, cacheWrite12h bool
}

// LiteLLMModelPricing LiteLLM价格数据结构
// 只保留我们需要的字段，使用指针来处理可能缺失的值
type LiteLLMModelPricing struct {
	aliasTarget      string // Final catalog key for model-specific billing policies.
	aliasBase        *catalogAliasTarget
	rowIdentity      catalogRowIdentity
	GloryBillingMode BillingMode `json:"glory_billing_mode,omitempty"`
	// UnitPrice belongs only to this exact catalog SKU. Nil means missing, zero is free.
	unitPrice                           *float64
	tariff                              *priceSyncTariff
	CacheCreationInputTokenCostExplicit bool `json:"-"`
	priceOverrides                      tokenPriceOverrides
	InputCostPerToken                   float64 `json:"input_cost_per_token"`
	InputCostPerTokenPriority           float64 `json:"input_cost_per_token_priority"`
	OutputCostPerToken                  float64 `json:"output_cost_per_token"`
	OutputCostPerTokenPriority          float64 `json:"output_cost_per_token_priority"`
	CacheCreationInputTokenCost         float64 `json:"cache_creation_input_token_cost"`
	CacheCreationInputTokenCostPriority float64 `json:"cache_creation_input_token_cost_priority"`
	CacheCreationInputTokenCostAbove1hr float64 `json:"cache_creation_input_token_cost_above_1hr"`
	CacheReadInputTokenCost             float64 `json:"cache_read_input_token_cost"`
	CacheReadInputTokenCostPriority     float64 `json:"cache_read_input_token_cost_priority"`
	LongContextInputTokenThreshold      int     `json:"long_context_input_token_threshold,omitempty"`
	LongContextInputCostMultiplier      float64 `json:"long_context_input_cost_multiplier,omitempty"`
	LongContextOutputCostMultiplier     float64 `json:"long_context_output_cost_multiplier,omitempty"`
	SupportsServiceTier                 bool    `json:"supports_service_tier"`
	LiteLLMProvider                     string  `json:"litellm_provider"`
	Mode                                string  `json:"mode"`
	SupportsPromptCaching               bool    `json:"supports_prompt_caching"`
	OutputCostPerImage                  float64 `json:"output_cost_per_image"`       // 图片生成模型每张图片价格
	OutputCostPerImageToken             float64 `json:"output_cost_per_image_token"` // 图片输出 token 价格
	InputCostPerImageToken              float64 `json:"input_cost_per_image_token"`  // 图片输入 token 价格（如 gpt-image-2 图片编辑）
	CacheReadInputImageTokenCost        float64 `json:"cache_read_input_image_token_cost"`

	// Exact OpenAI write lifetimes; nil is unquoted, not free.
	CacheCreationInputTokenCost30m *float64 `json:"cache_creation_input_token_cost_30m,omitempty"`
	CacheCreationInputTokenCost12h *float64 `json:"cache_creation_input_token_cost_12h,omitempty"`

	// CacheStorageCostPerTokenPerHour 显式上下文缓存存储单价（每 token 每小时，USD），一般由定价覆盖文件提供，
	// 配置后优先于内置价（见 BillingService.CacheStoragePricePerTokenHour）。
	CacheStorageCostPerTokenPerHour float64 `json:"cache_storage_cost_per_token_per_hour"`

	// TokenPricingAbsent 表示源数据中 input/output token 价格均缺失（仅有图片价）。
	// 此类条目只可用于图片计费，token 计费必须回退到 fallback 或 fail-closed，
	// 否则 token 流量会被按 $0 计费。零值（false）表示条目具备 token 价格。
	TokenPricingAbsent bool `json:"-"`

	// CNYOfficial 标记该条目的 token 价格来自「官方人民币牌价」口径
	// （basellm/llm-metadata 的 CNY 分支，数字照搬官方人民币价，
	// 单位按每百万 token 折算成每 token 存放）。
	//
	// 置位后计费侧必须尊重这些值，不得被 applyModelSpecificPricingPolicyEx 里
	// 「DeepSeek 一律强制回官方低谷美元价」的兜底改写 —— 否则人民币价写进覆盖层
	// 也会在计费时被静默吞掉。该标记只在同步写入人民币价时置位，
	// 运营手配价与美元目录价都不会带上它。
	CNYOfficial bool `json:"cny_official,omitempty"`

	// legacyQuarantine is a non-empty reason when a legacy automatic price is
	// proven to be a USD estimate and must not settle as CNY. It is parsed from
	// V2-owned metadata and never inferred from the numbers themselves.
	legacyQuarantine string `json:"-"`

	// ratePresence 记录源条目里哪些 token 价字段真的出现过。数值 0 既可能是
	// 「显式免费」也可能是「该字段不存在」，只有源字段是否出现才能区分；
	// 展示侧据此把显式 0 展成 0，而不是当成缺项吞掉。
	ratePresence catalogRatePresence
}

// catalogRatePresence 是目录行 token 价字段的出现位图。
type catalogRatePresence uint8

const (
	presenceInputToken catalogRatePresence = 1 << iota
	presenceOutputToken
	presenceCacheRead
	presenceCacheWrite
)

func (p catalogRatePresence) has(f catalogRatePresence) bool { return p&f != 0 }

// PricingRemoteClient 远程价格数据获取接口
type PricingRemoteClient interface {
	FetchPricingJSON(ctx context.Context, url string) ([]byte, error)
	FetchHashText(ctx context.Context, url string) (string, error)
}

// LiteLLMRawEntry 用于解析原始JSON数据
type LiteLLMRawEntry struct {
	AliasOf string `json:"alias_of,omitempty"`
	// Keep optional provenance opaque to the pricing decoder.
	PriceSource      json.RawMessage `json:"glory_price_source"`
	GloryBillingMode BillingMode     `json:"glory_billing_mode"`
	CostPerRequest   *float64        `json:"cost_per_request"`
	CostPerSecond    *float64        `json:"cost_per_second"`
	PriceTiers       json.RawMessage `json:"glory_price_tiers"`
	PriceWindows     json.RawMessage `json:"glory_price_windows"`

	InputCostPerToken                   *float64 `json:"input_cost_per_token"`
	InputCostPerTokenPriority           *float64 `json:"input_cost_per_token_priority"`
	OutputCostPerToken                  *float64 `json:"output_cost_per_token"`
	OutputCostPerTokenPriority          *float64 `json:"output_cost_per_token_priority"`
	CacheCreationInputTokenCost         *float64 `json:"cache_creation_input_token_cost"`
	CacheCreationInputTokenCostPriority *float64 `json:"cache_creation_input_token_cost_priority"`
	CacheCreationInputTokenCostAbove1hr *float64 `json:"cache_creation_input_token_cost_above_1hr"`
	CacheCreationInputTokenCost30m      *float64 `json:"cache_creation_input_token_cost_30m"`
	CacheCreationInputTokenCost12h      *float64 `json:"cache_creation_input_token_cost_12h"`
	CacheReadInputTokenCost             *float64 `json:"cache_read_input_token_cost"`
	CacheReadInputTokenCostPriority     *float64 `json:"cache_read_input_token_cost_priority"`
	LongContextInputTokenThreshold      *int     `json:"long_context_input_token_threshold"`
	LongContextInputCostMultiplier      *float64 `json:"long_context_input_cost_multiplier"`
	LongContextOutputCostMultiplier     *float64 `json:"long_context_output_cost_multiplier"`
	SupportsServiceTier                 bool     `json:"supports_service_tier"`
	LiteLLMProvider                     string   `json:"litellm_provider"`
	Mode                                string   `json:"mode"`
	SupportsPromptCaching               bool     `json:"supports_prompt_caching"`
	OutputCostPerImage                  *float64 `json:"output_cost_per_image"`
	OutputCostPerImageToken             *float64 `json:"output_cost_per_image_token"`
	InputCostPerImageToken              *float64 `json:"input_cost_per_image_token"`
	CacheReadInputImageTokenCost        *float64 `json:"cache_read_input_image_token_cost"`
	CacheStorageCostPerTokenPerHour     *float64 `json:"cache_storage_cost_per_token_per_hour"`

	// CNYOfficial 标记该条目价格来自官方人民币牌价口径（见 LiteLLMModelPricing）。
	CNYOfficial *bool `json:"cny_official"`

	// LegacyPrice is V2 provenance that withholds a legacy automatic price from
	// settlement. It carries no rate and is removed by the next verified render.
	LegacyPrice json.RawMessage `json:"glory_price_legacy"`
}

// PricingService 动态价格服务
type PricingService struct {
	pricePublisher       *ModelPricingSyncService
	privateProjectionDir string
	projectionFault      bool       // under buildMu; only DB replay may clear a failed compensation
	buildMu              sync.Mutex // serialize local catalog rebuilds with V2 activation
	cfg                  *config.Config
	remoteClient         PricingRemoteClient
	mu                   sync.RWMutex
	pricingData          map[string]*LiteLLMModelPricing
	// pricingFold 是 折叠键（去空白 + 全小写）→ pricingData 真实键 的兜底索引。
	// 与 pricingData 在同一个临界区里一起换（见 installCatalogLocked）：目录按
	// 上游真实大小写存放，精确命中优先，折叠只在精确未命中时兜底，这样
	// `MiniMax-M2.1` 与 `minimax-m2.1` 命中同一行价格。
	pricingFold map[string]string
	lastUpdated time.Time
	localHash   string
	// fallback/override 文件在最近一次成功重建时的内容指纹，定时器据此判断是否
	// 需要从本地目录缓存重建叠加层。
	customFilesHash string
	// Publisher sets this with pricingData under mu on activation. A rebuild
	// without a verified publisher head is identified by its file hashes.
	catalogRevision string
	catalogBaseHash string // exact bytes behind the installed view, independent of remote sync state
	// withheldCatalogRows holds SKUs whose published revision proves the base
	// catalog row must not be billed (see priceSyncWithheldCatalogRows). It is
	// applied on every catalog install so a remote refresh or a fallback-layer
	// rebuild cannot resurrect the contradicted row.
	withheldCatalogRows map[string]bool
	nativeCurrency      *nativeCurrencyPricing // installed with the committed catalog under mu

	// 停止信号
	stopCh chan struct{}
	wg     sync.WaitGroup
}

// NewPricingService 创建价格服务
func NewPricingService(cfg *config.Config, remoteClient PricingRemoteClient) *PricingService {
	s := &PricingService{
		cfg:          cfg,
		remoteClient: remoteClient,
		pricingData:  make(map[string]*LiteLLMModelPricing),
		stopCh:       make(chan struct{}),
	}
	return s
}

// Initialize 初始化价格服务
func (s *PricingService) Initialize() error {
	// 确保数据目录存在
	if err := os.MkdirAll(s.cfg.Pricing.DataDir, 0755); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Failed to create data directory: %v", err)
	}

	// 首次加载价格数据
	if err := s.checkAndUpdatePricing(); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Initial load failed, using fallback: %v", err)
		if err := s.useFallbackPricing(); err != nil {
			return fmt.Errorf("failed to load pricing data: %w", err)
		}
	}

	// 启动定时更新
	s.startUpdateScheduler()

	s.mu.RLock()
	modelCount := len(s.pricingData)
	s.mu.RUnlock()
	logger.LegacyPrintf("service.pricing", "[Pricing] Service initialized with %d models", modelCount)
	return nil
}

// Stop 停止价格服务
func (s *PricingService) Stop() {
	if s.pricePublisher != nil {
		s.pricePublisher.Stop()
	}
	close(s.stopCh)
	s.wg.Wait()
	if s.privateProjectionDir != "" {
		_ = os.RemoveAll(s.privateProjectionDir)
	}
	logger.LegacyPrintf("service.pricing", "%s", "[Pricing] Service stopped")
}

// startUpdateScheduler 启动定时调度器：每个周期先做远程目录哈希同步（配置了 remote_url 时），
// 再比对 fallback/override 文件指纹做本地热重载（配置了任一文件时）。两者都未配置则不启动。
func (s *PricingService) startUpdateScheduler() {
	if s == nil || s.cfg == nil {
		return
	}
	remoteEnabled := strings.TrimSpace(s.cfg.Pricing.RemoteURL) != ""
	watchCustom := s.hasCustomPricingFiles()
	if !remoteEnabled {
		logger.LegacyPrintf("service.pricing", "%s", "[Pricing] Remote sync disabled: pricing remote URL is empty")
	}
	if !remoteEnabled && !watchCustom {
		return
	}

	hashInterval := time.Duration(s.cfg.Pricing.HashCheckIntervalMinutes) * time.Minute
	if hashInterval < time.Minute {
		hashInterval = 10 * time.Minute
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(hashInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				if remoteEnabled {
					if err := s.syncWithRemote(); err != nil {
						logger.LegacyPrintf("service.pricing", "[Pricing] Sync failed: %v", err)
					}
				}
				if watchCustom {
					s.reloadIfCustomFilesChanged()
				}
			case <-s.stopCh:
				return
			}
		}
	}()

	logger.LegacyPrintf("service.pricing", "[Pricing] Update scheduler started (check every %v, remote sync=%t, custom file watch=%t)", hashInterval, remoteEnabled, watchCustom)
}

// checkAndUpdatePricing 检查并更新价格数据
func (s *PricingService) checkAndUpdatePricing() error {
	pricingFile := s.getPricingFilePath()

	// 检查本地文件是否存在
	if _, err := os.Stat(pricingFile); os.IsNotExist(err) {
		logger.LegacyPrintf("service.pricing", "%s", "[Pricing] Local pricing file not found, downloading...")
		return s.downloadPricingData()
	}

	// 先加载本地文件（确保服务可用），再检查是否需要更新
	if err := s.loadPricingData(pricingFile); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Failed to load local file, downloading: %v", err)
		return s.downloadPricingData()
	}

	// 如果配置了哈希URL，通过远程哈希检查是否有更新。本地文件已加载，服务已可用，
	// 校验放到后台做：远端慢或不通时不挡启动与监听（fetchRemoteHash 请求挂住时会一直等到客户端超时）。
	if s.cfg.Pricing.HashURL != "" {
		go s.checkRemoteHashOnStartup()
		return nil
	}

	// 没有哈希URL时，基于文件年龄检查
	info, err := os.Stat(pricingFile)
	if err != nil {
		return nil // 已加载本地文件
	}

	fileAge := time.Since(info.ModTime())
	maxAge := time.Duration(s.cfg.Pricing.UpdateIntervalHours) * time.Hour

	if fileAge > maxAge {
		logger.LegacyPrintf("service.pricing", "[Pricing] Local file is %v old, updating...", fileAge.Round(time.Hour))
		if err := s.downloadPricingData(); err != nil {
			logger.LegacyPrintf("service.pricing", "[Pricing] Download failed, using existing file: %v", err)
		}
	}

	return nil
}

// checkRemoteHashOnStartup 启动后在后台比对远程哈希，不同则下载；失败只记日志，沿用已加载的本地文件。
func (s *PricingService) checkRemoteHashOnStartup() {
	remoteHash, err := s.fetchRemoteHash()
	if err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Failed to fetch remote hash on startup: %v", err)
		return
	}

	s.mu.RLock()
	localHash := s.localHash
	s.mu.RUnlock()

	if localHash == "" || remoteHash != localHash {
		logger.LegacyPrintf("service.pricing", "[Pricing] Remote hash differs on startup (local=%s remote=%s), downloading...",
			localHash[:min(8, len(localHash))], remoteHash[:min(8, len(remoteHash))])
		if err := s.downloadPricingData(); err != nil {
			logger.LegacyPrintf("service.pricing", "[Pricing] Download failed, using existing file: %v", err)
		}
	}
}

// syncWithRemote 与远程同步（基于哈希校验）
func (s *PricingService) syncWithRemote() error {
	// 如果配置了哈希URL，从远程获取哈希进行比对
	if s.cfg.Pricing.HashURL != "" {
		remoteHash, err := s.fetchRemoteHash()
		if err != nil {
			logger.LegacyPrintf("service.pricing", "[Pricing] Failed to fetch remote hash: %v", err)
			return nil // 哈希获取失败不影响正常使用
		}

		s.mu.RLock()
		localHash := s.localHash
		s.mu.RUnlock()

		if localHash == "" || remoteHash != localHash {
			logger.LegacyPrintf("service.pricing", "[Pricing] Remote hash differs (local=%s remote=%s), downloading new version...",
				localHash[:min(8, len(localHash))], remoteHash[:min(8, len(remoteHash))])
			return s.downloadPricingData()
		}
		logger.LegacyPrintf("service.pricing", "%s", "[Pricing] Hash check passed, no update needed")
		return nil
	}

	// 没有哈希URL时，基于时间检查
	pricingFile := s.getPricingFilePath()
	info, err := os.Stat(pricingFile)
	if err != nil {
		return s.downloadPricingData()
	}

	fileAge := time.Since(info.ModTime())
	maxAge := time.Duration(s.cfg.Pricing.UpdateIntervalHours) * time.Hour

	if fileAge > maxAge {
		logger.LegacyPrintf("service.pricing", "[Pricing] File is %v old, downloading...", fileAge.Round(time.Hour))
		return s.downloadPricingData()
	}

	return nil
}

// hasCustomPricingFiles 报告是否配置了 fallback/override 任一文件路径（不要求文件存在）。
func (s *PricingService) hasCustomPricingFiles() bool {
	if s == nil || s.cfg == nil {
		return false
	}
	return strings.TrimSpace(s.cfg.Pricing.FallbackFile) != "" || strings.TrimSpace(s.cfg.Pricing.OverrideFile) != ""
}

// customPricingFilesFingerprint 返回 fallback、override 两个文件当前内容的联合 sha256。
// 每个文件以"长度前缀 + 正文"参与计算，不可读的文件按空正文处理；未配置任何文件返回空串。
func (s *PricingService) customPricingFilesFingerprint() string {
	if !s.hasCustomPricingFiles() {
		return ""
	}
	h := sha256.New()
	for _, path := range []string{s.cfg.Pricing.FallbackFile, s.cfg.Pricing.OverrideFile} {
		var body []byte
		if p := strings.TrimSpace(path); p != "" {
			body, _ = os.ReadFile(p)
		}
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(body)))
		_, _ = h.Write(size[:])
		_, _ = h.Write(body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// validateCustomPricingFiles 要求每个已配置且存在的 fallback/override 文件可读且为 JSON
// 对象，任一不满足即返回带路径的错误；文件不存在视为该层为空，属合法状态。
func (s *PricingService) validateCustomPricingFiles() error {
	for _, path := range []string{s.cfg.Pricing.FallbackFile, s.cfg.Pricing.OverrideFile} {
		p := strings.TrimSpace(path)
		if p == "" {
			continue
		}
		body, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(body, &entries); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	return nil
}

// reloadIfCustomFilesChanged 比对 fallback/override 文件指纹，与最近一次重建时不同则从
// 本地目录缓存重建内存数据。文件被删除视为该层清空，照常重建；文件存在但不可读或不是
// JSON 对象时保留当前数据且不更新指纹，下一轮会再次尝试并重复告警。目录正文与远程同步
// 锚点(localHash)不受本路径影响。
func (s *PricingService) reloadIfCustomFilesChanged() {
	fingerprint := s.customPricingFilesFingerprint()
	s.mu.RLock()
	unchanged := fingerprint == s.customFilesHash
	s.mu.RUnlock()
	if unchanged {
		return
	}
	if err := s.reloadCustomPricingLayers(); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Custom pricing file changed but reload failed: %v", err)
	}
}

// reloadCustomPricingLayers 读取本地目录缓存并重新叠加 fallback/override，只替换内存数据
// 与叠加层指纹。
func (s *PricingService) reloadCustomPricingLayers() error {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	if s.projectionFault {
		return fmt.Errorf("price projection awaits database recovery")
	}
	pricingFile := s.getPricingFilePath()
	// 定价层文件可能在读取期间被替换。只有构建前后指纹一致时才提交，
	// 否则丢弃这次混合快照并重试，避免短暂应用不匹配的 fallback/override。
	var data map[string]*LiteLLMModelPricing
	var fingerprint, baseHash string
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if validateErr := s.validateCustomPricingFiles(); validateErr != nil {
			return fmt.Errorf("validate custom pricing files: %w", validateErr)
		}
		before := s.customPricingFilesFingerprint()
		body, readErr := os.ReadFile(pricingFile)
		if readErr != nil {
			return fmt.Errorf("read file failed: %w", readErr)
		}
		data, fingerprint, err = s.buildPricingData(body)
		if err != nil {
			return fmt.Errorf("parse pricing data: %w", err)
		}
		after := s.customPricingFilesFingerprint()
		if validateErr := s.validateCustomPricingFiles(); validateErr != nil {
			return fmt.Errorf("validate custom pricing files: %w", validateErr)
		}
		if before == after && after == fingerprint {
			baseHash = fmt.Sprintf("%x", sha256.Sum256(body))
			break
		}
		if attempt == 2 {
			return fmt.Errorf("custom pricing files changed during reload")
		}
	}

	s.mu.Lock()
	data = s.dropWithheldCatalogRows(data)
	warnDroppedLongContextLadders(s.pricingData, data)
	s.installCatalogLocked(data)
	s.catalogRevision = ""
	s.customFilesHash = fingerprint
	s.catalogBaseHash = baseHash
	s.mu.Unlock()

	logger.LegacyPrintf("service.pricing", "[Pricing] Custom pricing files changed, reloaded %d models from %s", len(data), pricingFile)
	return nil
}

// downloadPricingData 从远程下载价格数据
func (s *PricingService) downloadPricingData() error {
	remoteURL, err := s.validatePricingURL(s.cfg.Pricing.RemoteURL)
	if err != nil {
		return err
	}
	logger.LegacyPrintf("service.pricing", "[Pricing] Downloading from %s", remoteURL)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 获取远程哈希（用于同步锚点，不作为完整性校验）
	var remoteHash string
	if strings.TrimSpace(s.cfg.Pricing.HashURL) != "" {
		remoteHash, err = s.fetchRemoteHash()
		if err != nil {
			logger.LegacyPrintf("service.pricing", "[Pricing] Failed to fetch remote hash (continuing): %v", err)
		}
	}

	body, err := s.remoteClient.FetchPricingJSON(ctx, remoteURL)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}

	// 哈希校验：不匹配时仅告警，不阻止更新
	// 远程哈希文件可能与数据文件不同步（如维护者更新了数据但未更新哈希文件）
	dataHash := sha256.Sum256(body)
	dataHashStr := hex.EncodeToString(dataHash[:])
	if remoteHash != "" && !strings.EqualFold(remoteHash, dataHashStr) {
		logger.LegacyPrintf("service.pricing", "[Pricing] Hash mismatch warning: remote=%s data=%s (hash file may be out of sync)",
			remoteHash[:min(8, len(remoteHash))], dataHashStr[:8])
	}

	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	if s.projectionFault {
		return fmt.Errorf("price projection awaits database recovery")
	}
	data, customFilesHash, err := s.buildPricingData(body)
	if err != nil {
		return fmt.Errorf("parse pricing data: %w", err)
	}

	// 保存到本地文件
	pricingFile := s.getPricingFilePath()
	if err := os.WriteFile(pricingFile, body, 0644); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Failed to save file: %v", err)
	}

	// 只有远程哈希与下载正文一致时才将其作为同步锚点。
	// 不匹配时保留正文哈希，让下一轮同步重试，避免旧数据被误标为最新。
	syncHash := dataHashStr
	if strings.EqualFold(remoteHash, dataHashStr) {
		syncHash = remoteHash
	}
	hashFile := s.getHashFilePath()
	if err := os.WriteFile(hashFile, []byte(syncHash+"\n"), 0644); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Failed to save hash: %v", err)
	}

	// 更新内存数据
	s.mu.Lock()
	data = s.dropWithheldCatalogRows(data)
	warnDroppedLongContextLadders(s.pricingData, data)
	s.installCatalogLocked(data)
	s.catalogRevision = ""
	s.lastUpdated = time.Now()
	s.localHash = syncHash
	s.catalogBaseHash = dataHashStr
	s.customFilesHash = customFilesHash
	s.mu.Unlock()

	logger.LegacyPrintf("service.pricing", "[Pricing] Downloaded %d models successfully", len(data))
	return nil
}

// parsePricingData 解析价格数据（处理各种格式）
func (s *PricingService) parsePricingData(body []byte) (map[string]*LiteLLMModelPricing, error) {
	// 首先解析为 map[string]json.RawMessage
	var rawData map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawData); err != nil {
		return nil, fmt.Errorf("parse raw JSON: %w", err)
	}
	priceOverrides, aliases := s.resolvePricingEntries(rawData)

	result := make(map[string]*LiteLLMModelPricing)
	skipped := 0
	var orphanCacheTiers, lopsidedLadders []string

	for modelName, rawEntry := range rawData {
		// 跳过 sample_spec 等文档条目
		if modelName == "sample_spec" {
			continue
		}

		// 尝试解析每个条目
		var entry LiteLLMRawEntry
		managed := declaresTokenTariff(rawEntry)
		if err := json.Unmarshal(rawEntry, &entry); err != nil {
			if managed {
				return nil, &TariffPriceIssue{modelName, err.Error()}
			}
			skipped++
			continue
		}

		if managed && (entry.InputCostPerToken == nil || entry.OutputCostPerToken == nil) {
			return nil, &TariffPriceIssue{modelName, "managed token tariff requires input_cost_per_token and output_cost_per_token (zero allowed)"}
		}

		// 只保留有有效价格的条目
		if !entry.hasPrice() {
			continue
		}

		pricing := &LiteLLMModelPricing{
			GloryBillingMode:      entry.GloryBillingMode,
			unitPrice:             entry.catalogUnitPrice(),
			priceOverrides:        priceOverrides[modelName],
			LiteLLMProvider:       entry.LiteLLMProvider,
			Mode:                  entry.Mode,
			SupportsPromptCaching: entry.SupportsPromptCaching,
			SupportsServiceTier:   entry.SupportsServiceTier,
			TokenPricingAbsent:    entry.InputCostPerToken == nil && entry.OutputCostPerToken == nil,
		}
		if alias, ok := aliases[modelName]; ok {
			pricing.aliasTarget = alias.canonical
			pricing.aliasBase = alias
		}
		// 记录源字段真实出现过哪些 token 价：显式 0 与缺项在数值上无法区分，
		// 展示侧要按「出现过」把 0 展示成 0，而不是当缺项吞掉。
		var presence catalogRatePresence
		if entry.InputCostPerToken != nil {
			presence |= presenceInputToken
		}
		if entry.OutputCostPerToken != nil {
			presence |= presenceOutputToken
		}
		if entry.CacheReadInputTokenCost != nil {
			presence |= presenceCacheRead
		}
		if entry.CacheCreationInputTokenCost != nil {
			presence |= presenceCacheWrite
		}
		pricing.ratePresence = presence
		pricing.CacheCreationInputTokenCost30m = entry.CacheCreationInputTokenCost30m
		pricing.CacheCreationInputTokenCost12h = entry.CacheCreationInputTokenCost12h

		if managed {
			tariff, err := newPriceSyncTariff(modelName, entry, rawEntry)
			if err != nil {
				return nil, err
			}
			pricing.tariff = tariff
			if pricing.LiteLLMProvider == "" {
				pricing.LiteLLMProvider = qwenPublishedCatalogProvider(modelName, entry)
			}
		}

		if entry.InputCostPerToken != nil {
			pricing.InputCostPerToken = *entry.InputCostPerToken
		}
		if entry.InputCostPerTokenPriority != nil {
			pricing.InputCostPerTokenPriority = *entry.InputCostPerTokenPriority
		}
		if entry.OutputCostPerToken != nil {
			pricing.OutputCostPerToken = *entry.OutputCostPerToken
		}
		if entry.OutputCostPerTokenPriority != nil {
			pricing.OutputCostPerTokenPriority = *entry.OutputCostPerTokenPriority
		}
		if entry.CacheCreationInputTokenCost != nil {
			pricing.CacheCreationInputTokenCost = *entry.CacheCreationInputTokenCost
			pricing.CacheCreationInputTokenCostExplicit = true
		}
		if entry.CacheCreationInputTokenCostPriority != nil {
			pricing.CacheCreationInputTokenCostPriority = *entry.CacheCreationInputTokenCostPriority
		}
		if entry.CacheCreationInputTokenCostAbove1hr != nil {
			pricing.CacheCreationInputTokenCostAbove1hr = *entry.CacheCreationInputTokenCostAbove1hr
		}
		if entry.CacheReadInputTokenCost != nil {
			pricing.CacheReadInputTokenCost = *entry.CacheReadInputTokenCost
		}
		if entry.CacheReadInputTokenCostPriority != nil {
			pricing.CacheReadInputTokenCostPriority = *entry.CacheReadInputTokenCostPriority
		}
		if entry.LongContextInputTokenThreshold != nil {
			pricing.LongContextInputTokenThreshold = *entry.LongContextInputTokenThreshold
		}
		if entry.LongContextInputCostMultiplier != nil {
			pricing.LongContextInputCostMultiplier = *entry.LongContextInputCostMultiplier
		}
		if entry.LongContextOutputCostMultiplier != nil {
			pricing.LongContextOutputCostMultiplier = *entry.LongContextOutputCostMultiplier
		}
		if entry.OutputCostPerImage != nil {
			pricing.OutputCostPerImage = *entry.OutputCostPerImage
		}
		if entry.OutputCostPerImageToken != nil {
			pricing.OutputCostPerImageToken = *entry.OutputCostPerImageToken
		}
		if entry.InputCostPerImageToken != nil {
			pricing.InputCostPerImageToken = *entry.InputCostPerImageToken
		}
		if entry.CacheReadInputImageTokenCost != nil {
			pricing.CacheReadInputImageTokenCost = *entry.CacheReadInputImageTokenCost
		}
		if entry.CacheStorageCostPerTokenPerHour != nil {
			pricing.CacheStorageCostPerTokenPerHour = *entry.CacheStorageCostPerTokenPerHour
		}
		if entry.CNYOfficial != nil {
			pricing.CNYOfficial = *entry.CNYOfficial
		}
		if len(entry.LegacyPrice) > 0 {
			var legacy struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(entry.LegacyPrice, &legacy); err != nil {
				// Our own provenance is unreadable: keep the row out of settlement
				// until an operator or a verified quote rewrites the whole card.
				pricing.legacyQuarantine = "历史价格隔离标记无法解析，暂停计费待核"
			} else if legacy.Status == priceSyncLegacyQuarantined {
				reason := strings.TrimSpace(legacy.Reason)
				if reason == "" {
					reason = priceSyncLegacyReason
				}
				pricing.legacyQuarantine = reason
			}
		}

		hasExplicitLongContext := entry.LongContextInputTokenThreshold != nil ||
			entry.LongContextInputCostMultiplier != nil ||
			entry.LongContextOutputCostMultiplier != nil
		if !hasExplicitLongContext {
			deriveLongContextFromAboveTierFields(rawEntry, pricing)
			if isLopsidedLongContextLadder(pricing) {
				lopsidedLadders = append(lopsidedLadders, fmt.Sprintf("%s(input x%.2f, output x%.2f)", modelName,
					pricing.LongContextInputCostMultiplier, pricing.LongContextOutputCostMultiplier))
			}
		}
		if orphans := orphanCacheTierFields(rawEntry); len(orphans) > 0 {
			orphanCacheTiers = append(orphanCacheTiers, modelName+"("+strings.Join(orphans, ",")+")")
		}

		pricing.rowIdentity = identifyCatalogRow(modelName, rawEntry, entry.PriceSource)
		if pricing.tariff != nil {
			pricing.tariff.manual = pricing.rowIdentity.Origin == "manual"
		}
		result[modelName] = pricing
	}

	if skipped > 0 {
		logger.LegacyPrintf("service.pricing", "[Pricing] Skipped %d invalid entries", skipped)
	}
	warnOrphanCacheTierFields(orphanCacheTiers)
	warnLopsidedLongContextLadders(lopsidedLadders)

	if len(result) == 0 {
		return nil, fmt.Errorf("no valid pricing entries found")
	}

	return result, nil
}

// deriveLongContextFromAboveTierFields 把 LiteLLM 目录的 *_above_XXXk_tokens 绝对价字段
// 折算成 long_context_* 阈值+倍率（sub2api 计费机制的内部表达）：阈值取自字段名，
// 倍率 = above 价 ÷ 基础价。条目显式携带任一 long_context_* 字段（含显式 0）时由
// 调用方跳过折算，以显式配置为准——显式写 threshold=0 或 multiplier=1 均可关闭该
// 模型的阶梯。多个阈值并存时取最小阈值。
// cache_read/cache_creation 的 above 档在计费中统一跟随输入倍率，不单独折算：
// 目录条目的 cache above 档须恰为基础价 × 输入倍率；缺基础价的 cache above 字段
// 无法参与计费，由 orphanCacheTierFields 哨兵告警。
func deriveLongContextFromAboveTierFields(rawEntry json.RawMessage, pricing *LiteLLMModelPricing) {
	if pricing == nil ||
		pricing.LongContextInputTokenThreshold > 0 ||
		pricing.LongContextInputCostMultiplier > 0 ||
		pricing.LongContextOutputCostMultiplier > 0 {
		return
	}
	if !bytes.Contains(rawEntry, []byte("_above_")) {
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(rawEntry, &fields); err != nil {
		return
	}
	type tierPrices struct{ input, output float64 }
	tiers := make(map[int]*tierPrices)
	for key, value := range fields {
		m := aboveTierPricePattern.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		price, ok := value.(float64)
		if !ok || price <= 0 {
			continue
		}
		thousands, err := strconv.Atoi(m[2])
		if err != nil || thousands <= 0 {
			continue
		}
		threshold := thousands * 1000
		tp := tiers[threshold]
		if tp == nil {
			tp = &tierPrices{}
			tiers[threshold] = tp
		}
		if m[1] == "input" {
			tp.input = price
		} else {
			tp.output = price
		}
	}
	if len(tiers) == 0 {
		return
	}
	threshold := 0
	for t := range tiers {
		if threshold == 0 || t < threshold {
			threshold = t
		}
	}
	tp := tiers[threshold]
	inputMultiplier, outputMultiplier := 1.0, 1.0
	if tp.input > 0 && pricing.InputCostPerToken > 0 {
		inputMultiplier = tp.input / pricing.InputCostPerToken
	}
	if tp.output > 0 && pricing.OutputCostPerToken > 0 {
		outputMultiplier = tp.output / pricing.OutputCostPerToken
	}
	// above 价不高于基础价时视为无附加费，不生成阶梯。
	if inputMultiplier <= 1 && outputMultiplier <= 1 {
		return
	}
	pricing.LongContextInputTokenThreshold = threshold
	pricing.LongContextInputCostMultiplier = inputMultiplier
	pricing.LongContextOutputCostMultiplier = outputMultiplier
}

// isLopsidedLongContextLadder 判断折算出的阶梯是否只有一侧带附加费。官方阶梯（OpenAI、
// Google、Anthropic、xAI）都同时抬高 input 与 output；单侧附加费意味着条目的基础价与
// above 档来自不同价格版本（如基础价被手工 pin、above 档随上游更新），折算出的倍率失真。
func isLopsidedLongContextLadder(pricing *LiteLLMModelPricing) bool {
	if pricing == nil || pricing.LongContextInputTokenThreshold <= 0 {
		return false
	}
	return (pricing.LongContextInputCostMultiplier > 1) != (pricing.LongContextOutputCostMultiplier > 1)
}

// warnLopsidedLongContextLadders 对单侧附加费的折算阶梯打 WARN：应成组修正该条目的
// 基础价与 above 档（目录或 pricing.override_file）。
func warnLopsidedLongContextLadders(entries []string) {
	if len(entries) == 0 {
		return
	}
	sort.Strings(entries)
	total := len(entries)
	if total > 20 {
		entries = append(entries[:20], "...")
	}
	logger.LegacyPrintf("service.pricing", "[Pricing] Warning: %d model(s) derive a one-sided long-context ladder (surcharge on only input or only output); base prices and above-tier prices likely come from different price versions: %s", total, strings.Join(entries, ", "))
}

// orphanCacheTierFields 返回条目中没有对应基础价的 cache 侧 above 档字段名。
// cache 侧 above 档不参与计费取值，计费按"基础价 × 输入倍率"；基础价缺失或为 0 时，
// 该缓存分项在整个阶梯上都按 0 计。计费对变体有回落：服务档变体（_priority/_flex）
// 缺自身基础价时用标准基础价，1h 缓存写入缺 above_1hr 价时全部按 5m 价——因此沿
// 回落链任一基础价存在即不算孤儿。
func orphanCacheTierFields(rawEntry json.RawMessage) []string {
	if !bytes.Contains(rawEntry, []byte("_above_")) {
		return nil
	}
	var fields map[string]any
	if err := json.Unmarshal(rawEntry, &fields); err != nil {
		return nil
	}
	positive := func(key string) bool {
		price, ok := fields[key].(float64)
		return ok && price > 0
	}
	var orphans []string
	for key := range fields {
		m := cacheTierPricePattern.FindStringSubmatch(key)
		if m == nil || !positive(key) {
			continue
		}
		stem, hourly, tier := m[1], m[2], m[3]
		if positive(stem+hourly+tier) || positive(stem+hourly) || positive(stem+tier) || positive(stem) {
			continue
		}
		orphans = append(orphans, key)
	}
	sort.Strings(orphans)
	return orphans
}

// warnOrphanCacheTierFields 对带 cache 侧 above 档却没有基础价的条目打 WARN：
// 该缓存分项按 0 计费，目录或 pricing.override_file 补上基础价即可消除。
func warnOrphanCacheTierFields(entries []string) {
	if len(entries) == 0 {
		return
	}
	sort.Strings(entries)
	total := len(entries)
	if total > 20 {
		entries = append(entries[:20], "...")
	}
	logger.LegacyPrintf("service.pricing", "[Pricing] Warning: %d model(s) carry cache above-tier prices without a base cache price; that cache item bills at $0 until the catalog/override supplies the base: %s", total, strings.Join(entries, ", "))
}

// resolvePricingEntries 解析目录内的 alias_of 引用并逐字段应用 override。目录与回退
// 文件的解析都经过 parsePricingData，因此 override 是最高优先级的数据源。这里只修补
// 已存在的条目：目录/回退里都没有的模型由 mergeOverrideOnlyModels 在两层数据合并后
// 统一并入——若在此处抢先建条目，纯 override 条目会挡住回退文件中同名完整条目的合并。
//
// 别名和覆盖均按精确键优先、大小写折叠兜底进行匹配。
func (s *PricingService) resolvePricingEntries(rawData map[string]json.RawMessage) (map[string]tokenPriceOverrides, map[string]*catalogAliasTarget) {
	overrides := s.loadPricingOverrideEntries()
	flags := make(map[string]tokenPriceOverrides, len(overrides))
	aliases := make(map[string]*catalogAliasTarget)
	fold := priceSyncFoldRawKeys(rawData)
	patches := make(map[string]json.RawMessage, len(overrides))
	for _, name := range sortedStrings(overrides) {
		key, ok := rawDataKey(rawData, fold, name)
		if !ok {
			continue
		}
		if _, exists := patches[key]; !exists || name == key {
			patches[key] = overrides[name]
		}
	}
	apply := func(name string) {
		patch, ok := patches[name]
		if !ok {
			return
		}
		merged, valid := mergePricingOverrideEntry(rawData[name], patch)
		if !valid {
			logger.LegacyPrintf("service.pricing", "[Pricing] Warning: override entry %q skipped: not a JSON object", name)
			return
		}
		rawData[name] = merged
		flags[name] = tokenPriceOverridesFromPatch(flags[name], patch)
	}

	// 自带价格或隔离标记的条目优先。目标价卡先打补丁，再逐级应用别名自己的覆盖。
	dependents := make(map[string][]string)
	pending := make(map[string]bool)
	for name, raw := range rawData {
		if name == "sample_spec" || !bytes.Contains(raw, []byte(`"alias_of"`)) {
			continue
		}
		var entry LiteLLMRawEntry
		if json.Unmarshal(raw, &entry) != nil || strings.TrimSpace(entry.AliasOf) == "" || entry.hasPrice() || declaresTokenTariff(raw) {
			continue
		}
		// The publisher may supply a complete, independent quote for this SKU.
		if patch := patches[name]; len(patch) > 0 {
			var override LiteLLMRawEntry
			if json.Unmarshal(patch, &override) == nil && (override.GloryBillingMode.isCatalogUnit() ||
				(override.InputCostPerToken != nil && override.OutputCostPerToken != nil && declaresTokenTariff(patch))) {
				continue
			}
		}
		target, ok := rawDataKey(rawData, fold, entry.AliasOf)
		if !ok {
			target = strings.TrimSpace(entry.AliasOf)
		}
		dependents[target] = append(dependents[target], name)
		pending[name] = true
	}
	for name := range patches {
		if !pending[name] {
			apply(name)
		}
	}
	var ready []string
	for target := range dependents {
		if !pending[target] {
			ready = append(ready, target)
		}
	}
	for i := 0; i < len(ready); i++ {
		target := ready[i]
		base := rawData[target]
		var entry LiteLLMRawEntry
		priced := target != "sample_spec" && json.Unmarshal(base, &entry) == nil && entry.hasPrice()
		// Managed quotes and unit prices belong to the SKU that was quoted.
		exactSKU := entry.GloryBillingMode.isCatalogUnit() || declaresTokenTariff(base)
		for _, name := range dependents[target] {
			if priced && (!exactSKU || priceSyncFoldedModelKey(name) == priceSyncFoldedModelKey(target)) {
				rawData[name], flags[name] = base, flags[target]
				alias := &catalogAliasTarget{key: target, canonical: target, parent: aliases[target]}
				if alias.parent != nil {
					alias.canonical = alias.parent.canonical
				}
				aliases[name] = alias
			}
			apply(name)
			delete(pending, name)
			if len(dependents[name]) > 0 {
				ready = append(ready, name)
			}
		}
	}
	// Circular references can still carry independent, locally configured prices.
	for name := range pending {
		apply(name)
	}
	return flags, aliases
}

type catalogAliasTarget struct {
	key       string
	canonical string
	parent    *catalogAliasTarget
}

func (e *LiteLLMRawEntry) hasPrice() bool {
	return e.GloryBillingMode.isCatalogUnit() || e.InputCostPerToken != nil || e.OutputCostPerToken != nil ||
		e.OutputCostPerImage != nil || e.OutputCostPerImageToken != nil || e.InputCostPerImageToken != nil ||
		(len(e.LegacyPrice) > 0 && !bytes.Equal(e.LegacyPrice, []byte("null")))
}

// priceSyncFoldRawKeys 为原始目录建 折叠键 → 目录真实键 的索引，规则与
// priceSyncFoldCatalogKeys 一致（同一折叠键按字典序取第一个）。
func priceSyncFoldRawKeys(raw map[string]json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	fold := make(map[string]string, len(keys))
	for _, key := range keys {
		folded := priceSyncFoldedModelKey(key)
		if folded == "" {
			continue
		}
		if _, exists := fold[folded]; exists {
			continue
		}
		fold[folded] = key
	}
	return fold
}

// rawDataKey 按「精确优先、折叠兜底」定位原始目录里的键。
func rawDataKey(raw map[string]json.RawMessage, fold map[string]string, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	if _, ok := raw[name]; ok {
		return name, true
	}
	key, ok := fold[priceSyncFoldedModelKey(name)]
	if !ok {
		return "", false
	}
	return key, true
}

func tokenPriceOverridesFromPatch(inherited tokenPriceOverrides, patch json.RawMessage) tokenPriceOverrides {
	var fields map[string]json.RawMessage
	if json.Unmarshal(patch, &fields) != nil {
		return inherited
	}
	if source := fields["glory_price_source"]; len(source) > 0 && !bytes.Equal(source, []byte("null")) {
		inherited = tokenPriceOverrides{}
	}
	explicitRate := func(field string, previous bool) bool {
		value, ok := fields[field]
		if !ok {
			return previous
		}
		var rate *float64
		return json.Unmarshal(value, &rate) == nil && rate != nil && *rate >= 0
	}
	return tokenPriceOverrides{
		input:         explicitRate("input_cost_per_token", inherited.input),
		output:        explicitRate("output_cost_per_token", inherited.output),
		cacheRead:     explicitRate("cache_read_input_token_cost", inherited.cacheRead),
		cacheWrite30m: explicitRate("cache_creation_input_token_cost_30m", inherited.cacheWrite30m),
		cacheWrite12h: explicitRate("cache_creation_input_token_cost_12h", inherited.cacheWrite12h),
	}
}

// loadPricingOverrideEntries 读取 override 文件的原始条目。未配置返回 nil；
// 读取或解析失败打日志并跳过，不影响目录加载。
func (s *PricingService) loadPricingOverrideEntries() map[string]json.RawMessage {
	if s == nil || s.cfg == nil {
		return nil
	}
	path := strings.TrimSpace(s.cfg.Pricing.OverrideFile)
	if path == "" {
		return nil
	}
	body, err := os.ReadFile(path)
	if err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Warning: override merge skipped: %v", err)
		return nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(body, &entries); err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Warning: override merge skipped: %v", err)
		return nil
	}
	return entries
}

// mergePricingOverrideEntry 在 JSON 字段层浅合并：patch 字段覆盖 base 同名字段，
// 值为 null 的 patch 字段从结果中删除，base 为空时结果即 patch 本身。
// patch 不是 JSON 对象时返回 ok=false。
func mergePricingOverrideEntry(base, patch json.RawMessage) (json.RawMessage, bool) {
	var patchFields map[string]any
	if err := json.Unmarshal(patch, &patchFields); err != nil || patchFields == nil {
		return nil, false
	}
	merged := make(map[string]any, len(patchFields))
	if len(base) > 0 {
		// base 非对象时忽略，仅以 patch 为准。
		if err := json.Unmarshal(base, &merged); err != nil {
			merged = make(map[string]any, len(patchFields))
		}
	}
	if patchFields["glory_price_source"] != nil {
		for field := range merged {
			if priceSyncManagedField(field) {
				delete(merged, field)
			}
		}
	}
	for k, v := range patchFields {
		if v == nil {
			delete(merged, k)
			continue
		}
		merged[k] = v
	}
	propagateTariffFlatPatch(merged, patchFields)
	out, err := json.Marshal(merged)
	if err != nil {
		return nil, false
	}
	return out, true
}

// mergeOverrideOnlyModels 把 override 中目录/回退两层都不存在的模型作为独立条目并入
// （条目须自带价格字段才能通过有效性过滤），并对最终仍未生效的条目打 WARN：
// 模型名拼错、或纯补丁条目落在不存在的模型上时会被静默丢弃，让"已改价/已关阶梯"
// 的运营预期与实际计费脱节，这里是唯一的哨兵。
func (s *PricingService) mergeOverrideOnlyModels(data map[string]*LiteLLMModelPricing) (map[string]*LiteLLMModelPricing, error) {
	overrides := s.loadPricingOverrideEntries()
	if len(overrides) == 0 {
		return data, nil
	}
	if data == nil {
		data = make(map[string]*LiteLLMModelPricing)
	}
	// 折叠索引：目录里已有同一身份的另一种写法时，覆盖条目必须修补那一行，而不是
	// 另起一条仅大小写不同的行（A4/A6：两条互相竞争的价格）。
	fold := priceSyncFoldCatalogKeys(data)
	leftover := make(map[string]json.RawMessage)
	for name, patch := range overrides {
		if _, ok := data[name]; ok {
			continue
		}
		if key, ok := fold[priceSyncFoldedModelKey(name)]; ok && key != name {
			if base, ok := data[key]; ok && base != nil {
				// 已有同身份行：把补丁按字段并进那一条（与 resolvePricingEntries 同一口径）。
				continue
			}
		}
		leftover[name] = patch
	}
	if len(leftover) == 0 {
		return data, nil
	}
	// 复用主解析路径（含 above_XXXk 折算与有效性过滤）；resolvePricingEntries
	// 对已存在条目做的自我修补是幂等的，不会二次改值。
	if body, err := json.Marshal(leftover); err == nil {
		if parsed, err := s.parsePricingData(body); err == nil {
			maps.Copy(data, parsed)
		} else if isTariffPriceIssue(err) {
			return nil, err
		}
	}
	var missing []string
	for name := range leftover {
		if _, ok := data[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return data, nil
	}
	sort.Strings(missing)
	logger.LegacyPrintf("service.pricing", "[Pricing] Warning: override had no effect for %d model(s): %s (unknown model name, or patch-only entry without price fields)", len(missing), strings.Join(missing, ", "))
	return data, nil
}

// withheldModelLocked reports whether the requested name belongs to a SKU the
// current revision proved carries no usable managed CNY tariff. Withholding is
// a decision about the SKU's identity, not about one catalog key, so it is
// checked against every lookup candidate (the raw name, `models/…` prefix
// forms, registered transport aliases): removing the exact row from the layered
// catalog is not enough, because the fuzzy step would still resolve the name
// through a dated sibling of the same base name. Only the withheld name is
// refused; a sibling SKU queried under its own name keeps its own price.
//
// 大小写不敏感：墓碑按 SKU 身份（折叠键）判定，`Qwen-Flash` 被拒售时
// `qwen-flash` / `QWEN-FLASH` 同样拒绝——否则运营换一种写法配卡片、删卡片就能把
// 已拒售的基础目录价放回来。
//
// A namespaced key that has its own row in the layered catalog is a distinct
// SKU, not a transport prefix: `openrouter/qwen-flash` is a resale route that
// happens to share a base name with the native `qwen-flash`, so its last
// segment must not bind it to the withheld native SKU. `models/qwen-flash` is
// a transport prefix of the same SKU and keeps failing closed.
// Caller holds s.mu.
func (s *PricingService) withheldModelLocked(modelName string) bool {
	if len(s.withheldCatalogRows) == 0 {
		return false
	}
	name := strings.TrimSpace(modelName)
	if name == "" {
		return false
	}
	if s.withheldRowLocked(name) {
		return true
	}
	if row, ok := s.lookupCatalogLocked(name); ok && s.withheldAliasLocked(row) {
		return true
	}
	lower := strings.ToLower(name)
	// A namespaced route with a row of its own is its own SKU. The catalog key
	// is matched in its original spelling first (`partner/Qwen-Flash` is stored
	// with mixed case), so the request key must be passed through unfolded —
	// folding it here would report "no own row" for a key the catalog does
	// carry. The `models/` spelling is a transport prefix of the same SKU and
	// never qualifies.
	if strings.Contains(lower, "/") && !strings.HasPrefix(lower, "models/") && s.hasOwnCatalogRowLocked(name) {
		return false
	}
	// The final segment may carry a withdrawal even when the prefix has no
	// catalog identity. A withdrawal can veto a price but never supply one.
	if strings.Contains(lower, "/") && s.withheldRowLocked(lastSegment(lower)) {
		return true
	}
	for _, candidate := range s.buildModelLookupCandidates(lower) {
		row, _ := s.lookupCatalogLocked(candidate)
		if s.withheldRowLocked(candidate) || s.withheldAliasLocked(row) {
			return true
		}
	}
	return false
}

// withheldRowLocked 按身份判定一个写法是否命中拒售墓碑：精确写法与折叠写法都算。
// 调用方持有 s.mu。
func (s *PricingService) withheldRowLocked(name string) bool {
	if len(s.withheldCatalogRows) == 0 {
		return false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if s.withheldCatalogRows[name] {
		return true
	}
	folded := priceSyncFoldedModelKey(name)
	if folded == "" {
		return false
	}
	if s.withheldCatalogRows[folded] {
		return true
	}
	for key := range s.withheldCatalogRows {
		if priceSyncFoldedModelKey(key) == folded {
			return true
		}
	}
	return false
}

// IsModelWithheld reports whether the published revision behind the installed
// catalog proved this SKU carries no usable managed CNY tariff. Billing consults
// it before the hardcoded fallback layer: that layer is not part of the layered
// catalog, so dropWithheldCatalogRows cannot filter it, and a fallback entry
// added upstream would otherwise hand the withheld SKU a foreign-currency price
// the revision explicitly refused. Caller does not hold s.mu.
func (s *PricingService) IsModelWithheld(modelName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.withheldModelLocked(modelName)
}

// hasOwnCatalogRowLocked reports whether a complete, namespaced model key has
// its own row in the layered catalog. Such a row is the key's own identity (an
// operator card for a resale route, or the route's own catalog row), so it must
// not be read as a transport prefix of a same-named native SKU. Presence is
// enough: a plain token row carries no explicit billing mode or managed tariff
// but is still this key's own price. The catalog is keyed case-sensitively, so
// the original spelling is tried first and the folded one second — an upstream
// that publishes `partner/Qwen-Flash` must still match a request for it.
// Caller holds s.mu.
func (s *PricingService) hasOwnCatalogRowLocked(key string) bool {
	_, ok := s.lookupCatalogLocked(key)
	return ok
}

// Caller holds s.mu. A reference inherits any withdrawal along its price chain.
func (s *PricingService) withheldAliasLocked(row *LiteLLMModelPricing) bool {
	if row == nil || len(s.withheldCatalogRows) == 0 {
		return false
	}
	for target := row.aliasBase; target != nil; target = target.parent {
		if s.withheldRowLocked(target.key) {
			return true
		}
	}
	return false
}

// dropWithheldCatalogRows removes SKUs whose current revision proves the base
// catalog row must not be billed. The catalog layers below are refreshed from
// independent sources, so a contradicted row can reappear at any rebuild; this
// filter runs on every install and keeps settlement fail-closed until a
// verified quote or an operator card replaces the diagnosis. Caller holds s.mu.
//
// 按身份删除：墓碑记 `Qwen-Flash` 时目录里的小写行 `qwen-flash` 同样要删，
// 否则换一种写法请求就能拿到被拒售的基础目录价。
func (s *PricingService) dropWithheldCatalogRows(data map[string]*LiteLLMModelPricing) map[string]*LiteLLMModelPricing {
	if len(s.withheldCatalogRows) == 0 || len(data) == 0 {
		return data
	}
	for model := range data {
		if s.withheldRowLocked(model) {
			delete(data, model)
		}
	}
	return data
}

// setWithheldCatalogRows records the contradicted SKUs of the revision about to
// be installed and drops their rows from the freshly built map in the same
// critical section. Caller holds s.mu.
func (s *PricingService) setWithheldCatalogRows(withheld map[string]bool, data map[string]*LiteLLMModelPricing) {
	s.withheldCatalogRows = withheld
	s.dropWithheldCatalogRows(data)
}

// buildPricingData 解析目录正文并依次叠加 fallback、override 两层，返回合并结果与
// 叠加层文件指纹。指纹在合并读取之前采样：并发改文件只会让存下的指纹落后于实际
// 合并的数据、不会领先，下一轮定时比对因此会再次重建。
func (s *PricingService) buildPricingData(body []byte) (map[string]*LiteLLMModelPricing, string, error) {
	fingerprint := s.customPricingFilesFingerprint()
	data, err := s.parsePricingData(body)
	if err != nil {
		return nil, "", err
	}
	data, err = s.mergeFallbackPricingDataChecked(data)
	if err != nil {
		return nil, "", err
	}
	data, err = s.mergeOverrideOnlyModels(data)
	return data, fingerprint, err
}

// loadPricingData 从本地文件加载价格数据
func (s *PricingService) loadPricingData(filePath string) error {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	if s.projectionFault {
		return fmt.Errorf("price projection awaits database recovery")
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read file failed: %w", err)
	}

	pricingData, customFilesHash, err := s.buildPricingData(data)
	if err != nil {
		return fmt.Errorf("parse pricing data: %w", err)
	}

	// 计算哈希
	hash := sha256.Sum256(data)
	hashStr := hex.EncodeToString(hash[:])

	s.mu.Lock()
	pricingData = s.dropWithheldCatalogRows(pricingData)
	warnDroppedLongContextLadders(s.pricingData, pricingData)
	s.installCatalogLocked(pricingData)
	s.catalogRevision = ""
	s.localHash = hashStr
	s.catalogBaseHash = hashStr
	s.customFilesHash = customFilesHash

	info, _ := os.Stat(filePath)
	if info != nil {
		s.lastUpdated = info.ModTime()
	} else {
		s.lastUpdated = time.Now()
	}
	s.mu.Unlock()

	logger.LegacyPrintf("service.pricing", "[Pricing] Loaded %d models from %s", len(pricingData), filePath)
	return nil
}

// Best-effort standalone fallback merge. Rebuilds use the checked variant so
// an invalid managed fallback row cannot erase an active tariff on reload.
func (s *PricingService) mergeFallbackPricingData(data map[string]*LiteLLMModelPricing) map[string]*LiteLLMModelPricing {
	merged, err := s.mergeFallbackPricingDataChecked(data)
	if err != nil {
		return data
	}
	return merged
}

func (s *PricingService) mergeFallbackPricingDataChecked(data map[string]*LiteLLMModelPricing) (map[string]*LiteLLMModelPricing, error) {
	if data == nil {
		data = make(map[string]*LiteLLMModelPricing)
	}
	if s == nil || s.cfg == nil || strings.TrimSpace(s.cfg.Pricing.FallbackFile) == "" {
		return data, nil
	}
	fallbackBody, err := os.ReadFile(s.cfg.Pricing.FallbackFile)
	if err != nil {
		logger.LegacyPrintf("service.pricing", "[Pricing] Fallback merge skipped: %v", err)
		return data, nil
	}
	fallbackData, err := s.parsePricingData(fallbackBody)
	if err != nil {
		if isTariffPriceIssue(err) {
			return nil, err
		}
		logger.LegacyPrintf("service.pricing", "[Pricing] Fallback merge parse skipped: %v", err)
		return data, nil
	}
	merged := 0
	for modelName, pricing := range fallbackData {
		if _, ok := data[modelName]; ok {
			continue
		}
		data[modelName] = pricing
		merged++
	}
	if merged > 0 {
		logger.LegacyPrintf("service.pricing", "[Pricing] Merged %d fallback-only models", merged)
	}
	return data, nil
}

// warnDroppedLongContextLadders 对比新旧目录数据：原本带长上下文阶梯的条目在新数据里
// 丢失阈值时打 WARN。阶梯已完全数据驱动（无代码兜底），数据源一次误提交就会把阶梯
// 静默变成基础价少收（07-14~08-21 漏收事故的形态），这里是唯一的哨兵。
// 调用方需持有 s.mu 写锁。
func warnDroppedLongContextLadders(old, next map[string]*LiteLLMModelPricing) {
	if len(old) == 0 {
		return
	}
	var dropped []string
	for name, prev := range old {
		if prev == nil || prev.LongContextInputTokenThreshold <= 0 {
			continue
		}
		if cur, ok := next[name]; ok && (cur == nil || cur.LongContextInputTokenThreshold <= 0) {
			dropped = append(dropped, name)
		}
	}
	if len(dropped) == 0 {
		return
	}
	sort.Strings(dropped)
	total := len(dropped)
	if total > 20 {
		dropped = append(dropped[:20], "...")
	}
	logger.LegacyPrintf("service.pricing", "[Pricing] Long-context ladder dropped for %d model(s) after reload: %s (verify catalog/override data if unintended)", total, strings.Join(dropped, ", "))
}

// useFallbackPricing 使用回退价格文件
func (s *PricingService) useFallbackPricing() error {
	fallbackFile := s.cfg.Pricing.FallbackFile

	if _, err := os.Stat(fallbackFile); os.IsNotExist(err) {
		return fmt.Errorf("fallback file not found: %s", fallbackFile)
	}

	logger.LegacyPrintf("service.pricing", "[Pricing] Using fallback file: %s", fallbackFile)

	// 复制到数据目录
	data, err := os.ReadFile(fallbackFile)
	if err != nil {
		return fmt.Errorf("read fallback failed: %w", err)
	}

	pricingFile := s.getPricingFilePath()
	if err := os.WriteFile(pricingFile, data, 0644); err != nil { //nolint:gosec // G703: 路径为配置的数据目录 + 硬编码文件名，非请求输入
		logger.LegacyPrintf("service.pricing", "[Pricing] Failed to copy fallback: %v", err)
	}

	return s.loadPricingData(fallbackFile)
}

// fetchRemoteHash 从远程获取哈希值
func (s *PricingService) fetchRemoteHash() (string, error) {
	hashURL, err := s.validatePricingURL(s.cfg.Pricing.HashURL)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hash, err := s.remoteClient.FetchHashText(ctx, hashURL)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(hash), nil
}

func (s *PricingService) validatePricingURL(raw string) (string, error) {
	if s.cfg != nil && !s.cfg.Security.URLAllowlist.Enabled {
		normalized, err := urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
		if err != nil {
			return "", fmt.Errorf("invalid pricing url: %w", err)
		}
		return normalized, nil
	}
	normalized, err := urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     s.cfg.Security.URLAllowlist.PricingHosts,
		RequireAllowlist: true,
		AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
	if err != nil {
		return "", fmt.Errorf("invalid pricing url: %w", err)
	}
	return normalized, nil
}

// GetModelPricing 获取模型价格（带模糊匹配）
func (s *PricingService) GetModelPricing(modelName string) *LiteLLMModelPricing {
	p, _ := s.catalogPrice(modelName, false, false)
	return p
}

func (s *PricingService) catalogPrice(model string, identifiedOnly, tokenOnly bool) (*LiteLLMModelPricing, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.catalogPriceLocked(model, identifiedOnly, tokenOnly)
}

func (s *PricingService) catalogPriceLocked(model string, identifiedOnly, tokenOnly bool) (*LiteLLMModelPricing, error) {
	if row, applies, issue := s.nativeCurrencyCatalogRowLocked(model); applies {
		if issue != nil {
			return nil, nativeCurrencyPricingError(issue)
		}
		if tokenOnly && row.GloryBillingMode.isCatalogUnit() {
			return nil, nativeCurrencyPricingError(&TariffPriceIssue{Model: model, Reason: "同型号的原币报价未提供 token 计价"})
		}
		return row, nil
	}
	var row *LiteLLMModelPricing
	if identifiedOnly {
		row = s.getIdentifiedModelPricingLocked(model)
	} else {
		row = s.modelPricingCandidateLocked(model)
	}
	if !row.tariffMatches(model) {
		return nil, fmt.Errorf("%w: model %s does not match managed tariff %s", ErrModelPricingUnavailable, model, row.tariff.model)
	}
	if s.nativeCurrency != nil && row != nil && priceSyncFoldedModelKey(row.rowIdentity.SKU) != priceSyncFoldedModelKey(model) && s.nativeCurrency.owns(priceSyncFoldedModelKey(row.rowIdentity.SKU)) {
		return nil, nativeCurrencyPricingError(&TariffPriceIssue{Model: model, Reason: "同型号缺少独立价卡"})
	}
	return row, nil
}

func (s *PricingService) billingCatalogPrice(model string, identifiedOnly bool) (*LiteLLMModelPricing, error) {
	return s.catalogPrice(model, identifiedOnly, true)
}

// A miss may fall back to a legacy price when the currency policy allows it.
// Caller holds s.mu.
func (s *PricingService) modelPricingCandidateLocked(modelName string) *LiteLLMModelPricing {
	if modelName == "" {
		return nil
	}
	// A withheld SKU is fail-closed for that name: the exact row was dropped from
	// the layered catalog, and the steps below must not lend it a sibling's
	// price. The dated alias in the base catalog (qwen-flash-20250728 for
	// qwen-flash) normalises to the same base name, so the fuzzy step would
	// otherwise bill the managed SKU at a price the revision explicitly refused.
	// withheldModelLocked is keyed on the SKU's identity, so a namespaced resale
	// route with a row of its own is not affected while the native name and its
	// `models/` spelling are.
	name := strings.TrimSpace(modelName)
	lower := strings.ToLower(name)
	if s.withheldModelLocked(name) {
		return nil
	}

	// 精确优先、折叠兜底：上游真实写法与请求写法不同大小写时命中同一行。
	if p, ok := s.lookupCatalogLocked(name); ok && p != nil && (p.aliasTarget != "" || p.explicitMode() || p.tariff != nil || (strings.Contains(name, "/") && !strings.HasPrefix(lower, "models/"))) {
		return p
	}
	// 标准化模型名称（同时兼容 "models/xxx"、VertexAI 资源名等前缀）
	lookupCandidates := s.buildModelLookupCandidates(lower)

	// Only the exact lookup above may consume a managed unit row. Its old token
	// and scalar image fields can still be present in a layered catalog.
	// 1~3. 确定性识别（精确名 / 已知拼写变体 / 去掉日期版本后缀）
	if pricing := s.lookupIdentifiedModelPricingLocked(lookupCandidates); pricing != nil && !pricing.GloryBillingMode.isCatalogUnit() {
		return pricing
	}

	if strings.Contains(pricingTransportModel(lower), "/") {
		return nil
	}
	// 4. 基于模型系列匹配（Claude）
	if pricing := s.matchByModelFamily(lookupCandidates[0]); pricing != nil && !pricing.GloryBillingMode.isCatalogUnit() && !s.withheldAliasLocked(pricing) {
		return pricing
	}

	// 5. OpenAI 模型回退策略
	// 带 ":tag" 的名字（如 gpt-oss:<tag>、gpt-j:6b 等 Ollama/OpenRouter 变体）不属于官方
	// OpenAI API 模型命名：不进本回退链 —— 否则 matchOpenAIModel 的末端 catch-all 会把未定价的
	// 带 tag 模型落到 DefaultTestModel("gpt-5.4") 的价卡（$2.5/$15 per MTok）上静默误计并绕过
	// ollama_cloud 无价门禁；合法基础模型带 ":tag"（如 gpt-5.4:latest、gpt-4o-mini:free）已在
	// BillingService 剥 tag 二级确定性查价中命中。无 tag 的连字符形态（如 Antigravity 的
	// "gpt-oss-120b-medium"）会进入本链，但 matchOpenAIModel 现在只认登记键/自有静态卡，
	// 未登记型号（含 gpt-oss-120b-medium，无自有价行）在该链内 fail-closed 返回 nil。
	if strings.HasPrefix(lookupCandidates[0], "gpt-") && !strings.Contains(lookupCandidates[0], ":") {
		if p := s.matchOpenAIModel(lookupCandidates[0]); p != nil && !p.GloryBillingMode.isCatalogUnit() && !s.withheldAliasLocked(p) {
			return p
		}
	}

	return nil
}

// GetImagePrice returns only the per-image price. Token fallback restrictions
// must not change the existing image-count price hierarchy. Returning a scalar
// prevents a legacy image default from becoming a new model's token price.
func (s *PricingService) GetImagePrice(modelName string) float64 {
	if pricing := s.GetModelPricing(modelName); pricing != nil {
		return pricing.OutputCostPerImage
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	candidates := s.buildModelLookupCandidates(strings.ToLower(strings.TrimSpace(modelName)))
	if len(candidates) == 0 {
		return 0
	}
	// 只有已批准的同款图像 SKU（gpt-image-2.6 系列）可以沿用 gpt-image-2 的
	// 每张价；其他未授权图像型号一律返回 0（缺价），不得借价。
	switch candidates[0] {
	case "gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst":
		// These SKUs intentionally opt out of token-family fallback.
	default:
		return 0
	}
	for _, model := range []string{"gpt-image-2", "gpt-image-1.5", "gpt-image-1"} {
		if pricing, _ := s.lookupCatalogLocked(model); pricing != nil && !pricing.GloryBillingMode.isCatalogUnit() && !s.withheldAliasLocked(pricing) {
			return pricing.OutputCostPerImage
		}
	}
	return 0
}

// lookupIdentifiedModelPricingLocked 只做"确定性识别"的三步查找：精确键、已知拼写
// 变体、去掉日期/版本后缀后的同名条目。它刻意不包含 matchByModelFamily /
// matchOpenAIModel 这类按子串猜系列的兜底——那些兜底会给任意名字都返回一个价格。
//
// 候选名都是小写的，而目录按上游真实大小写存放，所以每一步都走
// lookupCatalogLocked（精确优先、折叠兜底）。调用方必须持有 s.mu 读锁。
func (s *PricingService) lookupIdentifiedModelPricingLocked(lookupCandidates []string) *LiteLLMModelPricing {
	if len(lookupCandidates) == 0 {
		return nil
	}

	// 1. 精确匹配（含大小写折叠兜底）
	for _, candidate := range lookupCandidates {
		if candidate == "" {
			continue
		}
		if pricing, ok := s.lookupCatalogLocked(candidate); ok {
			return pricing
		}
	}

	// 2. 处理常见的模型名称变体
	// claude-opus-4-5-20251101 -> claude-opus-4.5-20251101
	for _, candidate := range lookupCandidates {
		normalized := strings.ReplaceAll(candidate, "-4-5-", "-4.5-")
		if pricing, ok := s.lookupCatalogLocked(normalized); ok && !s.withheldAliasLocked(pricing) {
			return pricing
		}
	}

	// 3. 尝试模糊匹配（去掉版本号后缀）
	// claude-opus-4-5-20251101 -> claude-opus-4.5
	// 基名为空（如 "qwen3.5:397b" 整段带 ":" 被剥光）时不做模糊匹配：空基名会与
	// 价格表里所有同样剥光的条目（"ollama/llama2:13b" 等 $0 价）相等，按 map 遍历
	// 顺序随机命中。
	baseName := s.extractBaseName(lookupCandidates[0])
	if baseName == "" {
		return nil
	}
	// 同基名的日期/版本兄弟记录只有在能证明等价时才可复用：两条兄弟记录价不同
	// 时不存在唯一答案，按 map 遍历顺序命中即随机收费。此处只在基名自身已有
	// 精确行时才允许模糊命中（上面第 1 步），否则放弃，交回调用方 fail-closed。
	var sibling *LiteLLMModelPricing
	for key, pricing := range s.pricingData {
		keyBase := s.extractBaseName(strings.ToLower(key))
		if keyBase != baseName || s.withheldAliasLocked(pricing) {
			continue
		}
		if sibling == nil {
			sibling = pricing
			continue
		}
		if !sameTokenRateIdentity(sibling, pricing) {
			return nil
		}
	}

	return sibling
}

// sameTokenRateIdentity 报告两条目录行是否表达同一份 token 报价（价 + 各计量口径）。
// 用于模糊同基名匹配：只有在所有计量口径一致时，才能证明兄弟记录之间可以互相
// 代替；任一字段不同即视为「同基础名的不同价记录」，不得随机选中其一。
func sameTokenRateIdentity(a, b *LiteLLMModelPricing) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.GloryBillingMode != b.GloryBillingMode || a.aliasTarget != b.aliasTarget {
		return false
	}
	if a.InputCostPerToken != b.InputCostPerToken ||
		a.OutputCostPerToken != b.OutputCostPerToken ||
		a.CacheReadInputTokenCost != b.CacheReadInputTokenCost ||
		a.CacheCreationInputTokenCost != b.CacheCreationInputTokenCost ||
		a.OutputCostPerImage != b.OutputCostPerImage ||
		a.OutputCostPerImageToken != b.OutputCostPerImageToken ||
		a.InputCostPerImageToken != b.InputCostPerImageToken {
		return false
	}
	// 基础价相同不代表同一份报价：长上下文分档、priority、缓存写寿命分档、
	// 图像缓存读、service tier、上下文缓存存储都会改变实际结算金额。
	if a.LongContextInputTokenThreshold != b.LongContextInputTokenThreshold ||
		a.LongContextInputCostMultiplier != b.LongContextInputCostMultiplier ||
		a.LongContextOutputCostMultiplier != b.LongContextOutputCostMultiplier ||
		a.InputCostPerTokenPriority != b.InputCostPerTokenPriority ||
		a.OutputCostPerTokenPriority != b.OutputCostPerTokenPriority ||
		a.CacheCreationInputTokenCostPriority != b.CacheCreationInputTokenCostPriority ||
		a.CacheCreationInputTokenCostAbove1hr != b.CacheCreationInputTokenCostAbove1hr ||
		a.CacheReadInputTokenCostPriority != b.CacheReadInputTokenCostPriority ||
		a.CacheReadInputImageTokenCost != b.CacheReadInputImageTokenCost ||
		a.CacheStorageCostPerTokenPerHour != b.CacheStorageCostPerTokenPerHour ||
		a.SupportsServiceTier != b.SupportsServiceTier ||
		a.CacheCreationInputTokenCostExplicit != b.CacheCreationInputTokenCostExplicit {
		return false
	}
	if !sameOptionalFloat(a.CacheCreationInputTokenCost30m, b.CacheCreationInputTokenCost30m) ||
		!sameOptionalFloat(a.CacheCreationInputTokenCost12h, b.CacheCreationInputTokenCost12h) {
		return false
	}
	if a.priceOverrides != b.priceOverrides || a.ratePresence != b.ratePresence {
		return false
	}
	if a.TokenPricingAbsent != b.TokenPricingAbsent || a.CNYOfficial != b.CNYOfficial {
		return false
	}
	if a.legacyQuarantine != b.legacyQuarantine {
		return false
	}
	if !sameTokenTariffIdentity(a.tariff, b.tariff) {
		return false
	}
	if a.unitPrice == nil || b.unitPrice == nil {
		return a.unitPrice == b.unitPrice
	}
	return *a.unitPrice == *b.unitPrice
}

func sameOptionalFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameTokenTariffIdentity 比较两份目录行内嵌的分档/分时 tariff 是否逐字段一致。
func sameTokenTariffIdentity(a, b *priceSyncTariff) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.model != b.model || a.priority != b.priority {
		return false
	}
	if len(a.base) != len(b.base) {
		return false
	}
	for k, v := range a.base {
		if bv, ok := b.base[k]; !ok || bv != v {
			return false
		}
	}
	if len(a.tiers) != len(b.tiers) {
		return false
	}
	for i := range a.tiers {
		if !priceSyncEqual(a.tiers[i], b.tiers[i]) {
			return false
		}
	}
	if len(a.windows) != len(b.windows) {
		return false
	}
	for i := range a.windows {
		if !priceSyncEqual(a.windows[i].rule, b.windows[i].rule) ||
			a.windows[i].start != b.windows[i].start ||
			a.windows[i].end != b.windows[i].end ||
			a.windows[i].days != b.windows[i].days ||
			(a.windows[i].zone == nil) != (b.windows[i].zone == nil) {
			return false
		}
		if a.windows[i].zone != nil && a.windows[i].zone.String() != b.windows[i].zone.String() {
			return false
		}
	}
	return true
}

// GetIdentifiedModelPricing 在价格表中确定性地识别模型，识别不到时返回 nil。
// 与 GetModelPricing 的区别：不会退化成按 "opus"/"haiku" 之类子串猜出的系列兜底价。
// 用于必须区分"这是价格表里已知的模型"和"这只是名字里带某个关键词"的场景。
func (s *PricingService) GetIdentifiedModelPricing(modelName string) *LiteLLMModelPricing {
	if s == nil {
		return nil
	}
	row, _ := s.catalogPrice(modelName, true, false)
	return row
}

func (s *PricingService) getIdentifiedModelPricingLocked(modelName string) *LiteLLMModelPricing {
	modelLower := strings.ToLower(strings.TrimSpace(modelName))
	if modelLower == "" {
		return nil
	}
	name := strings.TrimSpace(modelName)
	// Same rule as modelPricingCandidate: the identity check first, so a
	// withheld native SKU (and its `models/` spelling) resolves to nothing while
	// a namespaced resale route with its own row keeps pricing.
	if s.withheldModelLocked(name) {
		return nil
	}
	// 精确优先、折叠兜底：与 modelPricingCandidate 同一条规则。
	if p, ok := s.lookupCatalogLocked(name); ok && p != nil && (p.aliasTarget != "" || p.explicitMode() || p.tariff != nil || (strings.Contains(name, "/") && !strings.HasPrefix(modelLower, "models/"))) {
		return p
	}
	p := s.lookupIdentifiedModelPricingLocked(s.buildModelLookupCandidates(modelLower))
	if p != nil && p.GloryBillingMode.isCatalogUnit() {
		return nil
	}
	return p
}

func (s *PricingService) buildModelLookupCandidates(modelLower string) []string {
	base := pricingTransportModel(modelLower)
	rawCandidates := []string{modelLower, base}
	normalized := normalizeModelNameForPricing(base)

	// A tier-specific entry should take precedence when the pricing catalog gains
	// one later. Antigravity's Gemini thinking tiers share the base rate,
	// so the normalized base remains the fallback after the exact aliases.
	candidates := rawCandidates
	if isAntigravityThinkingTierAlias(base) {
		candidates = append(candidates, normalized)
	} else {
		// Prefer canonical model names for all other aliases (including models/xxx).
		candidates = append([]string{normalized}, candidates...)
	}

	// Prefer a dedicated price for the exact route or tier when available.
	if base := geminiRoutePriceModel(normalized); base != "" {
		candidates = append(candidates, base)
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if len(out) == 0 {
		return []string{modelLower}
	}
	return out
}

// pricingTransportModel only removes documented resource or vendor spellings.
// An arbitrary reseller path is a distinct price identity, even for a known SKU.
func pricingTransportModel(model string) string {
	model = strings.TrimLeft(strings.TrimSpace(model), "/")
	if strings.HasPrefix(model, "projects/") {
		parts := strings.Split(model, "/")
		if len(parts) == 8 && parts[1] != "" && parts[2] == "locations" && parts[3] != "" &&
			parts[4] == "publishers" && parts[5] == "google" && parts[6] == "models" {
			return parts[7]
		}
	}
	model = strings.TrimPrefix(model, "publishers/google/models/")
	model = strings.TrimPrefix(model, "models/")
	provider, id, qualified := strings.Cut(model, "/")
	if !qualified || strings.Contains(id, "/") {
		return model
	}
	switch provider {
	case "openai":
		if canonicalizeOpenAIModelAliasSpelling(id) != "" || strings.HasPrefix(id, "o1-") || strings.HasPrefix(id, "o3-") || strings.HasPrefix(id, "o4-") {
			return id
		}
	case "anthropic":
		if strings.HasPrefix(id, "claude-") {
			return id
		}
	case "google":
		if strings.HasPrefix(id, "gemini-") {
			return id
		}
	case "xai", "x-ai":
		if strings.HasPrefix(id, "grok-") {
			return id
		}
	case "qwen", "deepseek", "minimax":
		if strings.HasPrefix(id, provider) {
			return id
		}
	case "kimi", "moonshot", "kimi-code":
		if strings.HasPrefix(id, "kimi-") || id == "k3" || id == "k3-256k" || id == "k2" {
			return id
		}
	case "zhipu", "z-ai", "zai":
		if strings.HasPrefix(id, "glm-") {
			return id
		}
	}
	return model
}

func normalizeModelNameForPricing(model string) string {
	if strings.Contains(model, "/") {
		return model
	}
	if canonical := canonicalizeOpenAIModelAliasSpelling(model); canonical != "" {
		if canonical == "gpt-6" {
			return "gpt-6-astra"
		}
		if canonical == "gpt-5.6" {
			return "gpt-5.6-sol"
		}
		if suffix, ok := strings.CutPrefix(canonical, "gpt-5.6-"); ok && (suffix == "max" || isKnownCodexModelSuffix(suffix)) {
			return "gpt-5.6-sol"
		}
		return canonical
	}
	return normalizeAntigravityClaudeTierAlias(normalizeGeminiThinkingTierAlias(model))
}

// normalizeAntigravityClaudeTierAlias maps Antigravity's Claude thinking-tier
// model IDs (claude-opus-5-5-high, claude-sonnet-5-5-low, ...) to the public base
// model. Like the Gemini tiers, the suffix selects reasoning depth rather than a
// separate token rate; without this the IDs fall into substring family matching
// and are billed as claude-opus-5 / claude-sonnet-4-5.
func normalizeAntigravityClaudeTierAlias(model string) string {
	for _, baseModel := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-opus-5-6", "claude-sonnet-5-6"} {
		for _, tier := range []string{"-high", "-low", "-medium"} {
			if model == baseModel+tier {
				return baseModel
			}
		}
	}
	return model
}

// isAntigravityThinkingTierAlias reports whether model is an Antigravity
// Gemini or Claude thinking-tier alias of a priced base model.
func isAntigravityThinkingTierAlias(model string) bool {
	return normalizeGeminiThinkingTierAlias(model) != model || normalizeAntigravityClaudeTierAlias(model) != model
}

// geminiRoutePriceModel follows the existing Antigravity route mappings
// and the Helium compatibility ID in the price catalog. No prefix guesses.
func geminiRoutePriceModel(model string) string {
	switch model {
	case "gemini-4-helium", "gemini-4-helium-eap":
		return "gemini-helium"
	case "gemini-3-pro-high", "gemini-3-pro-low":
		return "gemini-3-pro-preview"
	case domain.AntigravityGemini31ProAgentModel:
		return "gemini-3.1-pro-preview"
	case "gemini-2.5-flash-thinking":
		return "gemini-2.5-flash"
	case "gemini-2.5-flash-image-preview":
		return "gemini-2.5-flash-image"
	default:
		return ""
	}
}

// normalizeGeminiThinkingTierAlias maps Antigravity's Gemini thinking-tier
// model IDs to the public base model. The tier controls reasoning behavior, not
// the published token rate, so this keeps all thinking-tier variants
// (-minimal/-low/-medium/-high/-xhigh/-max/-tiered) on the corresponding base
// model's price card.
func normalizeGeminiThinkingTierAlias(model string) string {
	for _, baseModel := range []string{
		"gemini-3.6-flash", "gemini-3.7-flash", "gemini-3.8-flash",
		"gemini-4-argon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-4-neon",
		"gemini-helium", "gemini-4-helium",
	} {
		for _, tier := range geminiThinkingTierSuffixes {
			if model == baseModel+tier {
				return baseModel
			}
		}
	}
	return model
}

func lastSegment(model string) string {
	if idx := strings.LastIndex(model, "/"); idx != -1 {
		return model[idx+1:]
	}
	return model
}

// extractBaseName 提取基础模型名称（去掉日期版本号）
func (s *PricingService) extractBaseName(model string) string {
	// 移除日期后缀 (如 -20251101, -20241022)
	parts := strings.Split(model, "-")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		// 跳过看起来像日期的部分（8位数字）
		if len(part) == 8 && isNumeric(part) {
			continue
		}
		// 跳过 Bedrock 版本号（如 v1:0）；非 Bedrock 的 ":tag"（如 3:675b、oss:120b、
		// mini:free）属于具体型号标签，整段剥掉会把多段名压成无关基础模型（mistral-large、
		// gpt、gpt-4o），此处返回空串交由二级确定性剥 tag 查价处理。
		if strings.Contains(part, ":") {
			if isBedrockVersionSegment(part) {
				continue
			}
			return ""
		}
		result = append(result, part)
	}
	return strings.Join(result, "-")
}

func isBedrockVersionSegment(part string) bool {
	if len(part) < 4 || part[0] != 'v' {
		return false
	}
	colon := strings.IndexByte(part, ':')
	if colon <= 1 || colon == len(part)-1 {
		return false
	}
	return isNumeric(part[1:colon]) && isNumeric(part[colon+1:])
}

// matchByModelFamily 基于模型系列匹配
func (s *PricingService) matchByModelFamily(model string) *LiteLLMModelPricing {
	model = normalizeAntigravityClaudeTierAlias(model)
	var claude52Model string
	switch {
	case claude.IsFable52(model):
		claude52Model = "claude-fable-5-2"
	case claude.IsMythos52(model):
		claude52Model = "claude-mythos-5-2"
	}
	if claude52Model != "" {
		if pricing, ok := s.lookupCatalogLocked(claude52Model); ok {
			return pricing
		}
		return claude52FallbackPricing
	}
	// 5.6 has the same published rates as 5.5. Never inherit custom 5.5
	// prices or let a stale catalog match the more expensive Opus 5 family.
	if id := claude.Claude56ModelID(model); id != "" {
		if pricing, ok := s.pricingData[id]; ok {
			return pricing
		}
		if id == "claude-opus-5-6" {
			return claudeOpus55FallbackPricing
		}
		return claudeSonnet55FallbackPricing
	}
	if claude.IsOpus55(model) {
		if pricing, ok := s.lookupCatalogLocked("claude-opus-5-5"); ok {
			return pricing
		}
		return claudeOpus55FallbackPricing
	}
	if claude.IsSonnet55(model) {
		if pricing, ok := s.lookupCatalogLocked("claude-sonnet-5-5"); ok {
			return pricing
		}
		return claudeSonnet55FallbackPricing
	}
	if claude.IsHaiku55(model) {
		if pricing, ok := s.lookupCatalogLocked("claude-haiku-5-5"); ok {
			return pricing
		}
		return claudeHaiku55FallbackPricing
	}
	// modelFamily 定义一个模型系列的匹配和定价查找规则。
	type modelFamily struct {
		name    string   // 系列名称
		match   []string // 用于将模型归类到此系列的模式（strings.Contains 匹配）
		pricing []string // 用于在定价数据中查找价格的模式（nil 则复用 match；可包含低版本 fallback）
	}

	// 按特异性降序排列：高版本号在前，避免 "claude-opus-4"（opus-4 系列）
	// 因子串关系误匹配 "claude-opus-4-7"（opus-4.7 系列）。
	// 注意：原 map 实现存在 Go map 迭代随机性导致的同类 bug，此处改为有序切片修复。
	families := []modelFamily{
		// Opus 5 与 Opus 4.8 同价（$5/$25 per MTok）。定价数据缺失 claude-opus-5 时
		// 必须回退到 4.8，否则会掉进 "opus-4" 系列按 $15/$75 计费（3 倍超收）。
		{name: "opus-5", match: []string{"claude-opus-5"}, pricing: []string{"claude-opus-5", "claude-opus-4-8"}},
		{name: "opus-4.8", match: []string{"claude-opus-4-8", "claude-opus-4.8"}, pricing: []string{"claude-opus-4-8", "claude-opus-4.8", "claude-opus-4-7"}},
		{name: "opus-4.7", match: []string{"claude-opus-4-7", "claude-opus-4.7"}, pricing: []string{"claude-opus-4-7", "claude-opus-4.7", "claude-opus-4-6"}},
		{name: "opus-4.6", match: []string{"claude-opus-4-6", "claude-opus-4.6"}},
		{name: "opus-4.5", match: []string{"claude-opus-4-5", "claude-opus-4.5"}},
		{name: "opus-4", match: []string{"claude-opus-4", "claude-3-opus"}},
		{name: "sonnet-4.5", match: []string{"claude-sonnet-4-5", "claude-sonnet-4.5"}},
		{name: "sonnet-4", match: []string{"claude-sonnet-4", "claude-3-5-sonnet"}},
		{name: "sonnet-3.5", match: []string{"claude-3-5-sonnet", "claude-3.5-sonnet"}},
		{name: "sonnet-3", match: []string{"claude-3-sonnet"}},
		{name: "haiku-3.5", match: []string{"claude-3-5-haiku", "claude-3.5-haiku"}},
		{name: "haiku-3", match: []string{"claude-3-haiku"}},
	}

	// Phase 1: 按有序切片归类（最具体的系列优先匹配）
	var matched *modelFamily
	for i := range families {
		for _, pattern := range families[i].match {
			if strings.Contains(model, pattern) || strings.Contains(model, strings.ReplaceAll(pattern, "-", "")) {
				matched = &families[i]
				break
			}
		}
		if matched != nil {
			break
		}
	}

	// Phase 2: 二次兜底——当模型 ID 不含已知模式串时，按关键字粗分
	if matched == nil {
		var fallbackName string
		switch {
		case strings.Contains(model, "opus"):
			switch {
			// "opus-5" 必须先判：不能用裸 "5" 匹配，否则 claude-opus-4-5 会被误判。
			case strings.Contains(model, "opus-5") || strings.Contains(model, "opus5"):
				fallbackName = "opus-5"
			case strings.Contains(model, "4.8") || strings.Contains(model, "4-8"):
				fallbackName = "opus-4.8"
			case strings.Contains(model, "4.7") || strings.Contains(model, "4-7"):
				fallbackName = "opus-4.7"
			case strings.Contains(model, "4.6") || strings.Contains(model, "4-6"):
				fallbackName = "opus-4.6"
			case strings.Contains(model, "4.5") || strings.Contains(model, "4-5"):
				fallbackName = "opus-4.5"
			default:
				fallbackName = "opus-4"
			}
		case strings.Contains(model, "sonnet"):
			switch {
			case strings.Contains(model, "4.5") || strings.Contains(model, "4-5"):
				fallbackName = "sonnet-4.5"
			case strings.Contains(model, "3-5") || strings.Contains(model, "3.5"):
				fallbackName = "sonnet-3.5"
			default:
				fallbackName = "sonnet-4"
			}
		case strings.Contains(model, "haiku"):
			switch {
			case strings.Contains(model, "3-5") || strings.Contains(model, "3.5"):
				fallbackName = "haiku-3.5"
			default:
				fallbackName = "haiku-3"
			}
		}
		if fallbackName != "" {
			for i := range families {
				if families[i].name == fallbackName {
					matched = &families[i]
					break
				}
			}
		}
	}

	if matched == nil {
		return nil
	}

	// Phase 3: 在定价数据中查找该系列的价格
	lookups := matched.pricing
	if lookups == nil {
		lookups = matched.match
	}
	for _, pattern := range lookups {
		for key, pricing := range s.pricingData {
			keyLower := strings.ToLower(key)
			if matched.name == "opus-5" && (claude.IsOpus55(keyLower) || claude.Claude56ModelID(keyLower) == "claude-opus-5-6") {
				continue
			}
			if strings.Contains(keyLower, pattern) {
				logger.LegacyPrintf("service.pricing", "[Pricing] Fuzzy matched %s -> %s", model, key)
				return pricing
			}
		}
	}

	return nil
}

// matchOpenAIModel OpenAI 模型回退匹配策略（GC320D04 收口后只认有依据的同款/自有价卡）：
//  1. gpt-image-2.5-flare/-sunburst（含 -2026-09-08）→ 自有静态图像价卡
//  2. gpt-image-2.6 系列 → nil（CNY 计价，精确行由前置查价命中）；其余未知图像型号 fail-closed
//  3. 文本型号先取登记键 publishedOpenAIBillingKey（与 BillingService 同一份登记表），
//     再查该登记键自己的目录行 → 自有静态价卡 registeredOpenAIStaticCard → nil
//  4. 未登记型号一律 fail-closed；仅请求名即 DefaultTestModel 本身时才取它的目录行
func (s *PricingService) matchOpenAIModel(model string) *LiteLLMModelPricing {
	// 图像型号先处理：它们不走文本的登记拼写门（图像 SKU 的价卡是逐张/图像 token
	// 口径，且 gpt-image-2.6 系列是 CNY 计价，不得落美元静态价）。
	// Remote price mirrors can lag new releases. Never bill GPT Image 2.5
	// using the older image model's rates when its entry is absent.
	for _, imageModel := range []string{"gpt-image-2.5-flare", "gpt-image-2.5-sunburst"} {
		if model == imageModel || model == imageModel+"-2026-09-08" {
			return openAIGPTImage25FallbackPricing
		}
	}
	switch model {
	case "gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst":
		// Exact operator/catalog entries are handled before fallback matching.
		// Do not assign USD or an older model's price to a new CNY-billed SKU.
		return nil
	}
	// 未知图像型号不得借用其他图像型号的 token 价：精确行已在前面命中，
	// 走到这里说明该 SKU 没有自己的可信报价。旧实现会依次借 gpt-image-2 /
	// gpt-image-1.5 / gpt-image-1 的价，把未授权型号按既有型号计费
	// （GC320D04：gpt-image-3 借到 gpt-image-2）。这里直接 fail-closed，
	// 由调用方按 model_price_unavailable 拒绝，而不是猜一个同族价。
	if isOpenAIImageGenerationModel(model) {
		return nil
	}

	// 只承认登记过的拼写：codexModelMap 的精确别名、codexVersionModelPrefixes 的
	// 版本前缀 + 合法档位/日期后缀（与 BillingService 的 publishedOpenAIBillingKey
	// 同一份登记表），以及 GPT-5.6 的 -preview 预览拼写。未登记尾部
	// （gpt-5.4-nonexistent / gpt-5.4-mini-future / gpt-5.5-madeup /
	// gpt-5.6-sol-future）一律 fail-closed：前缀命中不是同款等价证明（GC320D04）。
	registered := publishedOpenAIBillingKey(model)
	if registered == "" {
		if base, ok := gpt56PreviewBase(model); ok {
			registered = base
		}
	}
	if registered == "" && isOpenAIGPT6AstraModel(model) {
		registered = "gpt-6-astra"
	}
	if registered == "" {
		return nil
	}

	if registered == "gpt-5.3-codex-spark" {
		if pricing, ok := s.lookupCatalogLocked("gpt-5.1-codex"); ok {
			logger.LegacyPrintf("service.pricing", "[Pricing][SparkBilling] %s -> %s billing", model, "gpt-5.1-codex")
			logger.With(zap.String("component", "service.pricing")).
				Info(fmt.Sprintf("[Pricing] OpenAI fallback matched %s -> %s", model, "gpt-5.1-codex"))
			return pricing
		}
	}

	// 已登记拼写先查它自己的目录行（精确、折叠都算）。
	if pricing, ok := s.lookupCatalogLocked(registered); ok {
		logger.With(zap.String("component", "service.pricing")).
			Info(fmt.Sprintf("[Pricing] OpenAI fallback matched %s -> %s", model, registered))
		return pricing
	}

	// GPT-5.3 Codex 系列在目录里没有自有行时按既有业务口径落 gpt-5.2-codex。
	if registered == "gpt-5.3-codex" {
		if pricing, ok := s.lookupCatalogLocked("gpt-5.2-codex"); ok {
			logger.With(zap.String("component", "service.pricing")).
				Info(fmt.Sprintf("[Pricing] OpenAI fallback matched %s -> %s", model, "gpt-5.2-codex"))
			return pricing
		}
	}

	// 静态内置价按登记键取：目录缺行时仍落到该型号自己的价卡，不借邻档。
	if pricing := registeredOpenAIStaticCard(registered); pricing != nil {
		logger.With(zap.String("component", "service.pricing")).
			Info(fmt.Sprintf("[Pricing] OpenAI fallback matched %s -> %s(static)", model, registered))
		return pricing
	}

	// 最终回退到 DefaultTestModel：只有请求名就是默认测试型号本身（规范化后）
	// 才允许取它的目录行。任何别的名字——包括已登记大版本前缀下的未知成员
	// （gpt-5.7-nonexistent、gpt-6.9-unknown、gpt-4o-future）与走错目录的名字
	// （gpt-4o 在本目录没有自己的行）——都不得借 gpt-5.4 的价卡结算（GC320D04）：
	// 「大版本前缀命中」不是同款等价证明。自己的行由上面的精确/变体查找负责。
	defaultModel := strings.ToLower(openai.DefaultTestModel)
	if strings.EqualFold(strings.TrimSpace(model), defaultModel) {
		if pricing, ok := s.lookupCatalogLocked(defaultModel); ok {
			logger.LegacyPrintf("service.pricing", "[Pricing] OpenAI fallback to default model %s -> %s", model, defaultModel)
			return pricing
		}
	}

	return nil
}

// gpt56PreviewBase 只接受 GPT-5.6 三个已发布档位加 "-preview" 的预览拼写
// （gpt-5.6-sol-preview / terra-preview / luna-preview）：这些在
// pricing_service_test.go 的 GPT-5.6 内置价用例里作为已批准拼写存在。
// 其他 -preview 名字不由这里放行。
func gpt56PreviewBase(model string) (string, bool) {
	canonical := canonicalizeOpenAIModelAliasSpelling(model)
	for _, base := range []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"} {
		if canonical == base+"-preview" {
			return base, true
		}
	}
	return "", false
}

// registeredOpenAIStaticCard 按已登记的计费键返回该型号自己的静态内置价卡。
// 目录缺行时只落自己的卡，不借邻档或默认测试型号（GC320D04）。
// 未定义静态卡的登记键（gpt-5.2 / gpt-5.3-codex）返回 nil，交上层 fallback。
func registeredOpenAIStaticCard(registered string) *LiteLLMModelPricing {
	switch registered {
	case "gpt-6.3-astra", "gpt-6.2-astra":
		return openAIGPT62AstraFallbackPricing // Same published token rates ($8/$40 per 1M).
	case "gpt-6.2-sol":
		return openAIGPT61SolFallbackPricing // Same published token rates.
	case "gpt-6.1-terra":
		return openAIGPT61TerraFallbackPricing
	case "gpt-6.1-sol":
		return openAIGPT61SolFallbackPricing
	case "gpt-6-sol":
		return openAIGPT6SolFallbackPricing
	case "gpt-6-luna":
		return openAIGPT6LunaFallbackPricing
	case "gpt-6-astra":
		return openAIGPT6AstraFallbackPricing
	case "gpt-5.6-sol":
		return openAIGPT56SolFallbackPricing
	case "gpt-5.6-terra":
		return openAIGPT56TerraFallbackPricing
	case "gpt-5.6-luna":
		return openAIGPT56LunaFallbackPricing
	case "gpt-5.5-pro":
		return openAIGPT55ProFallbackPricing
	case "gpt-5.5":
		return openAIGPT55FallbackPricing
	case "gpt-5.4-mini":
		return openAIGPT54MiniFallbackPricing
	case "gpt-5.4-nano":
		return openAIGPT54NanoFallbackPricing
	case "gpt-5.4":
		return openAIGPT54FallbackPricing
	default:
		return nil
	}
}

// GetStatus 获取服务状态
func (s *PricingService) GetStatus() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return map[string]any{
		"model_count":  len(s.pricingData),
		"last_updated": s.lastUpdated,
		"local_hash":   s.localHash[:min(8, len(s.localHash))],
	}
}

// ForceUpdate 强制更新
func (s *PricingService) ForceUpdate() error {
	return s.downloadPricingData()
}

// getPricingFilePath 获取价格文件路径
func (s *PricingService) getPricingFilePath() string {
	return filepath.Join(s.cfg.Pricing.DataDir, "model_pricing.json")
}

// getHashFilePath 获取哈希文件路径
func (s *PricingService) getHashFilePath() string {
	return filepath.Join(s.cfg.Pricing.DataDir, "model_pricing.sha256")
}

// ListModelNamesForPlatform returns sorted catalog names for channel pricing sync.
func (s *PricingService) ListModelNamesForPlatform(platform domain.PlatformSpec) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	provider := strings.TrimSpace(platform.LiteLLMProvider)
	names := make([]string, 0)
	for name, p := range s.pricingData {
		if strings.EqualFold(p.LiteLLMProvider, provider) {
			names = append(names, name)
			continue
		}
		// Antigravity also routes Gemini models. Their catalog entries can
		// carry different provider labels (e.g. Gemini or Vertex AI).
		if platform.ID == domain.PlatformAntigravity && strings.HasPrefix(name, "gemini-") {
			if _, supported := domain.DefaultAntigravityModelMapping[name]; supported {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

// isNumeric 检查字符串是否为纯数字
func isNumeric(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
