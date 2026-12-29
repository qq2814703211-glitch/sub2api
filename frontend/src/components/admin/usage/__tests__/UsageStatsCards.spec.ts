import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'

import UsageStatsCards from '../UsageStatsCards.vue'

const messages: Record<string, string> = {
  'usage.totalRequests': 'Total Requests',
  'usage.inSelectedRange': 'in selected range',
  'usage.totalTokens': 'Total Tokens',
  'usage.in': 'In',
  'usage.out': 'Out',
  'usage.cacheTotal': 'Cache',
  'usage.cacheBreakdown': 'Cache Token Breakdown',
  'usage.cacheCreationTokensLabel': 'Cache Creation',
  'usage.cacheReadTokensLabel': 'Cache Read',
  'usage.totalCost': 'Total Cost',
  'usage.accountCost': 'Cost',
  'usage.standardCost': 'Standard',
  'usage.avgDuration': 'Avg Duration',
  'admin.accounts.stats.costSources.upstreamKey': 'Actual charge on linked Key bill',
  'admin.accounts.stats.costSources.upstreamKeyEstimated': 'Estimate from linked Key bill',
  'admin.accounts.stats.costSources.requestSnapshot': 'Calculated from request history',
}

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => messages[key] ?? key,
    }),
  }
})

const stats = {
  total_requests: 1,
  total_input_tokens: 100,
  total_output_tokens: 50,
  total_cache_tokens: 34,
  total_cache_creation_tokens: 12,
  total_cache_read_tokens: 22,
  total_tokens: 184,
  total_cost: 0.003,
  total_actual_cost: 0.002,
  total_account_cost: 0.001,
  average_duration_ms: 250,
}

describe('UsageStatsCards', () => {
  it.each([
    ['upstream_key', 'Actual charge on linked Key bill', '$0.0010'],
    ['upstream_key_estimated', 'Estimate from linked Key bill', '$0.0010*'],
    ['request_snapshot', 'Calculated from request history', '$0.0010'],
  ] as const)('shows the account cost from %s', (cost_source, label, amount) => {
    const wrapper = mount(UsageStatsCards, {
      props: { stats: { ...stats, cost_source }, showAccountCost: true },
    })

    expect(wrapper.get('.text-orange-500').text()).toBe('Cost ' + amount)
    expect(wrapper.get('.text-emerald-600').text()).toBe('$0.0020')
    expect(wrapper.text()).toContain('Standard $0.0030')
    expect(wrapper.text()).toContain(label)
  })

  it('keeps the existing account cost display when the source is missing', () => {
    const wrapper = mount(UsageStatsCards, {
      props: { stats: { ...stats, total_account_cost: 0 }, showAccountCost: true },
    })

    expect(wrapper.get('.text-orange-500').text()).toBe('Cost $0.0000')
    expect(wrapper.text()).not.toContain('Calculated from request history')
  })

  it('hides the account amount and source without the admin opt-in', () => {
    const wrapper = mount(UsageStatsCards, {
      props: { stats: { ...stats, cost_source: 'upstream_key_estimated' }, strikeStandardCost: true },
    })

    expect(wrapper.text()).not.toContain('$0.0010')
    expect(wrapper.text()).not.toContain('Estimate from linked Key bill')
    expect(wrapper.get('.text-emerald-600').text()).toBe('$0.0020')
    expect(wrapper.get('.line-through').text()).toBe('$0.0030')
  })

  it('shows cache token breakdown values', () => {
    const wrapper = mount(UsageStatsCards, {
      props: {
        stats,
      },
      global: {
        stubs: {
          Icon: true,
          Teleport: true,
        },
      },
    })

    const text = wrapper.text()
    expect(text).toContain('Cache: 34')
    expect(text).toContain('Cache Token Breakdown')
    expect(text).toContain('Cache Creation')
    expect(text).toContain('12')
    expect(text).toContain('Cache Read')
    expect(text).toContain('22')
  })

  it('keeps the cache tooltip out of the layout while it is hidden', () => {
    const wrapper = mount(UsageStatsCards, {
      props: {
        stats,
      },
      global: {
        stubs: {
          Icon: true,
          Teleport: true,
        },
      },
    })

    // 浮层挂到 body 且默认 display: none，固定宽度不会撑宽窄屏页面
    const tooltip = wrapper.get('[role="tooltip"]')
    expect(tooltip.isVisible()).toBe(false)
  })
})
