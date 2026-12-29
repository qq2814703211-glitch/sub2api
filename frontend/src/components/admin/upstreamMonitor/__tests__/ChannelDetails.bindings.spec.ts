import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import type { Bindings, DailyProfit, Summary } from '@/api/admin/upstreamMonitor'
import zh from '@/i18n/locales/zh/admin/upstreamMonitor'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import ChannelDetails from '../ChannelDetails.vue'

const http = vi.hoisted(() => ({ get: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: http }))

const currentDay = '2026-12-28'
const previousDay = '2026-12-27'
const channel: Summary = {
  id: 4,
  name: 'North',
  display_name: 'North',
  business_timezone: 'Asia/Shanghai',
  type: 'sub2api',
  monitor_enabled: true,
  revision: 1,
  balance: { value: '1.25', currency: 'USD', timezone: 'Asia/Shanghai' },
  today_spent: { value: null, currency: 'USD', timezone: 'Asia/Shanghai' }
}
const bindingPath = '/admin/upstream-monitor/channels/4/bindings'
const accountHistoryButton = '[data-bindings] [aria-busy] button'
const empty: Bindings = {
  active_account_count: 0,
  accounts_by_group: {},
  selected_day: currentDay,
  currency: 'USD',
  timezone: 'UTC',
  business_timezone: 'Asia/Shanghai',
  rows: []
}
const history = [{
  binding_id: 3, account_id: 8, account_name: 'Former account', group_name: 'Silver', group_id: 5,
  remote_key_id: null, remote_key_masked: '', started_at: '2026-10-01T00:00:00Z',
  ended_at: '2026-11-01T00:00:00Z', local_cost: '0.50'
}]
const linked: Bindings = {
  ...empty,
  active_account_count: 1,
  accounts_by_group: { 5: 1 },
  rows: [{
    ...history[0], binding_id: 4, account_name: 'Current account', today_local_cost: '1.25',
    selected_local_cost: '0', total_local_cost: '4.75', upstream_today_debit: '0.10',
    upstream_selected_debit: null, upstream_total_debit: '0.75', upstream_shared: true,
    upstream_shared_account_count: 2, local_coverage_start: '2026-12-01T00:00:00Z',
    local_coverage_end: '2026-12-28T00:00:00Z'
  }],
  history
}
const getBindings = vi.fn()
const currentProfit: DailyProfit = {
  day: currentDay,
  today: currentDay,
  timezone: 'Asia/Shanghai',
  as_of: '2026-12-28T09:00:00Z',
  currency: 'USD',
  total: { site_spend: '5.6', upstream_cost: '2.1', profit: '3.5' },
  observed_channels: 1,
  total_channels: 1,
  key_only_channels: 0,
  unattributed_spend: null,
  channels: { 4: { site_spend: '5.6', upstream_cost: '2.1', profit: '3.5' } },
  groups: {
    5: { site_spend: '5.6', upstream_cost: '2.1', profit: '3.5' },
    6: { site_spend: '0', upstream_cost: null, profit: null, reason: 'missing_cost' }
  },
  bindings: { 4: { site_spend: '1.4', upstream_cost: '2.1', profit: '-0.7' } },
  keys: {}
}

enableAutoUnmount(afterEach)
beforeEach(() => {
  getBindings.mockReset().mockResolvedValue({ data: empty })
  http.get.mockReset().mockImplementation((path: string, options: unknown) => {
    if (path.endsWith('/bindings')) return getBindings(path, options)
    if (path.endsWith('/groups')) {
      return Promise.resolve({ data: { items: [
        { group_id: 6, name: 'Gold', status: 'active', stable_key: 'gold', pinned: false },
        { group_id: 5, name: 'Silver', status: 'active', stable_key: 'silver', pinned: true }
      ] } })
    }
    return Promise.resolve({ data: { ID: 4 } })
  })
})

function render(props: Partial<InstanceType<typeof ChannelDetails>['$props']> = {}, locale: 'zh' | 'en' = 'zh') {
  const errorHandler = vi.fn()
  const wrapper = mount(ChannelDetails, {
    props: { item: channel, version: 0, busy: false, ...props },
    global: {
      config: { errorHandler },
      plugins: [createI18n({
        legacy: false, locale, messages: {
          zh: { admin: zh, common: { loading: '加载中', delete: '删除' } },
          en: { admin: en, common: { loading: 'Loading', delete: 'Delete' } }
        }
      })],
      stubs: { ChannelActivity: true, Icon: true, RouterLink: true, teleport: true }
    }
  })
  return { wrapper, errorHandler }
}

describe('ChannelDetails account bindings', () => {
  it('reuses dates while switching and rereads after a monitor refresh', async () => {
    getBindings.mockImplementation(async (_path, options) => ({ data: {
      ...linked,
      selected_day: options.params.day,
      rows: [{ ...linked.rows[0], upstream_selected_debit: options.params.day === currentDay ? '5' : '7' }]
    } }))
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay, readVersion: 0 })
    await flushPromises()
    await wrapper.setProps({ profitDay: previousDay })
    await flushPromises()
    await wrapper.setProps({ profitDay: currentDay })
    expect(wrapper.get('[data-upstream-cost-period=selected]').text()).toBe('USD 5.00')
    expect(getBindings).toHaveBeenCalledTimes(2)
    getBindings.mockResolvedValueOnce({ data: { ...linked, rows: [] } })
    await wrapper.setProps({ readVersion: 1 })
    await flushPromises()
    expect(getBindings).toHaveBeenCalledTimes(3)
    expect(wrapper.get('[data-bindings]').text()).toContain(zh.upstreamMonitor.noActiveBindings)
    await wrapper.setProps({ profitDay: previousDay })
    await flushPromises()
    expect(getBindings).toHaveBeenCalledTimes(4)
  })

  it('uses a pending default response for the first reported date', async () => {
    let finish!: (response: { data: Bindings }) => void
    getBindings.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const { wrapper } = render({ initialSection: 'bindings', profitDay: '' })
    await wrapper.setProps({ profitDay: currentDay, today: currentDay })
    expect(getBindings).toHaveBeenCalledTimes(1)
    finish({ data: linked })
    await flushPromises()
    expect(wrapper.get('[data-upstream-cost-period=selected]').text()).toContain('USD 0.00*')
    expect(getBindings).toHaveBeenCalledTimes(1)
  })

  it('loads account history on demand once for the channel and preserves the visible date and amounts', async () => {
    const partial = { ...linked, account_history_omitted: true, rows: [linked.rows[0], { ...linked.rows[0], binding_id: 5 }] }
    let finishHistory!: (response: { data: Bindings }) => void
    getBindings.mockResolvedValueOnce({ data: partial })
      .mockReturnValueOnce(new Promise(resolve => { finishHistory = resolve }))
      .mockResolvedValueOnce({ data: { ...partial, selected_day: previousDay, rows: [
        { ...partial.rows[0], upstream_selected_debit: '2.19' }, partial.rows[1]
      ] } })
      .mockResolvedValue({ data: partial })
    const siteTimezone = 'Pacific/Auckland'
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay, profit: currentProfit, siteTimezone })
    await flushPromises()
    const historyButton = () => wrapper.get(accountHistoryButton)
    const accountTotal = (id: number) => wrapper.find(
      '[data-binding-id="' + id + '"] [data-local-cost-period="account_total"]'
    )
    expect(getBindings).toHaveBeenCalledTimes(1)
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, {
      params: { day: currentDay, timezone: siteTimezone, account_history: 'false' }
    })
    expect(wrapper.get('[data-binding-id="4"] [data-local-cost-period="total"]').text()).toBe('4.75')
    expect(wrapper.get('[data-binding-history-id="3"]').text()).toContain('Former account')
    expect(accountTotal(4).exists()).toBe(false)

    await historyButton().trigger('click')
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, {
      params: { day: currentDay, timezone: siteTimezone, account_history: 'true' }
    })
    expect(historyButton().attributes('disabled')).toBeDefined()
    await wrapper.setProps({ profitDay: previousDay })
    await flushPromises()
    const selectedCost = () => wrapper.get('[data-binding-id="4"] [data-upstream-cost-period="selected"]').text()
    expect(selectedCost()).toBe('USD 2.19')

    finishHistory({ data: { ...linked, rows: [
      { ...partial.rows[1], account_total_cost: '0' }, { ...partial.rows[0], account_total_cost: '27.5' }
    ] } })
    await flushPromises()
    expect(accountTotal(4).text()).toContain('USD 27.50')
    expect(accountTotal(5).text()).toContain('USD 0.00')
    expect(selectedCost()).toBe('USD 2.19')
    expect(wrapper.find(accountHistoryButton).exists()).toBe(false)

    await wrapper.setProps({ profitDay: currentDay })
    expect(accountTotal(4).text()).toContain('USD 27.50')
    expect(getBindings).toHaveBeenCalledTimes(3)
    await wrapper.setProps({ readVersion: 1 })
    await flushPromises()
    expect(accountTotal(4).exists()).toBe(false)
    expect(historyButton().text()).toBe(zh.upstreamMonitor.loadAccountHistory)
    await wrapper.setProps({ version: 1 })
    await flushPromises()
    expect(accountTotal(4).exists()).toBe(false)
    expect(historyButton().text()).toBe(zh.upstreamMonitor.loadAccountHistory)
    expect(getBindings.mock.calls.map(([, options]) => options.params.account_history)).toEqual([
      'false', 'true', 'false', 'false', 'false'
    ])
  })

  it('discards an in-flight account history response after the site day changes', async () => {
    const partial = { ...linked, account_history_omitted: true }
    let finishHistory!: (response: { data: Bindings }) => void
    getBindings.mockResolvedValueOnce({ data: partial })
      .mockReturnValueOnce(new Promise(resolve => { finishHistory = resolve }))
      .mockResolvedValue({ data: { ...partial, selected_day: '2026-12-29' } })
    const { wrapper } = render({ initialSection: 'bindings', today: currentDay })
    await flushPromises()
    await wrapper.get(accountHistoryButton).trigger('click')
    await wrapper.setProps({ today: '2026-12-29' })
    await flushPromises()
    finishHistory({ data: { ...linked, rows: [{ ...linked.rows[0], account_total_cost: '99' }] } })
    await flushPromises()
    expect(wrapper.find('[data-local-cost-period=account_total]').exists()).toBe(false)
    expect(wrapper.get(accountHistoryButton).text()).toBe(zh.upstreamMonitor.loadAccountHistory)
    expect(getBindings.mock.calls.map(([, options]) => options.params.account_history)).toEqual(['false', 'true', 'false'])
  })

  it('retries account totals with query_failed and keeps successful totals', async () => {
    const otherBinding = { ...linked.rows[0], binding_id: 5 }
    const partial = { ...linked, account_history_omitted: true, rows: [linked.rows[0], otherBinding] }
    const failed = { account_total_cost: null, account_total_null_reason: 'query_failed' }
    getBindings.mockResolvedValueOnce({ data: partial })
      .mockResolvedValueOnce({ data: { ...linked, rows: [
        { ...linked.rows[0], ...failed }, { ...otherBinding, account_total_cost: '0' }
      ] } })
      .mockResolvedValueOnce({ data: { ...linked, rows: [
        { ...linked.rows[0], account_total_cost: '17' }, { ...otherBinding, ...failed }
      ] } })
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay })
    await flushPromises()
    await wrapper.get(accountHistoryButton).trigger('click')
    await flushPromises()
    const total = (id: number) => wrapper.get(
      '[data-binding-id="' + id + '"] [data-local-cost-period="account_total"]'
    ).text()
    expect(wrapper.get(accountHistoryButton).text()).toBe(zh.upstreamMonitor.retry)
    expect(wrapper.get('[data-bindings] [role=alert]').text()).toContain(zh.upstreamMonitor.localCostReasons.query_failed)
    expect(total(5)).toContain('USD 0.00')

    await wrapper.get(accountHistoryButton).trigger('click')
    await flushPromises()
    expect(total(4)).toContain('USD 17.00')
    expect(total(5)).toContain('USD 0.00')
    expect(wrapper.find(accountHistoryButton).exists()).toBe(false)
    expect(wrapper.find('[data-bindings] [role=alert]').exists()).toBe(false)
  })

  it('retries optional account history without disturbing the binding list and ignores the result after a channel change', async () => {
    const partial = { ...linked, account_history_omitted: true }
    let finishHistory!: (response: { data: Bindings }) => void
    getBindings.mockResolvedValueOnce({ data: partial })
      .mockRejectedValueOnce({ status: 503, message: '服务暂不可用' })
      .mockReturnValueOnce(new Promise(resolve => { finishHistory = resolve }))
      .mockResolvedValue({ data: partial })
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay })
    await flushPromises()
    await wrapper.get(accountHistoryButton).trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-bindings] [role=alert]').text()).toContain('服务暂不可用')
    expect(wrapper.get('[data-binding-id="4"] h4').text()).toBe('Current account')
    await wrapper.get(accountHistoryButton).trigger('click')
    expect(getBindings.mock.calls.map(([, options]) => options.params.account_history)).toEqual(['false', 'true', 'true'])

    await wrapper.setProps({ item: { ...channel, id: 7 }, siteTimezone: 'Asia/Tokyo' })
    await flushPromises()
    expect(getBindings).toHaveBeenCalledTimes(4)
    finishHistory({ data: { ...linked, rows: [{ ...linked.rows[0], account_total_cost: '99' }] } })
    await flushPromises()
    expect(wrapper.find('[data-local-cost-period=account_total]').exists()).toBe(false)
    expect(wrapper.find('[data-bindings] [role=alert]').exists()).toBe(false)
    expect(wrapper.get(accountHistoryButton).text()).toBe(zh.upstreamMonitor.loadAccountHistory)
  })

  it.each([false, true])('keeps cached bindings when returning before a different date finishes (tab changed: %s)', async (changeTab) => {
    let finish!: (response: { data: Bindings }) => void
    getBindings.mockResolvedValueOnce({ data: linked })
      .mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay })
    await flushPromises()

    await wrapper.setProps({ profitDay: previousDay })
    if (changeTab) await wrapper.get('[data-section=diagnostics]').trigger('click')
    await wrapper.setProps({ profitDay: currentDay })
    if (changeTab) await wrapper.get('[data-section=bindings]').trigger('click')
    expect(wrapper.get('[data-upstream-cost-period=selected]').text()).toContain('USD 0.00*')

    finish({ data: { ...empty, selected_day: previousDay } })
    await flushPromises()
    expect(wrapper.get('[data-upstream-cost-period=selected]').text()).toContain('USD 0.00*')
    expect(getBindings).toHaveBeenCalledTimes(2)
  })

  it.each([{ rows: null }, { rows: [] }])('renders the empty state for rows=$rows and keeps historical bindings', async ({ rows }) => {
    getBindings.mockResolvedValueOnce({ data: { ...empty, rows, history } })
    const { wrapper, errorHandler } = render()
    expect(getBindings).not.toHaveBeenCalled()

    await wrapper.get('[data-section=bindings]').trigger('click')
    await flushPromises()

    expect(errorHandler).not.toHaveBeenCalled()
    expect(getBindings).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-bindings]').text()).toContain(zh.upstreamMonitor.noActiveBindings)
    expect(wrapper.get('[data-bindings] details').text()).toContain('Former account')
  })

  it.each(['dialog', 'parent'])('keeps binding rows visible and hides stale amounts during a slow or failed change of the %s date', async (dateOwner) => {
    let rejectSelected!: (reason: unknown) => void
    const upstreamSummary = { today: '0.10', selected: '8.31', total: '0.75', currency: 'USD', key_count: 1, shared_key_count: 1 }
    const firstDay: Bindings = {
      ...linked,
      rows: [{ ...linked.rows[0], selected_local_cost: '7.14', upstream_selected_debit: '6.23', upstream_selected_estimated: true }],
      upstream_summary: { ...upstreamSummary, selected_estimated: true }
    }
    const secondDay: Bindings = {
      ...firstDay,
      selected_day: previousDay,
      rows: [{ ...firstDay.rows[0], selected_local_cost: '1.18', upstream_selected_debit: '2.19', upstream_selected_estimated: false }],
      upstream_summary: { ...upstreamSummary, selected: '3.16' }
    }
    getBindings.mockResolvedValueOnce({ data: firstDay })
      .mockReturnValueOnce(new Promise((_, reject) => { rejectSelected = reject }))
      .mockResolvedValueOnce({ data: secondDay })
    const { wrapper } = render(dateOwner === 'parent' ? { profitDay: currentDay } : {})
    await wrapper.get('[data-section=bindings]').trigger('click')
    await flushPromises()
    const section = () => wrapper.get('[data-bindings]')
    const local = () => section().get('[data-local-cost-period="selected"]').text()
    const debit = () => section().get('[data-upstream-cost-period="selected"]').text()
    const summary = () => section().get('[data-key-summary-period="selected"]').text()
    expect(section().get('h4').text()).toBe('Current account')
    expect(section().text()).toContain('1.25')
    expect(local()).toBe('7.14')
    expect(debit()).toContain('USD 6.23*')
    expect(summary()).toContain('USD 8.31*')

    await section().get('input').setValue(previousDay)
    if (dateOwner === 'parent') await wrapper.setProps({ profitDay: previousDay })
    expect(section().get('[role=status]').text()).toBe('加载中')
    expect([local(), debit(), summary()]).toEqual(['—', '—', '—'])
    rejectSelected({ status: 503, message: '服务暂不可用' })
    await flushPromises()
    expect(section().get('[role=alert]').text()).toContain('服务暂不可用')
    expect(section().text()).toContain(previousDay)
    expect([local(), debit(), summary()]).toEqual(['—', '—', '—'])
    expect(section().get('[data-local-cost-period="today"]').text()).toBe('1.25')
    expect(section().get('[data-upstream-cost-period="total"]').text()).toBe('USD 0.75')
    expect(section().get('h4').text()).toBe('Current account')
    expect(section().get('input').element.value).toBe(previousDay)

    await section().get('[role=alert] button').trigger('click')
    await flushPromises()
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: previousDay, timezone: expect.any(String), account_history: 'false' } })
    expect(section().find('[role=alert]').exists()).toBe(false)
    expect([local(), debit(), summary()]).toEqual(['1.18', 'USD 2.19', 'USD 3.16'])
  })

  it.each(['zh', 'en'] as const)('marks estimated key charges in the row and summary only when an amount exists (%s)', async (locale) => {
    getBindings.mockResolvedValueOnce({ data: {
      ...linked,
      rows: [{
        ...linked.rows[0], upstream_today_debit: '0', upstream_selected_debit: '0.65', upstream_total_debit: null, total_local_cost: null,
        upstream_today_estimated: false, upstream_selected_estimated: true, upstream_total_estimated: true
      }],
      upstream_summary: {
        today: null, selected: '0.65', total: '0.75', currency: 'USD', key_count: 1, shared_key_count: 1,
        today_estimated: true, selected_estimated: false, total_estimated: true
      }
    } })
    const strings = (locale === 'zh' ? zh : en).upstreamMonitor.profit
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay }, locale)
    await flushPromises()

    for (const [attribute, markedPeriod, amount] of [
      ['data-upstream-cost-period', 'selected', 'USD 0.65'],
      ['data-key-summary-period', 'total', 'USD 0.75']
    ]) {
      for (const period of ['today', 'selected', 'total']) {
        const cell = wrapper.get('[' + attribute + '="' + period + '"]')
        const marker = cell.find('[data-profit-estimate]')
        expect(marker.exists()).toBe(period === markedPeriod)
        if (period === markedPeriod) {
          expect(cell.text()).toContain(amount + '*')
          expect(marker.attributes('aria-hidden')).toBe('true')
          const trigger = cell.get('button[data-profit-source]')
          expect(trigger.attributes('data-profit-source')).toBe(strings.estimatedKeyDebit)
          await trigger.trigger('click')
          expect(cell.get('[role=tooltip]').text()).toBe(strings.estimatedKeyDebit)
          await trigger.trigger('blur')
          expect(cell.find('[role=tooltip]').exists()).toBe(false)
        }
      }
    }
    expect(wrapper.get('[data-upstream-cost-period="today"]').text()).toBe('USD 0.00')
  })

  it('keeps the tab and dialog controls usable during a slow read and ignores its late result', async () => {
    let resolveSlow!: (response: { data: Bindings }) => void
    getBindings.mockReturnValueOnce(new Promise((resolve) => { resolveSlow = resolve }))
      .mockResolvedValueOnce({ data: empty })
    const { wrapper } = render()
    const tab = () => wrapper.get('[data-section=bindings]')
    await tab().trigger('click')
    expect(wrapper.get('[data-bindings] [role=status]').text()).toBe('加载中')
    await tab().trigger('click')
    expect(getBindings).toHaveBeenCalledTimes(1)

    await wrapper.get('[data-section=diagnostics]').trigger('click')
    expect(wrapper.find('[data-bindings]').exists()).toBe(false)
    await wrapper.setProps({ version: 1 })
    await tab().trigger('click')
    await flushPromises()
    expect(getBindings).toHaveBeenCalledTimes(2)
    resolveSlow({ data: linked })
    await flushPromises()
    expect(wrapper.get('[data-bindings]').text()).toContain(zh.upstreamMonitor.noActiveBindings)
    expect(wrapper.get('[data-bindings]').text()).not.toContain('Current account')
    await wrapper.get('[aria-label="Close modal"]').trigger('click')
    expect(wrapper.emitted('close')).toHaveLength(1)
  })

  it('displays each local cost reason in its own period and keeps a real zero', async () => {
    getBindings.mockResolvedValueOnce({ data: {
      ...linked,
      rows: [{
        ...linked.rows[0],
        today_local_cost: null,
        today_local_null_reason: 'no_requests',
        selected_local_cost: null,
        selected_local_null_reason: 'before_binding',
        total_local_cost: null,
        total_local_null_reason: 'account_stats_unsettled',
        account_total_cost: null,
        account_total_null_reason: 'query_failed',
        local_null_reason: 'account_stats_unsettled'
      }, {
        ...linked.rows[0],
        binding_id: 5,
        today_local_cost: null,
        today_local_null_reason: 'no_data',
        selected_local_cost: '0',
        account_total_cost: '0'
      }]
    } })
    const { wrapper } = render({ initialSection: 'bindings' })
    await flushPromises()

    const local = (id: number, period: string) => wrapper.get(
      '[data-binding-id="' + id + '"] [data-local-cost-period="' + period + '"]'
    ).text()
    const copy = zh.upstreamMonitor
    expect(local(4, 'today')).toBe(copy.localCostReasons.no_requests)
    expect(local(4, 'selected')).toBe(copy.localCostReasons.before_binding)
    expect(local(4, 'total')).toBe(copy.localCostReasons.account_stats_unsettled)
    expect(local(4, 'account_total')).toContain(copy.localCostReasons.query_failed)
    expect(wrapper.get('[data-binding-id="4"]').text()).not.toContain(copy.account_stats_unsettled)
    expect(local(5, 'today')).toBe(copy.localCostReasons.no_data)
    expect(local(5, 'selected')).toBe('—')
    expect(wrapper.get('[data-binding-id="5"] [data-upstream-cost-period="selected"]').text()).toContain('USD 0.00*')
    expect(local(5, 'account_total')).toContain('USD 0.00')
    expect(wrapper.get('[data-bindings]').text()).not.toContain(copy.loadAccountHistory)
  })

  it('uses Key charges first, including real zero, and labels per-period request estimates once', async () => {
    getBindings.mockResolvedValueOnce({ data: {
      ...linked,
      rows: [{
        ...linked.rows[0], upstream_today_debit: '0', today_local_cost: '1.25', upstream_selected_debit: null,
        selected_local_cost: '0.43', upstream_total_debit: '3.21', total_local_cost: '7.65'
      }]
    } })
    const { wrapper } = render({ initialSection: 'bindings', profit: { ...currentProfit, bindings: {
      4: { site_spend: '1.4', upstream_cost: null, profit: null, reason: 'missing_cost' }
    } } })
    await flushPromises()
    const row = wrapper.get('[data-binding-id="4"]')
    const cell = (period: string) => row.get('[data-upstream-cost-period="' + period + '"]')
    expect(row.get('thead').text()).toContain(zh.upstreamMonitor.bindingKeyCost)
    expect(row.get('thead').text()).toContain(zh.upstreamMonitor.requestCost)
    expect(cell('today').text()).toBe('USD 0.00')
    expect(cell('total').text()).toBe('USD 3.21')
    expect(cell('selected').text()).toContain('USD 0.43*')
    expect(cell('selected').get('[data-request-cost-fallback]').text()).toBe(zh.upstreamMonitor.requestCostFallback)
    expect(row.get('[data-local-cost-period="selected"]').text()).toBe('—')
    expect(row.get('[data-local-cost-period="today"]').text()).toBe('1.25')
    expect(row.get('[data-profit-field="profit"]').text()).toBe('—' + zh.upstreamMonitor.noData)
  })

  it('accepts a legacy selected debit without exposing key-wide site sales or profit', async () => {
    const { upstream_selected_debit: _old, ...row } = linked.rows[0]
    getBindings.mockResolvedValueOnce({ data: { ...linked, rows: [{ ...row, upstream_debit: '2.10' }] } })
    const { wrapper } = render({ initialSection: 'bindings', profit: { ...currentProfit, bindings: {
      4: { site_spend: '102', account_spend: '1.4', upstream_cost: '2.1', profit: '99.9', shared: true }
    } } })
    await flushPromises()
    const binding = wrapper.get('[data-binding-id="4"]')
    expect(binding.get('[data-profit-field="site_spend"]').text()).toBe('USD 1.40')
    expect(binding.get('[data-profit-field="upstream_cost"]').text()).toBe('USD 2.10')
    expect(binding.get('[data-profit-field="profit"]').text()).toBe('—' + zh.upstreamMonitor.noData)
    expect(binding.text()).not.toMatch(/102|99.90|共享 Key/)
  })

  it.each([
    { debit: '2.10', matches: true },
    { debit: '0', matches: false }
  ])('keeps the selected debit and suppresses a conflicting profit ($debit)', async ({ debit, matches }) => {
    getBindings.mockResolvedValueOnce({ data: { ...linked, rows: [{ ...linked.rows[0], upstream_selected_debit: debit }] } })
    const { wrapper } = render({ initialSection: 'bindings', profit: currentProfit })
    await flushPromises()
    const binding = wrapper.get('[data-binding-id="4"]')
    expect(binding.get('[data-profit-field="upstream_cost"]').text()).toBe(matches ? 'USD 2.10' : 'USD 0.00')
    expect(binding.get('[data-profit-field="profit"]').text()).toBe(matches ? 'USD -0.70' : '—' + zh.upstreamMonitor.noData)
    expect(binding.text().includes(zh.upstreamMonitor.bindingReportMismatch)).toBe(!matches)
  })

  it('does not substitute a request estimate for a historical cost omitted by the report', async () => {
    getBindings.mockResolvedValueOnce({ data: linked })
    const { wrapper } = render({ initialSection: 'bindings', profit: { ...currentProfit, bindings: {
      ...currentProfit.bindings, 3: { site_spend: '0.25', upstream_cost: null, profit: null }
    } } })
    await flushPromises()
    const binding = wrapper.get('[data-binding-history-id="3"]')
    expect(binding.get('[data-profit-field="site_spend"]').text()).toBe('USD 0.25')
    expect(binding.get('[data-profit-field="upstream_cost"]').text()).toBe('—' + zh.upstreamMonitor.noData)
    expect(binding.get('[data-profit-field="profit"]').text()).toBe('—' + zh.upstreamMonitor.noData)
    expect(binding.text()).toContain(zh.upstreamMonitor.historicalRequestCost + ' · USD 0.50')
  })

  it('uses one selected date and reads the metrics by group and binding ID', async () => {
    const { wrapper } = render({ initialSection: 'groups', profitDay: '', profit: currentProfit })
    await flushPromises()
    const groupValue = (group: number, field: string) => wrapper.get(
      '[data-detail-groups] [data-group-id="' + group + '"] [data-profit-field="' + field + '"]'
    ).text()
    const date = () => wrapper.get<HTMLInputElement>('[data-detail-profit-date] [data-profit-date]')
    expect(wrapper.get('[data-detail-groups]').text()).toContain(zh.upstreamMonitor.groupSortHint)
    expect(wrapper.findAll('[data-group-id]').map(group => group.attributes('data-group-id'))).toEqual(['5', '6'])
    expect(date().element.value).toBe(currentDay)
    expect(groupValue(5, 'profit')).toBe('USD 3.50')
    expect(groupValue(6, 'site_spend')).toBe('USD 0.00')
    expect(groupValue(6, 'profit')).toBe('—' + zh.upstreamMonitor.noData)
    expect(wrapper.get('[data-group-id="6"] [data-profit-reason]').text()).toBe(zh.upstreamMonitor.profit.reasons.missing_cost)
    expect(getBindings).not.toHaveBeenCalled()

    await date().setValue(previousDay)
    expect(wrapper.emitted('profitDayChange')).toEqual([[previousDay]])
    await wrapper.setProps({ profitDay: previousDay, profitLoading: true })
    expect(groupValue(5, 'profit')).not.toContain('3.50')
    const previousProfit = {
      ...currentProfit,
      day: previousDay,
      groups: {
        5: { site_spend: '0', upstream_cost: '0.00001', profit: '-0.00001' },
        6: { site_spend: '2', upstream_cost: '2', profit: '0' }
      },
      bindings: { 4: { ...currentProfit.bindings[4], site_spend: '4.6', profit: '2.5' } }
    }
    await wrapper.setProps({ profit: previousProfit, profitLoading: false })
    const priorGroup = (id: number) => wrapper.get('[data-group-id="' + id + '"] [data-profit-field="profit"]')
    expect(groupValue(5, 'site_spend')).toBe('USD 0.00')
    expect(groupValue(5, 'profit')).toBe('USD -0.00001')
    expect(priorGroup(5).get('span').classes()).toContain('text-red-700')
    expect(priorGroup(5).find('[data-profit-estimate]').exists()).toBe(false)
    expect(groupValue(6, 'profit')).toBe('USD 0.00')
    expect(priorGroup(6).find('.text-red-700').exists()).toBe(false)
    getBindings.mockResolvedValueOnce({ data: { ...linked, selected_day: previousDay } })
    await wrapper.get('[data-section=bindings]').trigger('click')
    await flushPromises()
    expect(getBindings).toHaveBeenCalledTimes(1)
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: previousDay, timezone: currentProfit.timezone, account_history: 'false' } })
    expect(date().element.value).toBe(previousDay)
    const row = wrapper.get('[data-binding-id="4"]')
    expect(row.get('[data-profit-field="site_spend"]').text()).toBe('USD 4.60')
    expect(row.find('[data-profit-field="account_spend"]').exists()).toBe(false)
    expect(row.findAll('[data-profit-field="upstream_cost"]')).toHaveLength(1)
    expect(row.get('[data-profit-field="upstream_cost"]').text()).toBe('USD 2.10')
    expect(row.get('[data-profit-field="profit"]').text()).toBe('USD 2.50')

    await wrapper.get('[data-detail-profit-date] [data-profit-today]').trigger('click')
    expect(wrapper.emitted('profitDayChange')).toEqual([[previousDay], ['']])
    await wrapper.setProps({ profitDay: currentDay, profitLoading: true })
    await flushPromises()
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: currentDay, timezone: currentProfit.timezone, account_history: 'false' } })
    expect(date().element.value).toBe(currentDay)
  })

  it.each(['zh', 'en'] as const)('marks each estimate independently for current and historical account metrics (%s)', async (locale) => {
    getBindings.mockResolvedValueOnce({ data: linked })
    const strings = (locale === 'zh' ? zh : en).upstreamMonitor.profit
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay, profit: {
      ...currentProfit,
      bindings: {
        4: { ...currentProfit.bindings[4], inferred: true, cost_source: 'account_key' },
        3: {
          ...currentProfit.bindings[4], site_spend: '1', upstream_cost: '2.1', profit: '-1.1',
          inferred: true, partial: true, cost_source: 'api_key'
        }
      }
    } }, locale)
    await flushPromises()

    const historical = wrapper.get('[data-binding-history-id="3"]')
    const source = (scope: typeof historical, field: string) => scope
      .get('[data-profit-field="' + field + '"] [data-profit-source]').attributes('data-profit-source')
    expect(historical.get('[data-profit-field="site_spend"]').text()).toBe('USD 1.00*')
    expect(historical.findAll('[data-profit-estimate]')).toHaveLength(2)
    expect(historical.get('[data-profit-field="site_spend"] [data-profit-estimate]').text()).toBe('*')
    const loss = historical.get('[data-profit-field="profit"] button')
    expect(loss.text()).toBe('USD -1.10*')
    expect(loss.classes()).toContain('text-red-700')
    expect(historical.get('[data-profit-field="profit"] [data-profit-estimate]').text()).toBe('*')
    expect(source(historical, 'site_spend')).toContain(strings.inferred)
    expect(source(historical, 'upstream_cost')).toContain(strings.costSources.api_key)
    const current = wrapper.get('[data-binding-id="4"]')
    expect(current.findAll('[data-profit-estimate]')).toHaveLength(2)
    expect(current.get('[data-profit-field="site_spend"] [data-profit-estimate]').text()).toBe('*')
    expect(source(current, 'site_spend')).toContain(strings.inferred)
    expect(source(current, 'profit')).toContain(strings.costSources.account_key)
    expect(wrapper.get('[data-bindings]').text()).not.toMatch(/共享 Key|shared key/i)
    expect(wrapper.get('details').text()).toContain(strings.historyAccountSpendScope)
    expect(current.text()).not.toContain(strings.historyAccountSpendScope)
  })
})
