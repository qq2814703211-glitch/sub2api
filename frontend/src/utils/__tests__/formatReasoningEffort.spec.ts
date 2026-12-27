import { i18n, loadLocaleMessages } from '@/i18n'
import { describe, expect, it } from 'vitest'
import {
  formatReasoningEffort,
  formatReasoningEffortMapping,
  reasoningEffortValuesEqual,
} from '@/utils/format'

describe('formatReasoningEffort', () => {
  it.each([['zh', '持续模式'], ['en', 'Persistent']] as const)(
    'localizes explicit persistent effort in %s without inferring other modes', async (lang, label) => {
      const previous = i18n.global.locale.value
      await loadLocaleMessages(lang)
      i18n.global.locale.value = lang
      try {
        expect(formatReasoningEffort('persistent')).toBe(label)
        expect(formatReasoningEffortMapping('persistent', 'high')).toBe(`${label} → High`)
        expect(formatReasoningEffortMapping('persistent', 'persistent')).toBe(label)
        expect(formatReasoningEffort('disabled')).toBe('Disabled')
        expect(formatReasoningEffort('none')).toBe('-')
        expect(formatReasoningEffort('')).toBe('-')
        expect(formatReasoningEffort('other')).toBe('Other')
      } finally {
        i18n.global.locale.value = previous
      }
    },
  )

  it('title-cases known effort values', () => {
    expect(formatReasoningEffort('max')).toBe('Max')
    expect(formatReasoningEffort('x-high')).toBe('XHigh')
    expect(formatReasoningEffort(null)).toBe('-')
  })
})

describe('formatReasoningEffortMapping', () => {
  it('shows a single value when requested and forwarded match', () => {
    expect(formatReasoningEffortMapping('max', 'max')).toBe('Max')
    expect(formatReasoningEffortMapping(null, 'high')).toBe('High')
  })

  it('shows requested then forwarded when mapping changed the value', () => {
    expect(formatReasoningEffortMapping('max', 'xhigh')).toBe('Max → XHigh')
    expect(formatReasoningEffortMapping('high', 'medium')).toBe('High → Medium')
  })
})

describe('reasoningEffortValuesEqual', () => {
  it('treats x-high aliases as equal', () => {
    expect(reasoningEffortValuesEqual('x-high', 'xhigh')).toBe(true)
    expect(reasoningEffortValuesEqual('max', 'xhigh')).toBe(false)
  })
})
