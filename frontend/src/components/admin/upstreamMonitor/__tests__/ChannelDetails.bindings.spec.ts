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
  bindings: { 4: { site_spend: '5.6', upstream_cost: '2.1', profit: '3.5', shared: true, account_spend: '1.4' } },
  keys: {}
}

enableAutoUnmount(afterEach)
beforeEach(() => {
  getBindings.mockReset().mockResolvedValue({ data: empty })
  http.get.mockReset().mockImplementation((path: string, options: unknown) => {
    if (path.endsWith('/bindings')) return getBindings(path, options)
    if (path.endsWith('/groups')) {
      return Promise.resolve({ data: { items: [
        { group_id: 5, name: 'Silver', status: 'active', stable_key: 'silver', pinned: true },
        { group_id: 6, name: 'Gold', status: 'active', stable_key: 'gold', pinned: false }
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
      rows: [{ ...linked.rows[0], selected_local_cost: options.params.day === currentDay ? '5' : '7' }]
    } }))
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay, readVersion: 0 })
    await flushPromises()
    await wrapper.setProps({ profitDay: previousDay })
    await flushPromises()
    await wrapper.setProps({ profitDay: currentDay })
    expect(wrapper.get('[data-local-cost-period=selected]').text()).toBe('5.00')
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
    expect(wrapper.get('[data-local-cost-period=selected]').text()).toBe('0.00')
    expect(getBindings).toHaveBeenCalledTimes(1)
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
    expect(wrapper.get('[data-local-cost-period=selected]').text()).toBe('0.00')

    finish({ data: { ...empty, selected_day: previousDay } })
    await flushPromises()
    expect(wrapper.get('[data-local-cost-period=selected]').text()).toBe('0.00')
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
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: previousDay, timezone: expect.any(String) } })
    expect(section().find('[role=alert]').exists()).toBe(false)
    expect([local(), debit(), summary()]).toEqual(['1.18', 'USD 2.19', 'USD 3.16'])
  })

  it.each(['zh', 'en'] as const)('marks estimated key charges in the row and summary only when an amount exists (%s)', async (locale) => {
    getBindings.mockResolvedValueOnce({ data: {
      ...linked,
      rows: [{
        ...linked.rows[0], upstream_today_debit: '0', upstream_selected_debit: '0.65', upstream_total_debit: null,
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
    expect(local(5, 'selected')).toBe('0.00')
    expect(local(5, 'account_total')).toContain('USD 0.00')
  })

  it('uses a shared selected date and reads the metrics by group and binding ID', async () => {
    const { wrapper } = render({ initialSection: 'groups', profitDay: '', profit: currentProfit })
    await flushPromises()
    const groupValue = (group: number, field: string) => wrapper.get(
      '[data-detail-groups] [data-group-id="' + group + '"] [data-profit-field="' + field + '"]'
    ).text()
    const date = () => wrapper.get<HTMLInputElement>('[data-detail-profit-date] [data-profit-date]')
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
      bindings: { 4: { ...currentProfit.bindings[4], site_spend: '4.6', account_spend: '1.1', profit: '2.5' } }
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
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: previousDay, timezone: expect.any(String) } })
    expect(date().element.value).toBe(previousDay)
    const row = wrapper.get('[data-binding-id="4"]')
    expect(row.get('[data-profit-field="site_spend"]').text()).toBe('USD 4.60')
    expect(row.get('[data-profit-field="account_spend"]').text()).toBe('USD 1.10')
    expect(row.get('[data-profit-field="upstream_cost"]').text()).toBe('USD 2.10')
    expect(row.get('[data-profit-field="profit"]').text()).toBe('USD 2.50')

    await wrapper.get('[data-detail-profit-date] [data-profit-today]').trigger('click')
    expect(wrapper.emitted('profitDayChange')).toEqual([[previousDay], ['']])
    await wrapper.setProps({ profitDay: currentDay, profitLoading: true })
    await flushPromises()
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: currentDay, timezone: expect.any(String) } })
    expect(date().element.value).toBe(currentDay)
  })

  it.each(['zh', 'en'] as const)('marks each estimate independently for current and historical shared keys (%s)', async (locale) => {
    getBindings.mockResolvedValueOnce({ data: linked })
    const strings = (locale === 'zh' ? zh : en).upstreamMonitor.profit
    const { wrapper } = render({ initialSection: 'bindings', profitDay: currentDay, profit: {
      ...currentProfit,
      bindings: {
        4: { ...currentProfit.bindings[4], account_inferred: true, cost_source: 'account_key' },
        3: {
          ...currentProfit.bindings[4], site_spend: '1', upstream_cost: '2.1', profit: '-1.1',
          account_spend: '0.75', inferred: true, partial: true, cost_source: 'api_key'
        }
      }
    } }, locale)
    await flushPromises()

    const historical = wrapper.get('[data-binding-history-id="3"]')
    const source = (scope: typeof historical, field: string) => scope
      .get('[data-profit-field="' + field + '"] [data-profit-source]').attributes('data-profit-source')
    expect(historical.get('[data-profit-field="account_spend"]').text()).toBe('USD 0.75')
    expect(historical.findAll('[data-profit-estimate]')).toHaveLength(2)
    expect(historical.get('[data-profit-field="site_spend"] [data-profit-estimate]').text()).toBe('*')
    const loss = historical.get('[data-profit-field="profit"] button')
    expect(loss.text()).toBe('USD -1.10*')
    expect(loss.classes()).toContain('text-red-700')
    expect(historical.get('[data-profit-field="profit"] [data-profit-estimate]').text()).toBe('*')
    expect(source(historical, 'site_spend')).toContain(strings.inferred)
    expect(source(historical, 'upstream_cost')).toContain(strings.costSources.api_key)
    const current = wrapper.get('[data-binding-id="4"]')
    expect(current.findAll('[data-profit-estimate]')).toHaveLength(1)
    expect(current.get('[data-profit-field="account_spend"] [data-profit-estimate]').text()).toBe('*')
    expect(source(current, 'account_spend')).toContain(strings.inferred)
    expect(source(current, 'profit')).toContain(strings.costSources.account_key)
    expect(wrapper.findAll('[data-bindings] p').filter(note => note.text() === strings.sharedKeyScope)).toHaveLength(1)
    expect(wrapper.get('details').text()).toContain(strings.historyAccountSpendScope)
    expect(current.text()).not.toContain(strings.historyAccountSpendScope)
  })
})
