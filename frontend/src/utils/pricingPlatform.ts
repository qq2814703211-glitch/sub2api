/**
 * 价格同步页的「模型 → 平台」归类。
 *
 * 后端 `pricing_v2.models[model].auto/effective.provider` 是价格归属的权威来源
 * （见 `priceSyncV2ProviderOwners` 的 owner 归一），这里只把 owner 映射到站内
 * 平台 ID；没有报价行的模型（例如尚未自动采集、只建了人工价的行）回退到
 * `useModelWhitelist` 的平台模型清单。两处都识别不了就返回 null，界面只在
 * 「全部平台」下展示，绝不做模糊猜测。
 */
import { getModelsByPlatform } from '@/composables/useModelWhitelist'
import { listPlatformIds } from '@/constants/platformCatalog'

/** 后端 owner（Provider）→ 站内平台 ID。只映射本站有具体平台的 owner。 */
export const PRICING_PROVIDER_PLATFORMS: Readonly<Record<string, string>> = {
  alibaba: 'qwen',
  anthropic: 'anthropic',
  deepseek: 'deepseek',
  google: 'gemini',
  minimax: 'minimax',
  moonshotai: 'kimi',
  openai: 'openai',
  xai: 'grok',
  zhipuai: 'zhipu'
}

/** 平台清单里的具体平台，按平台目录顺序输出时用。 */
const CONCRETE_PLATFORMS = new Set(listPlatformIds())

/** 回退识别时按目录顺序扫描，先命中先得。 */
const FALLBACK_ORDER = listPlatformIds().filter((id) => Object.values(PRICING_PROVIDER_PLATFORMS).includes(id))

type QuoteLike = { provider?: string | null } | null | undefined
export type PricingModelStatusLike = {
  auto?: QuoteLike
  effective?: QuoteLike
} | null | undefined
export type PricingStatusModelsLike = Record<string, PricingModelStatusLike> | null | undefined

function providerPlatform(model: string, statusModels: PricingStatusModelsLike): string | null {
  const modelStatus = statusModels?.[model]
  for (const quote of [modelStatus?.auto, modelStatus?.effective]) {
    const provider = typeof quote?.provider === 'string' ? quote.provider.trim().toLowerCase() : ''
    const platform = PRICING_PROVIDER_PLATFORMS[provider]
    if (platform) return platform
  }
  return null
}

function whitelistPlatform(model: string): string | null {
  for (const platform of FALLBACK_ORDER) {
    if (getModelsByPlatform(platform).includes(model)) return platform
  }
  return null
}

/**
 * 一个模型所属的平台；识别不了返回 null。
 *
 * 自动报价行按业务归属（provider owner）判定，人工价行（provider=operator）
 * 或尚未采集的模型按白名单清单判定 —— 例如 qwen-flash 这类被官方目录 withhold
 * 的 SKU 仍属于 Qwen 平台的手工价表。
 */
export function platformForPricingModel(model: string, statusModels?: PricingStatusModelsLike): string | null {
  const name = model.trim()
  if (!name) return null
  return providerPlatform(name, statusModels) ?? whitelistPlatform(name)
}

/** 当前数据里出现过的平台，按平台目录顺序去重。 */
export function pricingPlatformIds(models: Iterable<string>, statusModels?: PricingStatusModelsLike): string[] {
  const found = new Set<string>()
  for (const model of models) {
    const platform = platformForPricingModel(model, statusModels)
    if (platform && CONCRETE_PLATFORMS.has(platform)) found.add(platform)
  }
  return listPlatformIds().filter((id) => found.has(id))
}
