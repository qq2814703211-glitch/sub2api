import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import type { RouteRecordRaw } from 'vue-router'

const captured = vi.hoisted(() => ({ routes: [] as unknown[] }))

vi.mock('vue-router', () => ({
  createWebHistory: vi.fn(() => ({})),
  createRouter: vi.fn((options: { routes: unknown[] }) => {
    captured.routes = options.routes
    return {
      beforeEach: vi.fn(),
      afterEach: vi.fn(),
      onError: vi.fn()
    }
  })
}))

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({}) }))
const appStore = reactive({
  publicSettingsLoaded: true,
  cachedPublicSettings: null as { table_default_page_size: number } | null,
  fetchPublicSettings: vi.fn()
})
vi.mock('@/stores/app', () => ({ useAppStore: () => appStore }))
vi.mock('@/stores/adminSettings', () => ({
  useAdminSettingsStore: () => ({ customMenuItems: [] })
}))
vi.mock('@/stores/adminCompliance', () => ({ useAdminComplianceStore: () => ({}) }))
vi.mock('@/composables/useNavigationLoading', () => ({
  useNavigationLoadingState: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false }
  }),
  useNavigationLoading: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false }
  })
}))
vi.mock('@/composables/useRoutePrefetch', () => ({
  useRoutePrefetch: () => ({
    triggerPrefetch: vi.fn(),
    cancelPendingPrefetch: vi.fn(),
    resetPrefetchState: vi.fn()
  })
}))
vi.mock('@/api/setup', () => ({ getSetupStatus: vi.fn() }))

it('O01 上游监控和渠道监控是两个管理员页面', async () => {
  await import('@/router')
  for (const path of ['/admin/channels/monitor', '/admin/upstream-monitor']) {
    const route = (captured.routes as RouteRecordRaw[]).find((r) => r.path === path)
    expect(route?.meta, path).toMatchObject({ requiresAuth: true, requiresAdmin: true })
  }
})
import { enableAutoUnmount, mount, flushPromises } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { defineComponent, nextTick, reactive } from 'vue'
import zh from '@/i18n/locales/zh/admin/upstreamMonitor'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import type { BillingHistory, BillingSeriesPoint, DailyProfit } from '@/api/admin/upstreamMonitor'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
import SpendHistoryChart from '@/components/admin/upstreamMonitor/SpendHistoryChart.vue'
import RefreshIntervalEditor from '@/components/admin/upstreamMonitor/RefreshIntervalEditor.vue'
import HelpTooltip from '@/components/common/HelpTooltip.vue'

enableAutoUnmount(afterEach)
const http = vi.hoisted(() => ({ get: vi.fn(), patch: vi.fn(), post: vi.fn(), put: vi.fn(), delete: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: http }))
vi.mock('@/components/layout/AppLayout.vue', () => ({
  default: { template: '<main><slot/></main>' }
}))
const copy = zh.upstreamMonitor
const checked = '2026-12-01T10:00:00Z'
const due = '2026-12-01T10:05:00Z'
const amount = (value: string | null, currency = 'USD') => ({ value, currency })
const channel = {
  id: 4,
  name: 'North',
  display_name: 'North',
  revision: 3,
  type: 'sub2api',
  balance: amount('0'),
  today_spent: amount(null),
  monitor_enabled: true,
  refresh_status: 'partial',
  refresh_interval_seconds: 300,
  next_refresh_at: due,
  last_checked_at: checked,
  last_success_at: '2026-12-01T09:55:00Z',
  balance_observed_at: checked,
  last_error: 'costs: timeout; rates: forbidden (status 403)'
}
const group = {
  group_id: 8,
  channel_id: 4,
  name: 'Gold',
  status: 'active',
  revision: 2,
  effective_base_ratio: '0.25'
}
const day = '2026-11-30'
const today = '2026-12-01'
const siteTimezone = 'Asia/Shanghai'
const profitFixture = (selectedDay = today, reportToday = today): DailyProfit => ({
  day: selectedDay,
  today: reportToday,
  timezone: siteTimezone,
  as_of: checked,
  currency: 'USD',
  total: { site_spend: selectedDay === today ? '9007199254740993.000000000001' : '4', upstream_cost: '5', profit: '-0.000000000012', partial: true },
  observed_channels: 1,
  total_channels: 2,
  key_only_channels: 0,
  unattributed_spend: '0.000000001',
  channels: { 4: { site_spend: selectedDay === today ? '3.1' : '6', upstream_cost: '4', profit: '-0.9', inferred: true, cost_source: 'account' } },
  groups: { 8: { site_spend: '1.02', upstream_cost: null, profit: null, reason: 'shared_group' } },
  bindings: {},
  keys: {}
})
const profitReads = () => http.get.mock.calls.filter(([path]) => path.endsWith('/daily-profit'))
const overviewQueries = () => http.get.mock.calls.filter(([path]) => path.endsWith('/overview'))
  .map(([, options]) => options.paramsSerializer.serialize({ ...options.params, timezone: 'Pacific/Honolulu' }))
const historyReads = () => http.get.mock.calls.filter(([path]) => path.endsWith('/billing-history'))
const historyQuery = (from: string, to: string) => ({ from, to, include: 'overview' })

function billingHistoryFixture(params: { from: string; to: string }, reports: DailyProfit[]): BillingHistory {
  const points = reports.filter(report => report.day >= params.from && report.day <= params.to)
  return {
    as_of: checked,
    timezone: siteTimezone,
    billing_series: points.map(({ day, snapshot_at, total, observed_channels, total_channels, key_only_channels, unattributed_spend }) => ({
      day, snapshot_at, total, observed_channels, total_channels, key_only_channels, unattributed_spend
    })),
    daily_overviews: Object.fromEntries(points.map(({ day, channels, groups }) => [day, { channels, groups }]))
  }
}

beforeEach(() => {
  vi.clearAllMocks()
  http.get.mockImplementation(async (path: string, opts) => {
    const selected = opts?.params?.day === day
    if (path.endsWith('/daily-profit')) return { data: profitFixture(opts?.params?.day) }
    if (path.endsWith('/channels'))
      return {
        data: {
          items: [
            { ...channel, groups: [group] },
            { ...channel, id: 5, name: 'West', display_name: 'West', monitor_enabled: false, balance: amount('6', 'CNY'), next_refresh_at: null, last_error: '' }
          ]
        }
      }
    if (path.endsWith('/overview'))
      return {
        data: {
          as_of: checked,
          timezone: siteTimezone,
          default_refresh_interval_seconds: 300,
          series: [{ day, currency: 'USD', amount: amount(null) }],
          today,
          selected_day: opts?.params?.day || today,
          selected_spend: [
            { channel_id: 4, channel_name: 'North', spent: amount(selected ? '7.25' : null) },
            { channel_id: 5, channel_name: 'West', spent: amount('0') }
          ],
          current_balances: [
            { channel_id: 4, channel_name: 'North', balance: amount('0') },
            { channel_id: 5, channel_name: 'West', balance: amount('6', 'CNY') }
          ]
        }
      }
    if (path.endsWith('/billing-history')) {
      return {
        data: {
          timezone: siteTimezone,
          as_of: checked,
          billing_series: [day, today].filter(date => date >= opts.params.from && date <= opts.params.to).map(date => {
            const report = profitFixture(date)
            return {
              day: date,
              total: { ...report.total, site_spend: '7.25' },
              unattributed_spend: report.unattributed_spend,
              observed_channels: report.observed_channels,
              key_only_channels: report.key_only_channels,
              total_channels: report.total_channels
            }
          })
        }
      }
    }
    if (path.endsWith('/pinned-groups')) return { data: { items: [group] } }
    if (path.endsWith('/groups'))
      return { data: { items: [{ ...group, stable_key: 'rid:9', pinned: false }] } }
    if (path.endsWith('/credential'))
      return { data: { has_credential: true, credential_mode: 'token', state: 'wrapped' } }
    if (path.endsWith('/rate-changes'))
      return {
        data: {
          items: [{ id: 1, model_name: 'Standard', old_ratio: 1, new_ratio: 0.25 }],
          page: 1,
          pages: 1
        }
      }
    if (path.endsWith('/announcements'))
      return {
        data: {
          items: [{ id: 1, title: 'Update', content: 'New rates' }],
          upstream_state: 'unavailable',
          page: 1,
          pages: 1
        }
      }
    if (path.endsWith('/bindings'))
      return {
        data: {
          active_account_count: 1,
          accounts_by_group: { 8: 1 },
          upstream_summary: {
            today: '0',
            selected: null,
            total: '0.53',
            currency: 'USD',
            key_count: 1,
            shared_key_count: 1
          },
          selected_day: opts?.params?.day || today,
          currency: 'USD',
          rows: [
            {
              account_name: 'Lily',
              group_name: 'Gold',
              binding_id: 1,
              today_local_cost: '1.5',
              selected_local_cost: '0',
              total_local_cost: '2.4',
              remote_key_id: 8,
              upstream_selected_debit: null,
              upstream_today_debit: '0',
              upstream_total_debit: '0.53',
              upstream_coverage_from: '2026-10-01',
              upstream_coverage_to: '2026-12-01',
              upstream_shared: true,
              upstream_shared_account_count: 2
            }
          ],
          history: [{ account_name: 'Lily', group_name: 'Silver', local_cost: '0.5' }]
        }
      }
    return {
      data: {
        ID: 4,
        Name: 'North',
        Type: 'sub2api',
        Revision: 3,
        SiteURL: 'https://example.invalid',
        Notes: 'note',
        MonitorEnabled: true
      }
    }
  })
})
async function render(locale: 'zh' | 'en' = 'zh') {
  await import('@/router')
  const route = (captured.routes as RouteRecordRaw[]).find(
    (r) => r.path === '/admin/upstream-monitor'
  )
  expect(route?.component).toBeDefined()
  const View = (
    await (route!.component as () => Promise<{ default: ReturnType<typeof defineComponent> }>)()
  ).default
  const w = mount(View, {
    global: {
      plugins: [
        createI18n({ legacy: false, locale, messages: { zh: { admin: zh }, en: { admin: en } }, missingWarn: false, fallbackWarn: false })
      ],
      stubs: { teleport: true, DateRangePicker: true, SpendHistoryChart: true, Icon: true, RouterLink: true }
    }
  })
  await flushPromises()
  return w
}
it('O02 搜索只过滤渠道列表', async () => {
  const w = await render()
  expect(w.findAll('[data-channel-id]')).toHaveLength(2)
  await w.get('input[type=search]').setValue('West')
  expect(w.findAll('[data-channel-id]')).toHaveLength(1)
  expect(w.get('[data-channel-id]').text()).toContain('West')
  w.unmount()
})
it('O03 余额、全站每日利润和历史账单在同一分区，兼容旧接口仅返回图表时逐日加载', async () => {
  const w = await render()
  const overview = w.get('[aria-labelledby=upmon-overview-title]')
  const sections = ['[data-balances]', '[data-profit-overview]', '[data-billing-history]']
  expect(overview.findAll(sections.join(', ')).map(section => section.element))
    .toEqual(sections.map(selector => overview.get(selector).element))
  const history = overview.get('[data-billing-history]')
  expect(history.attributes()).toHaveProperty('open')
  expect(history.get('summary').text()).toBe(copy.spendHistory)
  const chart = w.getComponent(SpendHistoryChart)
  expect(chart.props('billingSeries').map(point => point.day)).toEqual([day, today])
  expect(chart.props('billingSeries').find(point => point.day === day)?.total.site_spend).toBe('7.25')
  expect(chart.props('selectedDay')).toBe(today)
  await w.get('[data-spend] select').setValue(day)
  await flushPromises()
  expect(chart.props('selectedDay')).toBe(day)
  expect(chart.props('billingSeries').find(point => point.day === day)?.total).toEqual(profitFixture(day).total)
  expect(chart.props('billingSeries').find(point => point.day === today)?.total).toEqual(profitFixture().total)
  expect(w.get('[data-billing-channel="4"] [data-profit-field=site_spend]').text()).toBe('USD 6.00*')
  expect(w.get('[data-billing-channel="4"] [data-profit-field=upstream_cost]').text()).toBe('USD 4.00')
  expect(w.get('[data-billing-channel="4"] [data-profit-field=profit]').text()).toBe('USD -0.90*')
  expect(w.get('[data-billing-channel="5"]').text()).toContain('West')
  expect(overviewQueries()).toEqual(['', 'day=2026-11-30'])
  expect(historyReads()).toHaveLength(1)
  expect(http.get.mock.calls.filter(([p]) => p.endsWith('/channels'))).toHaveLength(1)
  w.unmount()
})

it('共享站点业务日与单日报表，精确显示总计、渠道和行内分组', async () => {
  const w = await render()
  const report = w.get('[data-profit-overview]')
  const date = report.get<HTMLInputElement>('[data-profit-date]')
  expect(date.element.value).toBe(today)
  expect(date.attributes('max')).toBe(today)
  expect(report.text()).toContain('消费额度')
  expect(report.get('[data-profit-field=site_spend]').text()).toBe('USD 9007199254740993.000000000001')
  expect(report.get('[data-profit-field=profit]').text()).toBe('USD -0.000000000012')
  expect(report.text()).toContain('已采集成本的渠道 1/2')
  expect(report.text()).toContain('未归属站内消费 USD 0.000000001')
  const channelProfit = w.get('[data-channel-profit="4"]')
  expect(channelProfit.findAll('p')).toHaveLength(0)
  expect(channelProfit.get('[data-profit-field=site_spend] [data-profit-estimate]').exists()).toBe(true)
  expect(channelProfit.get('[data-profit-field=profit] [data-profit-estimate]').exists()).toBe(true)
  expect(channelProfit.find('[data-profit-field=upstream_cost] [data-profit-estimate]').exists()).toBe(false)
  expect(channelProfit.get('[data-profit-field=site_spend] button[data-profit-source]').attributes('data-profit-source')).toBe(copy.profit.inferred)
  expect(channelProfit.get('[data-profit-field=upstream_cost] button[data-profit-source]').attributes('data-profit-source')).toBe(copy.profit.costSources.account)
  const metrics = w.get('[data-group-id="8"]')
  expect(metrics.get('[data-profit-field=site_spend]').text()).toBe('USD 1.02')
  expect(metrics.get('[data-profit-reason=shared_group]').text()).toBe(copy.profit.reasons.shared_group)
  expect(profitReads()).toHaveLength(1)
  const [, options] = profitReads()[0]
  expect(options.params).toEqual({})
  expect(options.paramsSerializer.serialize({ timezone: 'Europe/London' })).toBe('')
  const [, overview] = http.get.mock.calls.find(([path]) => path.endsWith('/overview'))!
  expect(overview.params).toEqual({ from: '', to: '', day: '' })
  expect(overview.paramsSerializer.serialize({ ...overview.params, timezone: 'Europe/London' })).toBe('')
  const [, history] = historyReads()[0]
  expect(history.paramsSerializer.serialize({ ...history.params, timezone: 'Europe/London' })).toBe('from=2026-11-25&to=2026-12-01&include=overview')

  w.getComponent(SpendHistoryChart).vm.$emit('select', day)
  await flushPromises()
  expect(date.element.value).toBe(day)
  expect(report.get('[data-profit-field=site_spend]').text()).toBe('USD 4.00')
  expect(w.get('[data-channel-profit="4"] [data-profit-field=site_spend]').text()).toContain('USD 6.00')
  expect(w.get('[data-balances]').text()).toContain('USD 0.00')
  expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }])
  expect(overviewQueries()).toEqual(['', 'day=2026-11-30'])
})

it.each(['zh', 'en'] as const)('分别展示成本覆盖、成本来源和估算，切日同步更新 (%s)', async (locale) => {
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/daily-profit')) return original(path, opts)
    const report = profitFixture(opts.params.day)
    if (report.day === today) {
      report.observed_channels = 17
      report.total_channels = 26
      report.key_only_channels = 6
      report.total.cost_source = 'mixed'
      report.total.missing_costs = true
      report.channels[4] = { ...report.channels[4], inferred: false, partial: true, key_only: true, cost_source: 'api_key' }
      report.channels[5] = { site_spend: '2', upstream_cost: '1', profit: '1', partial: true, cost_source: 'account' }
      report.groups[8] = { site_spend: '1.02', upstream_cost: null, profit: null, reason: 'unverified_rate' }
    } else {
      report.total = { ...report.total, cost_estimated: true, cost_source: 'mixed' }
      report.channels[4] = { ...report.channels[4], inferred: false, cost_estimated: true, cost_source: 'snapshot' }
      report.channels[5] = { site_spend: '2', upstream_cost: null, profit: null, cost_estimated: true, reason: 'timezone_mismatch' }
      report.groups[8] = { site_spend: '1.02', upstream_cost: '0.12', profit: '0.90', cost_source: 'account_key', partial: true }
    }
    return { data: report }
  })
  const strings = (locale === 'zh' ? zh : en).upstreamMonitor.profit
  const w = await render(locale)
  const report = w.get('[data-profit-overview]')
  expect(report.text()).toContain('17/26')
  expect(report.get('[data-profit-key-coverage]').text()).toBe(strings.keyOnlyCoverage.replace('{count}', '6'))
  expect(report.text()).toContain(strings.unattributed.replace('{amount}', 'USD 0.000000001'))
  const channel = w.get('[data-channel-profit="4"]')
  const otherChannel = w.get('[data-channel-profit="5"]')
  const group = w.get('[data-group-id="8"]')
  expect(channel.get('[data-profit-key-only]').text()).toBe(strings.keyOnly)
  expect(w.get('[data-billing-channel="4"] [data-profit-key-only]').text()).toBe(strings.keyOnly)
  expect(report.text()).toContain(strings.knownProfit)
  const source = channel.get('[data-profit-field=upstream_cost] button[data-profit-source]')
  expect(source.text()).toBe('USD 4.00')
  expect(source.attributes('data-profit-source')).toBe(strings.costSources.api_key)
  expect(source.find('[role=tooltip]').exists()).toBe(false)
  for (const event of ['mouseenter', 'focus', 'click']) {
    await source.trigger(event)
    const tooltip = source.get('[role=tooltip]')
    expect(tooltip.text()).toBe(strings.costSources.api_key)
    expect(tooltip.attributes('id')).toBe(source.attributes('aria-describedby'))
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await nextTick()
    expect(source.find('[role=tooltip]').exists()).toBe(false)
  }
  expect(otherChannel.get('[data-profit-field=upstream_cost] button').attributes('data-profit-source')).toBe(strings.costSources.account)
  expect(report.get('[data-profit-field=upstream_cost] button').attributes('data-profit-source')).toBe(strings.costSources.mixed)
  expect(w.findAll('[data-profit-estimate]')).toHaveLength(0)
  expect(group.get('[data-profit-reason=unverified_rate]').text()).toBe(strings.reasons.unverified_rate)

  await report.get('[data-profit-date]').setValue(day)
  await flushPromises()
  expect(report.find('[data-profit-key-coverage]').exists()).toBe(false)
  expect(channel.find('[data-profit-key-only]').exists()).toBe(false)
  expect(otherChannel.get('[data-profit-reason=timezone_mismatch]').text()).toBe(strings.reasons.timezone_mismatch)
  expect(w.get('[data-billing-channel="5"] [data-profit-reason=timezone_mismatch]').text()).toBe(strings.reasons.timezone_mismatch)
  expect(w.get('[data-billing-channel="5"] [data-profit-field=upstream_cost] [aria-hidden=true]').text()).toBe('—')
  expect(otherChannel.findAll('[data-profit-estimate]')).toHaveLength(0)
  expect(group.findAll('[data-profit-estimate]')).toHaveLength(0)
  expect(group.get('[data-profit-field=upstream_cost] button[data-profit-source]').attributes('data-profit-source')).toBe(strings.costSources.account_key)
  for (const [scope, description] of [
    [report, strings.mixedEstimatedCost],
    [channel, strings.costSources.snapshot],
    [w.get('[data-billing-channel="4"]'), strings.costSources.snapshot]
  ] as const) {
    expect(scope.find('[data-profit-field=site_spend] [data-profit-estimate]').exists()).toBe(false)
    for (const field of ['upstream_cost', 'profit']) {
      const value = scope.get(`[data-profit-field=${field}]`)
      expect(value.get('button').attributes('data-profit-source')).toBe(description)
      expect(value.get('[data-profit-estimate]').text()).toBe('*')
    }
  }
})

it('区分登录后按名称查询、按倍率补录和漏采的 Key', async () => {
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/daily-profit')) return original(path, opts)
    const report = profitFixture()
    report.channels[4] = { site_spend: '5', upstream_cost: '4', profit: '1', cost_source: 'newapi_key', missing_costs: true, key_only: true }
    report.groups[8] = { site_spend: '5', upstream_cost: '4', profit: '1', cost_source: 'api_key', cost_estimated: true }
    return { data: report }
  })
  const w = await render()
  const channel = w.get('[data-channel-profit="4"]')
  expect(channel.get('[data-profit-missing-keys]').text()).toBe(copy.profit.missingKeys)
  expect(channel.find('[data-profit-estimate]').exists()).toBe(false)
  expect(channel.get('[data-profit-field=upstream_cost] button').attributes('data-profit-source')).toBe(copy.profit.costSources.newapi_key)
  const group = w.get('[data-group-id="8"]')
  expect(group.findAll('[data-profit-estimate]')).toHaveLength(2)
  expect(group.get('[data-profit-field=upstream_cost] button').attributes('data-profit-source')).toBe(copy.profit.estimatedKeyProbe)
})

it.each([true, false])('仅在渠道列名旁提供估算说明 (桌面 %s)', async (desktop) => {
  const matchMedia = window.matchMedia.bind(window)
  const viewport = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({
    ...matchMedia(query), matches: desktop
  }))
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/daily-profit')) return original(path, opts)
    const report = profitFixture(opts.params.day)
    report.channels[5] = { ...report.channels[4], partial: true }
    report.groups[8] = { ...report.groups[8], inferred: true }
    return { data: report }
  })
  try {
    const w = await render()
    const channels = w.get('[aria-labelledby=upmon-channels-title]')
    const headers = channels.findAllComponents(HelpTooltip).filter(tooltip => !tooltip.props('inline'))
    expect(headers).toHaveLength(2)
    expect(channels.findAll('th button')).toHaveLength(desktop ? 2 : 0)
    expect(channels.get('[data-group-id="8"] [data-profit-field=site_spend] [data-profit-estimate]').exists()).toBe(true)
    for (const row of channels.findAll('[data-channel-profit]')) {
      expect(row.findAll('p')).toHaveLength(0)
    }
    const buttons = headers.map(tooltip => tooltip.get('button'))
    for (const [index, basis] of [copy.profit.groupBasis, copy.profit.channelBasis].entries()) {
      const button = buttons[index]
      const tooltip = () => channels.get(`[id="${button.attributes('aria-describedby')}"]`)
      expect(tooltip().isVisible()).toBe(false)
      await button.trigger(desktop ? 'focus' : 'click')
      expect(tooltip().isVisible()).toBe(true)
      expect(tooltip().text()).toContain(basis)
      expect(tooltip().text()).toContain(copy.profit.estimateNote)
      document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
      await nextTick()
      expect(tooltip().isVisible()).toBe(false)
    }
    w.unmount()
  } finally {
    viewport.mockRestore()
  }
})

it('快速切日忽略迟到日报，各处不显示上一日金额，刷新保留历史日', async () => {
  const original = http.get.getMockImplementation()!
  let finishOld!: (response: { data: DailyProfit }) => void
  const old = new Promise<{ data: DailyProfit }>((resolve) => { finishOld = resolve })
  const earlier = '2026-11-22'
  let earlierSales = '8.25'
  http.get.mockImplementation((path: string, opts) => {
    if (path.endsWith('/daily-profit') && opts.params.day === day) return old
    if (path.endsWith('/daily-profit') && opts.params.day === earlier) {
      const report = profitFixture(earlier)
      report.channels[4].site_spend = earlierSales
      return Promise.resolve({ data: report })
    }
    return original(path, opts)
  })
  http.post.mockResolvedValueOnce({ data: { items: [{ channel_id: 4, applied: true }] } })
  const w = await render()
  const date = w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]')
  await date.setValue(day)
  expect(w.get('[data-channel-profit="4"] [data-profit-field=site_spend]').text()).not.toContain('3.10')
  const billing = w.get('[data-billing-channel="4"] [data-profit-field=site_spend]')
  expect(billing.text()).toContain(copy.profit.loading)
  expect(billing.text()).not.toContain('3.10')
  await date.setValue(earlier)
  await flushPromises()
  finishOld({ data: profitFixture(day) })
  await flushPromises()
  expect(billing.text()).toBe('USD 8.25*')

  earlierSales = '9.75'
  await w.findAll('button').find((b) => b.text().includes(copy.allRefresh))!.trigger('click')
  await flushPromises()
  expect(date.element.value).toBe(earlier)
  expect((w.get('[data-spend] select').element as HTMLSelectElement).value).toBe(earlier)
  expect(billing.text()).toBe('USD 9.75*')
  const chart = w.getComponent(SpendHistoryChart)
  expect(chart.props('days')).not.toContain(earlier)
  expect(chart.props('billingSeries').find(point => point.day === earlier)?.total).toEqual(profitFixture(earlier).total)
  expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }, { day: earlier }, { day: earlier }])
  expect(overviewQueries()).toEqual(['', 'day=2026-11-30', 'day=2026-11-22', 'day=2026-11-22'])
  expect(historyReads()).toHaveLength(2)
})

it('已读日期往返直接显示缓存，始终显示最新总览余额', async () => {
  const original = http.get.getMockImplementation()!
  const earlier = '2026-11-22'
  let balance = '17'
  http.get.mockImplementation(async (path: string, opts) => {
    const response = await original(path, opts)
    if (path.endsWith('/overview')) {
      response.data.as_of = opts.params.day === earlier ? '2026-12-01T10:00:02Z' :
        opts.params.day === day ? '2026-12-01T10:00:01Z' : checked
      response.data.current_balances[0].balance.value = balance
      response.data.selected_spend[1].spent.value = opts.params.day === day ? '21' : '33'
    }
    return response
  })
  const w = await render()
  const date = w.get('[data-profit-overview] [data-profit-date]')
  await date.setValue(day)
  await flushPromises()
  balance = '64'
  await date.setValue(earlier)
  await flushPromises()
  await date.setValue(day)
  expect(w.get('[data-profit-overview] [data-profit-field=site_spend]').text()).toBe('USD 4.00')
  expect(w.get('[data-billing-channel="5"] [data-billing-raw]').text()).toContain('USD 21.00')
  expect(w.get('[data-balances]').text()).toContain('USD 64.00')
  await date.setValue(today)
  expect(w.get('[data-profit-overview] [data-profit-field=site_spend]').text()).toBe('USD 9007199254740993.000000000001')
  expect(w.get('[data-balances]').text()).toContain('USD 64.00')
  expect(overviewQueries()).toEqual(['', 'day=' + day, 'day=' + earlier])
  expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }, { day: earlier }])
  expect(historyReads()).toHaveLength(1)
})

it('图表已读日期来回切换立即显示渠道和分组，按需补读账号的完整日报', async () => {
  const otherDay = '2026-11-29'
  const reports = [day, otherDay].map((date, index) => {
    const report = profitFixture(date)
    report.snapshot_at = checked
    report.total.site_spend = index === 0 ? '21' : '31'
    report.channels[4] = { site_spend: index === 0 ? '12' : '22', upstream_cost: '4', profit: '8' }
    report.channels[5] = { site_spend: '0', upstream_cost: '0', profit: '0' }
    report.groups[8] = { site_spend: index === 0 ? '7' : '17', upstream_cost: '4', profit: '3' }
    report.bindings[1] = { site_spend: '1.83', upstream_cost: '0.21', profit: '1.62' }
    return report
  })
  const original = http.get.getMockImplementation()!
  let finishDetails!: (response: { data: DailyProfit }) => void
  http.get.mockImplementation((path: string, opts) => {
    if (path.endsWith('/billing-history')) {
      return Promise.resolve({ data: billingHistoryFixture(opts.params, [profitFixture(), ...reports]) })
    }
    if (path.endsWith('/daily-profit') && opts.params.day === day) {
      return new Promise(resolve => { finishDetails = resolve })
    }
    return original(path, opts)
  })

  const w = await render()
  const chart = w.getComponent(SpendHistoryChart)
  const date = w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]')
  const initialProfitReads = profitReads().length
  const initialOverviewQueries = overviewQueries()
  for (const [selected, total, channel, group] of [
    [day, '21', '12', '7'], [otherDay, '31', '22', '17'], [day, '21', '12', '7']
  ]) {
    chart.vm.$emit('select', selected)
    await nextTick()
    expect(date.element.value).toBe(selected)
    expect(w.get('[data-profit-overview] [data-profit-field=site_spend]').text()).toBe('USD ' + total + '.00')
    expect(w.get('[data-billing-channel="4"] [data-profit-field=site_spend]').text()).toBe('USD ' + channel + '.00')
    expect(w.get('[data-channel-profit="4"] [data-profit-field=site_spend]').text()).toBe('USD ' + channel + '.00')
    expect(w.get('[data-group-id="8"] [data-profit-field=site_spend]').text()).toBe('USD ' + group + '.00')
  }
  expect(profitReads()).toHaveLength(initialProfitReads)
  expect(overviewQueries()).toEqual(initialOverviewQueries)
  expect(historyReads()).toHaveLength(1)

  await w.get('[data-channel-details]').trigger('click')
  await w.get('[data-section=bindings]').trigger('click')
  await flushPromises()
  expect(profitReads().slice(initialProfitReads).map(([, { params }]) => params)).toEqual([{ day }])
  expect(w.get('[data-profit-overview] [data-profit-field=site_spend]').text()).toBe('USD 21.00')
  finishDetails({ data: reports[0] })
  await flushPromises()
  expect(w.get('[data-binding-id="1"] [data-profit-field=site_spend]').text()).toBe('USD 1.83')
})

it('手动刷新使较早的图表缓存可见但会补读，同日新快照需要时补回原币', async () => {
  const older = '2026-11-29'
  const prior = profitFixture(older)
  prior.snapshot_at = checked
  prior.channels[5] = { site_spend: '0', upstream_cost: '0', profit: '0' }
  let finishDaily!: (response: { data: DailyProfit }) => void
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/billing-history')) return { data: billingHistoryFixture(opts.params, [profitFixture(), prior]) }
    if (path.endsWith('/daily-profit') && opts.params.day === older) {
      return new Promise(resolve => { finishDaily = resolve })
    }
    const response = await original(path, opts)
    if (path.endsWith('/overview') && opts.params.day === older) {
      response.data.selected_spend[0].spent = { value: '12.34', currency: 'CNY', timezone: siteTimezone }
    }
    return response
  })
  const w = await render()
  http.post.mockResolvedValueOnce({ data: { items: [{ channel_id: 4, applied: true }] } })
  await w.findAll('button').find(button => button.text().includes(copy.allRefresh))!.trigger('click')
  await flushPromises()
  w.getComponent(SpendHistoryChart).vm.$emit('select', older)
  await nextTick()
  const billing = w.get('[data-billing-channel="4"]')
  expect(billing.get('[data-profit-field=site_spend]').text()).toBe('USD 6.00*')
  expect(overviewQueries()).not.toContain('day=' + older)
  expect(profitReads().filter(([, options]) => options.params.day === older)).toHaveLength(1)
  const updated = profitFixture(older)
  updated.snapshot_at = due
  updated.channels[4] = { site_spend: '9', upstream_cost: null, profit: null, reason: 'currency_mismatch' }
  updated.channels[5] = prior.channels[5]
  finishDaily({ data: updated })
  await flushPromises()
  expect(billing.get('[data-profit-field=site_spend]').text()).toBe('USD 9.00')
  expect(billing.get('[data-billing-raw]').text()).toContain('CNY 12.34')
  expect(overviewQueries().filter(query => query === 'day=' + older)).toHaveLength(1)
})

it('快速回到仍在飞行的日报和总览只读一次', async () => {
  const original = http.get.getMockImplementation()!
  const earlier = '2026-11-22'
  let resolveDay!: (value: unknown) => void
  let resolveOverview!: (value: unknown) => void
  http.get.mockImplementation((path: string, opts) => {
    if (opts?.params?.day === day && path.endsWith('/daily-profit')) {
      return new Promise(resolve => { resolveDay = resolve })
    }
    if (opts?.params?.day === day && path.endsWith('/overview')) {
      return new Promise(resolve => { resolveOverview = resolve })
    }
    return original(path, opts)
  })
  const w = await render()
  const date = w.get('[data-profit-overview] [data-profit-date]')
  await date.setValue(day)
  await date.setValue(earlier)
  await date.setValue(day)
  expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }, { day: earlier }])
  expect(overviewQueries()).toEqual(['', 'day=' + day, 'day=' + earlier])
  resolveDay({ data: profitFixture(day) })
  resolveOverview(await original('/admin/upstream-monitor/overview', { params: { day } }))
  await flushPromises()
  expect(w.get('[data-billing-channel="4"] [data-profit-field=site_spend]').text()).toBe('USD 6.00*')
})

it('切走后历史柱保留同日更新的日报金额', async () => {
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/daily-profit') && opts.params.day === day) {
      const report = profitFixture(day)
      report.as_of = '2026-12-01T10:00:00.000000001Z'
      report.total.site_spend = '12'
      return { data: report }
    }
    return original(path, opts)
  })
  const w = await render()
  const chart = w.getComponent(SpendHistoryChart)
  const sale = () => chart.props('billingSeries').find(point => point.day === day)?.total.site_spend
  const date = w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]')
  expect(sale()).toBe('7.25')
  await date.setValue(day)
  await flushPromises()
  expect(sale()).toBe('12')
  await date.setValue(today)
  await flushPromises()
  expect(sale()).toBe('12')
  expect(historyReads()).toHaveLength(1)
})

it('历史账单刷新后，迟到的旧日报不会覆盖同日新账单', async () => {
  const original = http.get.getMockImplementation()!
  let finishDailyProfit!: (response: { data: DailyProfit }) => void
  const pendingDailyProfit = new Promise<{ data: DailyProfit }>(resolve => { finishDailyProfit = resolve })
  let refreshing = false
  http.get.mockImplementation(async (path: string, opts) => {
    if (refreshing && path.endsWith('/daily-profit')) return pendingDailyProfit
    const response = await original(path, opts)
    if (refreshing && path.endsWith('/billing-history')) {
      response.data.as_of = '2026-12-01T10:00:00.100000001Z'
      response.data.billing_series.find((point: BillingSeriesPoint) => point.day === today).total.site_spend = '12'
    }
    return response
  })
  http.post.mockResolvedValueOnce({ data: { items: [{ channel_id: 4, applied: true }] } })
  const w = await render()
  const chart = w.getComponent(SpendHistoryChart)
  const sale = () => chart.props('billingSeries').find(point => point.day === today)?.total.site_spend
  expect(sale()).toBe(profitFixture().total.site_spend)
  refreshing = true
  await w.findAll('button').find(button => button.text().includes(copy.allRefresh))!.trigger('click')
  await flushPromises()
  expect(sale()).toBe('12')
  const oldReport = profitFixture()
  oldReport.as_of = '2026-12-01T10:00:00.1Z'
  finishDailyProfit({ data: oldReport })
  await flushPromises()
  expect(sale()).toBe('12')
})

it('新版历史快照先返回时，迟到旧日报触发一次补读', async () => {
  const original = http.get.getMockImplementation()!
  const oldSnapshot = '2026-12-01T10:00:00.000000001Z'
  const newSnapshot = '2026-12-01T10:00:00.000000002Z'
  let finishOld!: (response: { data: DailyProfit }) => void
  const oldRequest = new Promise<{ data: DailyProfit }>(resolve => { finishOld = resolve })
  let refreshing = false
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/daily-profit')) {
      if (profitReads().length === 2) return oldRequest
      const report = profitFixture()
      report.snapshot_at = refreshing ? newSnapshot : oldSnapshot
      report.total.site_spend = refreshing ? '12' : '9'
      return { data: report }
    }
    const response = await original(path, opts)
    if (path.endsWith('/billing-history')) {
      const point = response.data.billing_series.find((point: BillingSeriesPoint) => point.day === today)
      point.snapshot_at = refreshing ? newSnapshot : oldSnapshot
      if (refreshing) point.total.site_spend = '12'
    }
    return response
  })
  http.post.mockResolvedValueOnce({ data: { items: [{ channel_id: 4, applied: true }] } })
  const w = await render()
  refreshing = true
  await w.findAll('button').find(button => button.text().includes(copy.allRefresh))!.trigger('click')
  await flushPromises()
  expect(profitReads()).toHaveLength(2)

  const old = profitFixture()
  old.snapshot_at = oldSnapshot
  old.total.site_spend = '10'
  finishOld({ data: old })
  await flushPromises()
  expect(w.get('[data-profit-overview] [data-profit-field=site_spend]').text()).toBe('USD 12.00')
  expect(profitReads()).toHaveLength(3)
})

it('自定义范围联动选日，旧范围的迟到回包不会替换最新图表', async () => {
  const original = http.get.getMockImplementation()!
  let finishOld!: (response: Awaited<ReturnType<typeof original>>) => void
  const old = new Promise(resolve => { finishOld = resolve })
  const first = { startDate: '2026-11-06', endDate: '2026-11-08', preset: null }
  const latest = { startDate: '2026-11-10', endDate: '2026-11-16', preset: null }
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/billing-history') && opts.params.from === first.startDate) return old
    return original(path, opts)
  })
  const w = await render()
  const picker = w.getComponent(DateRangePicker)
  const date = w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]')
  picker.vm.$emit('change', first)
  await flushPromises()
  expect(date.element.value).toBe(first.endDate)
  expect(w.findComponent(SpendHistoryChart).exists()).toBe(false)
  picker.vm.$emit('change', latest)
  await flushPromises()
  expect(date.element.value).toBe(latest.endDate)
  const expectedDates = ['2026-11-10', '2026-11-11', '2026-11-12', '2026-11-13', '2026-11-14', '2026-11-15', '2026-11-16']
  expect(w.getComponent(SpendHistoryChart).props('days')).toEqual(expectedDates)
  expect(historyReads().at(-2)?.[1].signal.aborted).toBe(true)
  finishOld(await original('/admin/upstream-monitor/billing-history', { params: { from: first.startDate, to: first.endDate } }))
  await flushPromises()
  expect(w.getComponent(SpendHistoryChart).props('days')).toEqual(expectedDates)
  expect(w.get('[data-billing-channel="4"] [data-profit-field=site_spend]').text()).toBe('USD 6.00*')
})

it('日期范围超出 366 天时保留原先选日和图表', async () => {
  const w = await render('en')
  const picker = w.getComponent(DateRangePicker)
  const chart = w.getComponent(SpendHistoryChart)
  const series = chart.props('billingSeries')
  picker.vm.$emit('change', { startDate: '2025-11-30', endDate: today, preset: null })
  await flushPromises()
  expect(w.get('[data-billing-history] [role=alert]').text()).toBe(en.upstreamMonitor.billViewRangeLimit.replace('{days}', '366'))
  expect(picker.props('startDate')).toBe('2026-11-25')
  expect(chart.props('selectedDay')).toBe(today)
  expect(chart.props('billingSeries')).toEqual(series)
  expect(overviewQueries()).toHaveLength(1)
  expect(historyReads()).toHaveLength(1)
  expect(profitReads()).toHaveLength(1)
})

it('历史账单扩展范围时复用正在读取的块，失败日期可单独重试', async () => {
  const original = http.get.getMockImplementation()!
  const newest = historyQuery('2026-11-25', today)
  const missing = historyQuery('2026-11-18', '2026-11-24')
  const oldest = historyQuery('2026-11-15', '2026-11-17')
  let resolveLatest!: (response: unknown) => void
  let holdLatest = true
  let failMissing = true
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/billing-history')) {
      if (holdLatest && opts.params.from === newest.from) {
        return new Promise(resolve => { resolveLatest = resolve })
      }
      if (failMissing && opts.params.from === missing.from) throw new Error('fixture history unavailable')
    }
    return original(path, opts)
  })
  const w = await render()
  expect(w.get('[data-balances]').text()).toContain('USD 0.00')
  expect(w.get('[data-profit-overview] [data-profit-field=profit]').text()).toBe('USD -0.000000000012')
  expect(w.get('[data-billing-progress]').text()).toBe('已读取 0/7 天账单')
  expect(w.findComponent(SpendHistoryChart).exists()).toBe(false)

  holdLatest = false
  w.getComponent(DateRangePicker).vm.$emit('change', { startDate: oldest.from, endDate: today, preset: null })
  await flushPromises()
  resolveLatest(await original('/admin/upstream-monitor/billing-history', { params: newest }))
  await flushPromises()
  expect(historyReads().map(([, { params }]) => params)).toEqual([newest, missing, oldest])
  expect(historyReads()[0][1].signal.aborted).toBe(false)
  expect(w.get('[data-billing-history] [role=alert]').text()).toBe(copy.billViewPartial)
  const chart = w.getComponent(SpendHistoryChart)
  expect(chart.props('days')).toHaveLength(10)
  expect(chart.props('days')).not.toContain(missing.from)
  expect(chart.props('days')).toContain(oldest.from)
  expect(w.get('[data-billing-channel="4"] [data-profit-field=upstream_cost]').text()).toBe('USD 4.00')

  failMissing = false
  await w.get('[data-billing-retry]').trigger('click')
  await flushPromises()
  expect(historyReads().map(([, { params }]) => params)).toEqual([newest, missing, oldest, missing])
  expect(chart.props('days')).toHaveLength(17)
  expect(w.find('[data-billing-retry]').exists()).toBe(false)
  expect(overviewQueries()).toEqual([''])
  expect(profitReads()).toHaveLength(1)
})

it('重复范围复用已读成功的日期，只补读取尚未获取的连续日期', async () => {
  const w = await render()
  const picker = w.getComponent(DateRangePicker)
  for (const [startDate, endDate] of [['2026-11-17', '2026-11-21'], ['2026-11-20', day], ['2026-11-17', '2026-11-21']]) {
    picker.vm.$emit('change', { startDate, endDate, preset: null })
    await flushPromises()
  }
  expect(historyReads().map(([, { params }]) => params)).toEqual([
    historyQuery('2026-11-25', today),
    historyQuery('2026-11-17', '2026-11-21'),
    historyQuery('2026-11-22', '2026-11-24')
  ])
  expect(w.getComponent(SpendHistoryChart).props('days')).toEqual([
    '2026-11-17', '2026-11-18', '2026-11-19', '2026-11-20', '2026-11-21'
  ])
})

it('成本因时区不一致缺失时补充所选日的原币扣费', async () => {
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/daily-profit')) {
      const report = profitFixture(opts.params.day)
      report.channels[4] = { site_spend: '0', upstream_cost: null, profit: null, reason: 'timezone_mismatch' }
      return { data: report }
    }
    const response = await original(path, opts)
    if (path.endsWith('/overview') && opts.params.day === day) {
      response.data.selected_spend[0].spent = { value: '18.123', currency: 'CNY', timezone: 'Asia/Tokyo' }
    }
    return response
  })
  const w = await render()
  const billing = w.get('[data-billing-channel="4"]')
  expect(billing.find('[data-billing-raw]').exists()).toBe(false)
  await w.get('[data-spend] select').setValue(day)
  await flushPromises()
  expect(billing.get('[data-billing-raw]').text()).toBe(copy.billViewRawSpend + ' CNY 18.123 (Asia/Tokyo)')
  expect(billing.get('[data-profit-field=site_spend]').text()).toBe('USD 0.00')
  expect(billing.get('[data-profit-field=upstream_cost] [aria-hidden=true]').text()).toBe('—')
  expect(billing.get('[data-profit-field=profit] [aria-hidden=true]').text()).toBe('—')
})

it('图表缓存有币种不匹配的账单时仍补读所选日原币扣费', async () => {
  const prior = profitFixture(day)
  prior.snapshot_at = checked
  prior.channels[4] = { site_spend: '6', upstream_cost: null, profit: null, reason: 'currency_mismatch' }
  prior.channels[5] = { site_spend: '0', upstream_cost: '0', profit: '0' }
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/billing-history')) return { data: billingHistoryFixture(opts.params, [profitFixture(), prior]) }
    const response = await original(path, opts)
    if (path.endsWith('/overview') && opts.params.day === day) {
      response.data.selected_spend[0].spent = { value: '18.123', currency: 'CNY', timezone: siteTimezone }
    }
    return response
  })
  const w = await render()
  const initialProfitReads = profitReads().length
  const initialOverviewReads = overviewQueries().length
  w.getComponent(SpendHistoryChart).vm.$emit('select', day)
  await nextTick()
  const billing = w.get('[data-billing-channel="4"]')
  expect(billing.get('[data-profit-field=site_spend]').text()).toBe('USD 6.00')
  expect(billing.get('[data-profit-reason=currency_mismatch]').text()).toBe(copy.profit.reasons.currency_mismatch)
  await flushPromises()
  expect(billing.get('[data-billing-raw]').text()).toBe(copy.billViewRawSpend + ' CNY 18.123 (' + siteTimezone + ')')
  expect(overviewQueries().slice(initialOverviewReads)).toEqual(['day=' + day])
  expect(profitReads()).toHaveLength(initialProfitReads)
})

it('账单明细区分实零和缺失，并覆盖名称列表外的日报渠道', async () => {
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/daily-profit')) return original(path, opts)
    const report = profitFixture(opts.params.day)
    report.channels[4] = { site_spend: '0', upstream_cost: '0', profit: '0', cost_source: 'account' }
    report.channels[6] = { site_spend: '0', upstream_cost: '4.001', profit: '-4.001', key_only: true, cost_source: 'api_key' }
    return { data: report }
  })
  const w = await render()
  const cost = (id: number) => w.get(`[data-billing-channel="${id}"] [data-profit-field=upstream_cost]`)
  expect(cost(4).text()).toBe('USD 0.00')
  expect(cost(5).get('[aria-hidden=true]').text()).toBe('—')
  expect(cost(5).text()).toContain(copy.noData)
  const keyOnly = w.get('[data-billing-channel="6"]')
  expect(keyOnly.text()).toContain(copy.channelNumber.replace('{id}', '6'))
  expect(keyOnly.get('[data-profit-key-only]').text()).toBe(copy.profit.keyOnly)
  const loss = keyOnly.get('[data-profit-field=profit]')
  expect(loss.text()).toBe('USD -4.001')
  expect(loss.get('.text-red-700').exists()).toBe(true)
})

it('站点跨日时跟随今日，历史日期固定且可重新回到今日', async () => {
  const original = http.get.getMockImplementation()!
  let siteToday = today
  http.get.mockImplementation((path: string, opts) => {
    if (path.endsWith('/daily-profit')) return Promise.resolve({ data: profitFixture(opts.params.day || siteToday, siteToday) })
    return original(path, opts)
  })
  http.post.mockResolvedValue({ data: { items: [{ channel_id: 4, applied: true }] } })
  const w = await render()
  const date = w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]')
  const refresh = w.findAll('button').find((b) => b.text().includes(copy.allRefresh))!
  siteToday = '2026-12-02'
  await refresh.trigger('click')
  await flushPromises()
  expect(date.element.value).toBe(siteToday)
  expect(date.attributes('max')).toBe(siteToday)

  await date.setValue(day)
  await flushPromises()
  siteToday = '2026-12-03'
  await refresh.trigger('click')
  await flushPromises()
  expect(date.element.value).toBe(day)
  expect(date.attributes('max')).toBe(siteToday)
  await w.get('[data-profit-overview] [data-profit-today]').trigger('click')
  await flushPromises()
  expect(date.element.value).toBe(siteToday)
  expect(profitReads().map(([, { params }]) => params)).toEqual([{}, {}, { day }, { day }, {}])
})

it('站点零点先于默认周期更新今日与当前余额', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(new Date('2026-12-01T15:59:58Z'))
  const original = http.get.getMockImplementation()!
  const midnight = Date.parse('2026-12-01T16:00:00Z')
  http.get.mockImplementation(async (path: string, opts) => {
    const current = Date.now() < midnight ? today : '2026-12-02'
    const asOf = new Date().toISOString()
    if (path.endsWith('/daily-profit')) {
      const report = profitFixture(opts.params.day || current, current)
      report.as_of = asOf
      return { data: report }
    }
    const response = await original(path, opts)
    if (path.endsWith('/overview')) {
      response.data.today = current
      response.data.as_of = asOf
      response.data.selected_day = opts.params.day || current
      response.data.current_balances[0].balance.value = current === today ? '10' : '30'
    }
    return response
  })
  const w = await render()
  try {
    expect(w.get('[data-balances]').text()).toContain('USD 10.00')
    await vi.advanceTimersByTimeAsync(1_999)
    expect(profitReads()).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    await flushPromises()
    expect(w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]').element.value).toBe('2026-12-02')
    expect(w.get('[data-balances]').text()).toContain('USD 30.00')
    expect(profitReads().map(([, { params }]) => params)).toEqual([{}, {}])
    expect(overviewQueries()).toEqual(['', ''])
  } finally {
    w.unmount()
    vi.useRealTimers()
  }
})

it('跨零点时，重试已经在途且返回昨日的默认总览', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(new Date('2026-12-01T15:59:59Z'))
  const tomorrow = '2026-12-02'
  const midnight = Date.parse('2026-12-01T16:00:00Z')
  const original = http.get.getMockImplementation()!
  let finishOld!: () => void
  http.get.mockImplementation(async (path: string, opts) => {
    const current = Date.now() < midnight ? today : tomorrow
    const asOf = new Date().toISOString()
    if (path.endsWith('/daily-profit')) {
      const report = profitFixture(current, current)
      report.as_of = asOf
      report.channels[4].upstream_cost = null
      return { data: report }
    }
    const response = await original(path, opts)
    if (path.endsWith('/overview')) {
      response.data.today = response.data.selected_day = current
      response.data.as_of = asOf
      response.data.selected_spend[0].spent = amount(current === today ? '20' : '30')
      if (current === today) return new Promise(resolve => { finishOld = () => resolve(response) })
    }
    return response
  })
  const w = await render()
  try {
    await vi.advanceTimersByTimeAsync(1_000)
    expect(w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]').element.value).toBe(tomorrow)
    finishOld()
    await flushPromises()
    expect(w.get('[data-billing-channel="4"] [data-billing-raw]').text()).toContain('USD 30.00')
    expect(overviewQueries()).toEqual(['', ''])
  } finally {
    w.unmount()
    vi.useRealTimers()
  }
})

it('今日快照到期时刷新，定时读取追上较晚补扣的历史日', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(new Date(checked))
  const original = http.get.getMockImplementation()!
  const expiry = Date.parse(checked) + 2_000
  http.get.mockImplementation(async (path: string, opts) => {
    const response = await original(path, opts)
    const changed = Date.now() >= expiry
    if (path.endsWith('/daily-profit')) {
      response.data.as_of = new Date().toISOString()
      response.data.snapshot_at = response.data.as_of
      if (!opts.params.day) response.data.expires_at = new Date(changed ? expiry + 300_000 : expiry).toISOString()
      if (opts.params.day === day) response.data.total.site_spend = changed ? '17' : '7.25'
    }
    if (path.endsWith('/billing-history')) {
      response.data.as_of = new Date().toISOString()
      for (const point of response.data.billing_series) {
        point.snapshot_at = response.data.as_of
        if (point.day === day && changed) point.total.site_spend = '17'
      }
    }
    if (path.endsWith('/overview')) response.data.as_of = new Date().toISOString()
    return response
  })
  const w = await render()
  try {
    const date = w.get('[data-profit-overview] [data-profit-date]')
    await date.setValue(day)
    await flushPromises()
    await date.setValue(today)
    expect(profitReads()).toHaveLength(2)
    await vi.advanceTimersByTimeAsync(2_000)
    await flushPromises()
    expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }, {}])
    await date.setValue(day)
    await flushPromises()
    expect(w.get('[data-profit-overview] [data-profit-field=site_spend]').text()).toBe('USD 17.00')
    expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }, {}, { day }])
  } finally {
    w.unmount()
    vi.useRealTimers()
  }
})

it.each([
  { selected: '', overviewFirst: true },
  { selected: day, overviewFirst: true },
  { selected: '', overviewFirst: false },
  { selected: day, overviewFirst: false }
])('自动刷新只读一次总览（日期 $selected，总览先返回 $overviewFirst）', async ({ selected, overviewFirst }) => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(new Date(checked))
  const original = http.get.getMockImplementation()!
  const initialSnapshot = '2026-12-01T10:00:00.000000001Z'
  const nextSnapshot = '2026-12-01T10:05:00.000000001Z'
  const current = selected || today
  let finishLastRequest: (() => void) | undefined
  let refresh = false
  http.get.mockImplementation(async (path: string, opts) => {
    const response = await original(path, opts)
    if (path.endsWith('/overview')) {
      response.data.as_of = refresh ? due : checked
      if (refresh && !overviewFirst) return new Promise(resolve => { finishLastRequest = () => resolve(response) })
    }
    if (path.endsWith('/daily-profit')) response.data.snapshot_at = refresh ? nextSnapshot : initialSnapshot
    if (path.endsWith('/billing-history')) {
      for (const point of response.data.billing_series) point.snapshot_at = refresh ? nextSnapshot : initialSnapshot
      if (refresh && overviewFirst) return new Promise(resolve => { finishLastRequest = () => resolve(response) })
    }
    return response
  })
  const w = await render()
  try {
    if (selected) {
      await w.get('[data-profit-overview] [data-profit-date]').setValue(selected)
      await flushPromises()
    }
    const before = overviewQueries().length
    refresh = true
    await vi.advanceTimersByTimeAsync(300_000)
    await flushPromises()
    expect(overviewQueries().slice(before)).toEqual([selected ? 'day=' + selected : ''])
    expect(w.get('[aria-labelledby=upmon-overview-title]').attributes('aria-busy')).toBe(String(!overviewFirst))
    expect(finishLastRequest).toBeDefined()
    finishLastRequest!()
    await flushPromises()
    expect(overviewQueries().slice(before)).toEqual([selected ? 'day=' + selected : ''])
    expect(w.get<HTMLInputElement>('[data-profit-overview] [data-profit-date]').element.value).toBe(current)
  } finally {
    w.unmount()
    vi.useRealTimers()
  }
})

it('图表回包后保留自动总览错误，重试一次恢复', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(new Date(checked))
  const original = http.get.getMockImplementation()!
  let failOverview = false
  let finishHistory: (() => void) | undefined
  http.get.mockImplementation(async (path: string, opts) => {
    if (path.endsWith('/overview') && failOverview) throw { status: 503, message: 'Overview unavailable' }
    const response = await original(path, opts)
    if (path.endsWith('/billing-history') && failOverview) {
      for (const point of response.data.billing_series) point.snapshot_at = due
      return new Promise(resolve => { finishHistory = () => resolve(response) })
    }
    return response
  })
  const w = await render('en')
  try {
    failOverview = true
    await vi.advanceTimersByTimeAsync(300_000)
    await flushPromises()
    finishHistory!()
    await flushPromises()
    const overview = w.get('[aria-labelledby=upmon-overview-title]')
    expect(overviewQueries()).toEqual(['', ''])
    expect(overview.get('[role=alert]').text()).toContain('Overview unavailable')
    failOverview = false
    await overview.get('[role=alert] button').trigger('click')
    await flushPromises()
    expect(overviewQueries()).toEqual(['', '', ''])
    expect(overview.find('[role=alert]').exists()).toBe(false)
  } finally {
    w.unmount()
    vi.useRealTimers()
  }
})

it('日报读取失败时，历史图和余额可用，重试读取所选日期', async () => {
  const original = http.get.getMockImplementation()!
  let available = false
  http.get.mockImplementation((path: string, opts) => {
    if (path.endsWith('/daily-profit') && !available) return Promise.reject({ status: 503 })
    return original(path, opts)
  })
  const w = await render()
  const report = w.get('[data-profit-overview]')
  expect(report.get('[role=alert]').text()).toBe(copy.profit.failed)
  expect(overviewQueries()[0]).toBe('')
  expect(w.get('[data-balances]').text()).toContain('USD 0.00')
  expect(report.get<HTMLInputElement>('[data-profit-date]').element.value).toBe(today)

  await w.get('[data-spend] select').setValue(day)
  await flushPromises()
  expect(w.get('[data-billing-channel="4"] [data-profit-field=upstream_cost]').get('[aria-hidden=true]').text()).toBe('—')
  expect(w.get('[data-billing-channel="4"] [data-billing-raw]').text()).toContain('USD 7.25')
  expect(report.get('[role=alert]').text()).toBe(copy.profit.failed)
  available = true
  await report.get('[role=alert] + button').trigger('click')
  await flushPromises()
  expect(report.find('[role=alert]').exists()).toBe(false)
  expect(report.get('[data-profit-field=site_spend]').text()).toBe('USD 4.00')
  expect(w.get('[data-billing-channel="4"] [data-profit-field=upstream_cost]').text()).toBe('USD 4.00')
  expect(profitReads().map(([, { params }]) => params)).toEqual([{}, { day }, { day }])
})

it('总览重试仍按当前站点日读取', async () => {
  const original = http.get.getMockImplementation()!
  let failOnce = true
  http.get.mockImplementation((path: string, opts) => {
    if (path.endsWith('/overview') && failOnce) {
      failOnce = false
      return Promise.reject({ message: 'fixture overview unavailable' })
    }
    return original(path, opts)
  })
  const w = await render()
  const overview = w.get('[aria-labelledby=upmon-overview-title]')
  expect(overview.get('[role=alert]').text()).toContain('fixture overview unavailable')
  expect(overview.get('[data-billing-channel="4"] [data-profit-field=site_spend]').text()).toBe('USD 3.10*')
  await overview.get('[role=alert] button').trigger('click')
  await flushPromises()
  expect(overview.find('[role=alert]').exists()).toBe(false)
  expect(overview.get('[data-balances]').text()).toContain('USD 0.00')
  expect(overviewQueries()).toEqual(['', ''])
})

it('O04 单值余额合计标明覆盖渠道，真零和未知分开', async () => {
  const w = await render()
  const box = w.get('[data-balances]')
  expect(box.text()).toContain('USD 0.00')
  expect(box.text()).toContain('涵盖 2 个渠道中的 1 个')
  expect(box.text()).not.toContain('CNY')
  expect(w.get('[data-row-id="5"]').text()).toContain('CNY 6.00')
  expect(w.get('[data-row-id="4"]').text()).toContain(copy.noData)
  w.unmount()
})
it('O05 渠道名可打开详情，行内编辑独立', async () => {
  const w = await render()
  expect(w.get('[data-channel-details]').text()).toContain('North')
  await w.get('[data-edit]').trigger('click')
  await flushPromises()
  expect(w.find('[data-bindings]').exists()).toBe(false)
  expect(w.find('[role=dialog] form').exists()).toBe(true)
  w.unmount()
})
it('O06 现绑和历史分开，实扣未知，本站真实零', async () => {
  const w = await render()
  await w.get('[data-channel-details]').trigger('click')
  await flushPromises()
  await w.get('[data-section=bindings]').trigger('click')
  await flushPromises()
  await w.get('[data-bindings] summary').trigger('click')
  const text = w.get('[data-bindings]').text()
  for (const word of ['Lily', 'Gold', '1.50', '0.00', '2.40', copy.noData, 'Silver', '0.50'])
    expect(text).toContain(word)
  w.unmount()
})
it('O07 详情中的暂停操作带版本，更新后保持当前详情', async () => {
  const w = await render()
  await w.get('[data-channel-details]').trigger('click')
  await flushPromises()
  await w.get('[data-toggle]').trigger('click')
  await flushPromises()
  expect(http.patch).toHaveBeenCalledWith('/admin/upstream-monitor/channels/4', {
    revision: 3,
    monitor_enabled: false
  })
  expect(w.get('[role=dialog]').text()).toContain('North')
  w.unmount()
})
it('O06 显示默认周期、每渠道下次刷新时间，以及检查失败的范围与时间', async () => {
  const w = await render('en')
  expect(w.text()).toContain('Default refresh interval')
  expect(w.text()).toContain('Every 5 minutes')
  const north = w.get('[data-row-id="4"]')
  expect(north.find('time[datetime="' + due + '"]').exists()).toBe(true)
  expect(north.findAll('time[datetime="' + checked + '"]')).toHaveLength(2)
  expect(north.text()).toContain('Partially synced')
  expect(north.text()).toContain('Daily spend · Upstream request timed out')
  expect(north.text()).toContain('Rates · Upstream refused access')
  expect(w.get('[data-row-id="5"]').find('time[datetime="' + due + '"]').exists()).toBe(false)
  await north.get('[data-channel-details]').trigger('click')
  await flushPromises()
  expect(w.get('[role=dialog] dl').text()).toContain('Next refresh')
  w.unmount()
})

it.each([2, 2_147_483_647])('保存默认周期 %i 秒后刷新列表，定时器按新周期执行', async seconds => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(new Date(checked))
  const original = http.get.getMockImplementation()!
  let interval = 300
  http.get.mockImplementation(async (path: string, opts) => {
    const response = await original(path, opts)
    if (path.endsWith('/overview')) {
      response.data.default_refresh_interval_seconds = interval
      // Leave calendar scheduling out of this test of the interval itself.
      response.data.as_of = '2026-10-01T00:00:00Z'
    }
    if (path.endsWith('/daily-profit')) response.data.as_of = '2026-10-01T00:00:00Z'
    return response
  })
  http.put.mockImplementationOnce(async () => ({ data: { default_refresh_interval_seconds: (interval = seconds) } }))
  const w = await render('en')
  try {
    const editor = w.getComponent(RefreshIntervalEditor)
    await editor.get('button').trigger('click')
    await editor.get('select').setValue('seconds')
    await editor.get('input').setValue(String(seconds))
    await editor.get('form').trigger('submit')
    await flushPromises()
    const channelReads = () => http.get.mock.calls.filter(([path]) => path.endsWith('/channels')).length
    expect(http.put).toHaveBeenCalledWith('/admin/upstream-monitor/refresh-interval', { default_refresh_interval_seconds: seconds })
    expect(editor.props('seconds')).toBe(seconds)
    expect(channelReads()).toBe(2)
    expect(overviewQueries()).toEqual([''])
    const elapsed = seconds === 2 ? 1_999 : 2_147_483_647
    await vi.advanceTimersByTimeAsync(elapsed)
    expect(channelReads()).toBe(2)
    await vi.advanceTimersByTimeAsync(seconds * 1000 - elapsed)
    await flushPromises()
    expect(channelReads()).toBe(3)
    expect(overviewQueries()).toEqual(['', ''])
    expect(http.post).not.toHaveBeenCalled()
  } finally {
    w.unmount()
    vi.useRealTimers()
  }
})
it('O02 单渠道刷新失败不展示上游内部连接信息，保留其他成功结果', async () => {
  http.post.mockResolvedValueOnce({
    data: {
      items: [
        { channel_id: 4, applied: true, last_error: 'GET http://127.0.0.1/internal-path: reset' },
        { channel_id: 5, applied: true }
      ]
    }
  })
  const w = await render()
  const refresh = w.findAll('button').find((b) => b.text().includes(copy.allRefresh))!
  expect(refresh).toBeDefined()
  await refresh.trigger('click')
  await flushPromises()
  expect(w.text()).toContain(copy.refreshFailed)
  expect(w.text()).toContain(copy.refreshed)
  expect(w.text()).not.toContain('internal-path')
  w.unmount()
})

it('O06 一次请求展示三窗、去重汇总及覆盖，双向置顶使用组版本', async () => {
  const w = await render()
  await w.get('[data-channel-details]').trigger('click')
  await flushPromises()
  expect(http.get.mock.calls.filter(([p]) => p.endsWith('/bindings'))).toHaveLength(0)
  await w.get('[data-section=bindings]').trigger('click')
  await flushPromises()
  expect(w.get('[data-bindings]').text()).toContain('2026-10-01')
  expect(w.get('[data-key-summary]').text()).toContain('0.53')
  expect(w.get('[data-key-summary]').text()).toContain('1 个 Key')
  expect(w.get('[data-bindings]').text()).not.toContain('共享 Key')
  expect(w.get('[data-upstream-cost-period=today]').text()).toBe('USD 0.00')
  expect(w.get('[data-upstream-cost-period=selected]').text()).toContain(copy.requestCostFallback)
  await w.get('[data-bindings] input').setValue('2026-11-30')
  await flushPromises()
  expect(http.get.mock.calls.filter(([p]) => p.endsWith('/bindings'))).toHaveLength(2)
  await w.get('[data-section=groups]').trigger('click')
  await flushPromises()
  await w.get('[data-pin]').trigger('click')
  expect(http.patch).toHaveBeenCalledWith('/admin/upstream-monitor/groups/8', {
    pinned: true,
    revision: 2
  })
  w.unmount()
})
it('O07 保留旧凭据，非空替换连同修订号提交', async () => {
  const w = await render()
  await w.get('[data-edit]').trigger('click')
  await flushPromises()
  expect((w.get('[data-credential-mode]').element as HTMLSelectElement).value).toBe('token')
  const field = w.get('[data-credential]')
  expect((field.element as HTMLInputElement).value).toBe('')
  http.patch.mockRejectedValueOnce({ status: 409 })
  await field.setValue('   ')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(http.patch.mock.calls[0][1]).not.toHaveProperty('credential')
  expect(w.get('[role=alert]').text()).toContain(copy.conflict)
  await field.setValue('only-for-test')
  await w.get('form').trigger('submit')
  expect(http.patch.mock.calls[1][1]).toMatchObject({
    revision: 3,
    credential: JSON.stringify({ access_token: 'only-for-test' }),
    credential_mode: 'token'
  })
  w.unmount()
})
it('O06 登录测试读取真实结果，历史与缓存公告按需展开', async () => {
  const w = await render()
  await w.get('[data-channel-details]').trigger('click')
  await flushPromises()
  http.post.mockResolvedValueOnce({ data: { ok: false, kind: 'login_failed' } })
  await w.get('[data-test-login]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain(copy.login_failed)
  await w.get('[data-changes]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('Standard')
  expect(w.text()).toContain('0.25')
  await w.get('[data-announcements]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('New rates')
  expect(w.text()).toContain(copy.cached)
  w.unmount()
})

it.each([100, 35, 500, 1000])('渠道首屏按站点每页 %i 条加载，列表内筛选不重新请求', async size => {
  const original = http.get.getMockImplementation()!
  const items = Array.from({ length: 26 }, (_, id) => ({ ...channel, id: id + 1, name: 'Site-' + (id + 1) }))
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/channels')) return original(path, opts)
    return { data: { items, total: items.length, pages: 1 } }
  })
  vi.stubGlobal('__APP_CONFIG__', { table_default_page_size: size, table_page_size_options: [50, 100, 500] })
  try {
    const w = await render()
    expect(w.findAll('[data-channel-id]')).toHaveLength(26)
    expect(w.find('.table-pager').exists()).toBe(false)
    await w.get('input[type=search]').setValue('Site-26')
    expect(w.findAll('[data-channel-id]')).toHaveLength(1)
    const requests = http.get.mock.calls.filter(([url]) => url.endsWith('/channels'))
    expect(requests.map(([, opts]) => opts.params.page_size)).toEqual([String(size)])
    w.unmount()
  } finally {
    vi.unstubAllGlobals()
  }
})

it('没有预注入设置时，渠道首次请求等待站点默认值，翻页沿用同一条数', async () => {
  appStore.publicSettingsLoaded = false
  appStore.fetchPublicSettings.mockImplementationOnce(async () => {
    const settings = { table_default_page_size: 10, table_page_size_options: [50, 100] }
    vi.stubGlobal('__APP_CONFIG__', settings)
    appStore.cachedPublicSettings = settings
    appStore.publicSettingsLoaded = true
  })
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/channels')) return original(path, opts)
    return { data: { items: [{ ...channel, id: Number(opts.params.page) }], total: 11, pages: 2 } }
  })
  try {
    const w = await render()
    const pager = w.get('.table-pager')
    expect(pager.find('.page-size-select').exists()).toBe(false)
    await pager.get('button:nth-of-type(2)').trigger('click')
    await flushPromises()
    expect(w.get('[data-channel-id]').attributes('data-channel-id')).toBe('2')
    const requests = http.get.mock.calls.filter(([url]) => url.endsWith('/channels'))
    expect(requests.map(([, opts]) => [opts.params.page, opts.params.page_size])).toEqual([['1', '10'], ['2', '10']])
    expect(appStore.fetchPublicSettings).toHaveBeenCalledOnce()
    w.unmount()
  } finally {
    appStore.cachedPublicSettings = null
    appStore.publicSettingsLoaded = true
    vi.unstubAllGlobals()
  }
})

it('首轮公共设置不可用时先展示渠道，设置恢复后按最新默认值重载第一页', async () => {
  appStore.publicSettingsLoaded = false
  appStore.fetchPublicSettings.mockResolvedValue(null)
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/channels')) return original(path, opts)
    return { data: { items: [channel], total: 26, pages: Math.ceil(26 / Number(opts.params.page_size)) } }
  })
  try {
    const w = await render()
    await w.get('.table-pager button:nth-of-type(2)').trigger('click')
    await flushPromises()
    const settings = { table_default_page_size: 100 }
    vi.stubGlobal('__APP_CONFIG__', settings)
    appStore.cachedPublicSettings = settings
    appStore.publicSettingsLoaded = true
    await flushPromises()
    const requests = http.get.mock.calls.filter(([url]) => url.endsWith('/channels'))
    expect(requests.map(([, opts]) => [opts.params.page, opts.params.page_size])).toEqual([
      ['1', '20'], ['2', '20'], ['1', '100']
    ])
    expect(w.find('.table-pager').exists()).toBe(false)
    w.unmount()
  } finally {
    appStore.cachedPublicSettings = null
    appStore.publicSettingsLoaded = true
    vi.unstubAllGlobals()
  }
})

it('M06 渠道翻页保留筛选条件，搜索重置页码且忽略迟到结果', async () => {
  const original = http.get.getMockImplementation()!
  let finishOld!: (result: unknown) => void
  const old = new Promise(resolve => { finishOld = resolve })
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/channels')) return original(path, opts)
    const { page, search } = opts.params
    if (page === '2') return old
    return { data: { items: [{ ...channel, display_name: search || 'first-page' }], total: 25, pages: 2 } }
  })
  const w = await render()
  expect(w.get('[data-channel-id]').text()).toContain('first-page')
  await w.get('.table-pager button:nth-of-type(2)').trigger('click')
  await flushPromises()
  await w.get('input[type=search]').setValue('new-query')
  await flushPromises()
  finishOld({ data: { items: [{ ...channel, display_name: 'late-result' }], total: 25, pages: 2 } })
  await flushPromises()
  expect(w.get('[data-channel-id]').text()).toContain('new-query')
  const pages = http.get.mock.calls.filter(([url]) => url.endsWith('/channels'))
    .map(([, opts]) => [opts.params.page, opts.params.search])
  expect(pages).toEqual([['1', ''], ['2', ''], ['1', 'new-query']])
  w.unmount()
})


it('自动读取在标签页隐藏或编辑时暂停，恢复后只读取已保存数据', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: false, toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  let isHidden = false
  const hidden = vi.spyOn(document, 'hidden', 'get').mockImplementation(() => isHidden)
  let wrapper: Awaited<ReturnType<typeof render>> | undefined
  try {
    wrapper = await render()
    const channelReads = () => http.get.mock.calls.filter(([p]) => p.endsWith('/channels')).length
    isHidden = true
    document.dispatchEvent(new Event('visibilitychange'))
    await vi.advanceTimersByTimeAsync(301_000)
    expect(channelReads()).toBe(1)
    isHidden = false
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(channelReads()).toBe(2)

    await wrapper.get('[data-edit]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-credential]').setValue('typed-while-open')
    await vi.advanceTimersByTimeAsync(301_000)
    expect(channelReads()).toBe(2)
    expect((wrapper.get('[data-credential]').element as HTMLInputElement).value).toBe('typed-while-open')
    await wrapper.get('[role=dialog] form button[type=button]').trigger('click')
    await nextTick()
    await flushPromises()
    expect(channelReads()).toBe(3)
    expect(overviewQueries()).toEqual(['', '', ''])
    expect(historyReads().map(([, { params }]) => params)).toEqual([
      historyQuery('2026-11-25', today),
      historyQuery(day, today),
      historyQuery(day, today)
    ])
    expect(http.post).not.toHaveBeenCalled()
  } finally {
    wrapper?.unmount()
    hidden.mockRestore()
    vi.useRealTimers()
  }
})


it('更换 Sub2API 登录方式时保存结构化令牌，保存完成才刷新渠道', async () => {
  http.post.mockResolvedValueOnce({ data: { channel_id: 4, applied: true, last_checked_at: checked } })
  const w = await render()
  await w.get('[data-edit]').trigger('click')
  await flushPromises()
  expect((w.get('[data-credential]').element as HTMLInputElement).type).toBe('password')
  await w.get('[data-credential-mode]').setValue('password')
  await w.get('[data-credential]').setValue('discarded-on-mode-change')
  await w.get('[data-credential-mode]').setValue('token')
  expect((w.get('[data-credential]').element as HTMLInputElement).value).toBe('')
  await w.get('[data-credential]').setValue('fixture-access')
  await w.get('[data-refresh-token]').setValue('fixture-refresh')
  const button = w.get('[data-save-refresh]').element as HTMLButtonElement
  w.get('form').element.dispatchEvent(new SubmitEvent('submit', { bubbles: true, cancelable: true, submitter: button }))
  await flushPromises()
  expect(http.patch.mock.calls[0][1]).toMatchObject({
    revision: 3,
    credential_mode: 'token',
    credential: JSON.stringify({ access_token: 'fixture-access', refresh_token: 'fixture-refresh' })
  })
  expect(http.post).toHaveBeenCalledWith('/admin/upstream-monitor/channels/4/refresh', null, { timeout: 120000 })
  expect(http.patch.mock.invocationCallOrder[0]).toBeLessThan(http.post.mock.invocationCallOrder[0])
  expect(w.text()).toContain(copy.savedChannel)
  w.unmount()
})

it('新增 NewAPI 可使用会话 Cookie 和用户 ID，错误响应不回显凭据', async () => {
  http.post.mockRejectedValueOnce({ status: 400, message: 'session=fixture-cookie' })
  const w = await render()
  await w.findAll('button').find((button) => button.text().includes(copy.add))!.trigger('click')
  await w.get('form select').setValue('newapi')
  await w.get('[data-credential-mode]').setValue('token')
  await w.get('[data-token-type]').setValue('cookie')
  await w.get('[data-newapi-id]').setValue('123')
  await w.get('[data-credential]').setValue('session=fixture-cookie')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(http.post.mock.calls[0][1]).toMatchObject({
    type: 'newapi',
    credential_mode: 'token',
    credential: JSON.stringify({ cookie: 'session=fixture-cookie', user_id: '123' })
  })
  expect(w.get('[role=alert]').text()).toContain(copy.credentialSaveFailed)
  expect(w.text()).not.toContain('session=fixture-cookie')
  w.unmount()
})


it('自动采集因验证码暂停时仍可手动刷新，并显示具体原因', async () => {
  const original = http.get.getMockImplementation()!
  http.get.mockImplementation(async (path: string, opts) => path.endsWith('/channels') ? {
    data: { items: [{ ...channel, refresh_status: 'failed', last_error: 'upstream captcha_required (status 400)', next_refresh_at: null, auto_refresh_paused: true }] }
  } : original(path, opts))
  const w = await render()
  const row = w.get('[data-row-id="4"]')
  expect(row.text()).toContain(copy.autoRefreshPaused)
  expect(row.text()).toContain(copy.captchaRequired)
  expect(row.get('button.btn-secondary').attributes('disabled')).toBeUndefined()
  await row.get('[data-channel-details]').trigger('click')
  await flushPromises()
  expect(w.get('[role=dialog]').text()).toContain(copy.autoRefreshPaused)
  w.unmount()
})
