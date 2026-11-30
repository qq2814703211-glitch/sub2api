import { describe, expect, it } from 'vitest'
import {
  DEFAULT_QWEN_ENDPOINT,
  PROVIDER_QWEN,
  PROVIDERS,
  QUOTA_ONLY_PROVIDERS,
} from '../channelMonitor'
import enDashboard from '../../i18n/locales/en/dashboard'
import zhDashboard from '../../i18n/locales/zh/dashboard'

describe('channel monitor provider registry', () => {
  it('registers qwen once and keeps it probe-capable', () => {
    expect(PROVIDER_QWEN).toBe('qwen')
    expect(PROVIDERS.filter((provider) => provider === 'qwen')).toHaveLength(1)
    expect(QUOTA_ONLY_PROVIDERS).not.toContain('qwen')
    expect(DEFAULT_QWEN_ENDPOINT).toBe('https://dashscope.aliyuncs.com/compatible-mode/v1')
  })

  it('has the Qwen display label in both locales', () => {
    expect(enDashboard.monitorCommon.providers.qwen).toBe('Qwen')
    expect(zhDashboard.monitorCommon.providers.qwen).toBe('Qwen')
  })
})
