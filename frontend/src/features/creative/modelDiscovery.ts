export const discoveryPath = '/v1/models?include=image_protocols'
export type ImageProtocol = 'openai' | 'grok' | 'gemini'

export function isImageProtocol(value: unknown): value is ImageProtocol {
  return value === 'openai' || value === 'grok' || value === 'gemini'
}

export interface DiscoveredModelMeta {
  id: string
  imageProtocols?: ImageProtocol[]
  /** Present when image_protocols contained unsupported or malformed metadata. */
  imageProtocolMetadata?: 'unknown' | 'partial' | 'malformed'
  preferredImageProtocol?: ImageProtocol
  supportsReasoningEffort?: boolean
  reasoningEffort?: string
  reasoningEfforts?: { value: string; label?: string; default?: boolean }[]
}

function normalizeEffortEntries(
  raw: unknown,
): { value: string; label?: string; default?: boolean }[] | undefined {
  if (!Array.isArray(raw)) return undefined
  const list: { value: string; label?: string; default?: boolean }[] = []
  for (const item of raw) {
    if (typeof item === 'string' && item.trim()) {
      list.push({ value: item.trim() })
    } else if (item && typeof item === 'object') {
      const rec = item as { value?: unknown; label?: unknown; default?: unknown }
      const value = String(rec.value ?? '').trim()
      if (!value) continue
      list.push({
        value,
        ...(typeof rec.label === 'string' ? { label: rec.label } : {}),
        ...(rec.default === true ? { default: true } : {}),
      })
    }
  }
  return list.length ? list : undefined
}

export function decodeModelMeta(payload: { data?: Record<string, unknown>[] } | null) {
  if (!Array.isArray(payload?.data)) return []
  const seen = new Set<string>()
  const meta: DiscoveredModelMeta[] = []
  for (const entry of payload?.data ?? []) {
    const id = String(entry?.id ?? entry?.model ?? '').trim()
    if (!id || seen.has(id)) continue
    seen.add(id)
    const supportsRaw = entry?.supports_reasoning_effort ?? entry?.supportsReasoningEffort
    const effortRaw = entry?.reasoning_effort ?? entry?.reasoningEffort
    const effortsRaw = entry?.reasoning_efforts ?? entry?.reasoningEfforts
    const reasoningEfforts = normalizeEffortEntries(effortsRaw)
    const raw = entry.image_protocols
    const protocols = Array.isArray(raw) ? [...new Set(raw.filter(isImageProtocol))] : []
    let imageProtocolMetadata: DiscoveredModelMeta['imageProtocolMetadata']
    if (raw !== undefined) {
      if (!Array.isArray(raw) || raw.some(value => typeof value !== 'string' || !value.trim())) {
        imageProtocolMetadata = 'malformed'
      } else if (raw.some(value => !isImageProtocol(value))) {
        imageProtocolMetadata = protocols.length ? 'partial' : 'unknown'
      }
    }
    const preferred = entry.preferred_image_protocol
    meta.push({
      // Reserve [] for an explicit denial, never a lossy conversion of future values.
      ...(Array.isArray(raw) && (!raw.length || protocols.length) ? { imageProtocols: protocols } : {}),
      ...(imageProtocolMetadata ? { imageProtocolMetadata } : {}),
      ...(isImageProtocol(preferred) ? { preferredImageProtocol: preferred } : {}),
      id,
      ...(typeof supportsRaw === 'boolean' ? { supportsReasoningEffort: supportsRaw } : {}),
      ...(typeof effortRaw === 'string' && effortRaw.trim() ? { reasoningEffort: effortRaw.trim() } : {}),
      ...(reasoningEfforts ? { reasoningEfforts } : {}),
    })
  }
  meta.sort((a, b) => a.id.localeCompare(b.id))
  return meta
}