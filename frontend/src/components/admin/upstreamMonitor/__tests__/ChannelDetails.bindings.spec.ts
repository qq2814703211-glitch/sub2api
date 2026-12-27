import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import type { Bindings, Summary } from '@/api/admin/upstreamMonitor'
import zh from '@/i18n/locales/zh/admin/upstreamMonitor'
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

enableAutoUnmount(afterEach)
beforeEach(() => {
  getBindings.mockReset().mockResolvedValue({ data: empty })
  http.get.mockReset().mockImplementation((path, options) =>
    path.endsWith('/bindings') ? getBindings(path, options) : Promise.resolve({ data: { ID: 4 } })
  )
})

function render() {
  const errorHandler = vi.fn()
  const wrapper = mount(ChannelDetails, {
    props: { item: channel, version: 0, busy: false },
    global: {
      config: { errorHandler },
      plugins: [createI18n({
        legacy: false, locale: 'zh', messages: { zh: { admin: zh, common: { loading: '加载中', delete: '删除' } } }
      })],
      stubs: { ChannelActivity: true, Icon: true, RouterLink: true, teleport: true }
    }
  })
  return { wrapper, errorHandler }
}

describe('ChannelDetails account bindings', () => {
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

  it('shows active binding rows and preserves the previous date result when retrying an error', async () => {
    getBindings.mockResolvedValueOnce({ data: linked })
      .mockRejectedValueOnce({ status: 503, message: '服务暂不可用' })
      .mockResolvedValueOnce({ data: { ...empty, selected_day: previousDay } })
    const { wrapper } = render()
    await wrapper.get('[data-section=bindings]').trigger('click')
    await flushPromises()
    const section = () => wrapper.get('[data-bindings]')
    expect(section().get('h4').text()).toBe('Current account')
    expect(section().text()).toContain('1.25')

    await section().get('input').setValue(previousDay)
    await flushPromises()
    expect(section().get('[role=alert]').text()).toContain('服务暂不可用')
    expect(section().text()).toContain(currentDay)
    expect(section().get('h4').text()).toBe('Current account')
    expect(section().get('input').element.value).toBe(previousDay)

    await section().get('[role=alert] button').trigger('click')
    await flushPromises()
    expect(getBindings).toHaveBeenLastCalledWith(bindingPath, { params: { day: previousDay, timezone: expect.any(String) } })
    expect(section().find('[role=alert]').exists()).toBe(false)
    expect(section().text()).toContain(zh.upstreamMonitor.noActiveBindings)
    expect(section().text()).toContain(previousDay)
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
})
