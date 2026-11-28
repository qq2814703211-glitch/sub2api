// Units describe the API contract. Prices are supplied by the group or the server.
export const deepseekTools = [
  { id: 'search', field: 'search_price_per_1k', unit: 'perUnitRequest' },
  { id: 'fetch', field: 'fetch_price_per_1k', unit: 'perUnitRequest' },
  { id: 'ocr', field: 'ocr_price_per_1k_pages', unit: 'perUnitPage' },
  { id: 'asr', field: 'audio_stt_price_per_hour', unit: 'perUnitHour' },
  { id: 'tts', field: 'audio_tts_price_per_million_chars', unit: 'perUnitMillionChars' },
] as const

export function deepseekTool(model: string) {
  return deepseekTools.find(tool => model === `deepseek-tools-${tool.id}`)
}

type PriceField = typeof deepseekTools[number]['field']
type OptionalPrice = number | null | ''
type StoredPricing = Partial<Record<PriceField, number | null>> & {
  tool_rate_independent?: boolean
  tool_rate_multiplier?: number | null
}
export function deepseekPricingForm(group: StoredPricing = {}) {
  const prices = {} as Record<PriceField, OptionalPrice>
  for (const { field } of deepseekTools) prices[field] = group[field] ?? null
  return { ...prices, tool_rate_independent: group.tool_rate_independent ?? false,
    tool_rate_multiplier: (group.tool_rate_multiplier ?? 1) as number | '' }
}
export type DeepseekPricingForm = ReturnType<typeof deepseekPricingForm>

export function serializeDeepseekPricing(form: DeepseekPricingForm, updating: boolean) {
  const prices = {} as Record<PriceField, number | null>
  for (const { field } of deepseekTools) {
    const price = form[field]
    prices[field] = price === '' || price === null ? (updating ? -1 : null) : price
  }
  return { ...prices, tool_rate_independent: form.tool_rate_independent,
    tool_rate_multiplier: form.tool_rate_multiplier === '' ? 1 : form.tool_rate_multiplier }
}
