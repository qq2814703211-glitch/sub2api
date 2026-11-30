import { describe, expect, it, vi } from 'vitest'
import { providerGradient, useChannelMonitorFormat } from '../useChannelMonitorFormat'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key }),
}))

describe('useChannelMonitorFormat provider mappings', () => {
  const {
    providerLabel,
    providerBadgeClass,
    providerPickerClass,
  } = useChannelMonitorFormat()

  it('labels qwen and keeps unknown providers on the raw-value fallback', () => {
    expect(providerLabel('qwen')).toBe('monitorCommon.providers.qwen')
    expect(providerLabel('mystery-provider')).toBe('mystery-provider')
    expect(providerLabel('')).toBe('-')
  })

  it('gives qwen the violet brand badge and picker treatment', () => {
    expect(providerBadgeClass('qwen')).toContain('violet')
    expect(providerPickerClass('qwen', true)).toContain('violet')
    expect(providerPickerClass('qwen', false)).toContain('violet')
    expect(providerGradient('qwen')).toContain('violet')
  })

  it('does not change other providers or the neutral fallback', () => {
    expect(providerBadgeClass('openai')).toContain('emerald')
    expect(providerBadgeClass('opencode_go')).toContain('amber')
    expect(providerBadgeClass('mystery-provider')).toContain('gray')
    expect(providerGradient('mystery-provider')).toContain('gray')
  })
})
