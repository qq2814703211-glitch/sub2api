import { beforeEach, expect, it, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { routeLocationKey, routerKey } from 'vue-router'
import UsageView from '../UsageView.vue'

const api = vi.hoisted(() => ({
  query: vi.fn(), getStats: vi.fn(), getDashboardSnapshotV2: vi.fn(), getDashboardModels: vi.fn(),
  listMyErrorRequests: vi.fn(), traffic: vi.fn(), trafficKeys: vi.fn(),
}))
const replace = vi.fn()
vi.mock('@/api', () => ({ usageAPI: api, keysAPI: { list: async () => ({ items: [] }) }, userGroupsAPI: { getAvailable: async () => [] } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ cachedPublicSettings: { allow_user_view_error_requests: true },
  showInfo: vi.fn(), showSuccess: vi.fn(), showWarning: vi.fn(), showError: vi.fn(),
}) }))
vi.mock('vue-i18n', async () => ({ ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'), useI18n: () => ({ t: (k: string) => k }) }))
const range = { start_date: '2026-06-20', end_date: '2026-06-21', model: 'client-v1' }
const row = { id: 7, request_id: 'trace007', model: 'client-v1', total_cost: 1, actual_cost: 0.5, account_cost: 345.8, upstream_model: 'private-name' }
async function open(query: Record<string,string> = range) {
  const w = mount(UsageView, { global: {
    provide: { [routeLocationKey as symbol]: { query }, [routerKey as symbol]: { replace } },
    stubs: {
      AppLayout: { template: '<main><slot /></main>' }, Icon: true, DateRangePicker: true, Select: true,
      Pagination: true, UsageTable: true, UsageStatsCards: true, TokenUsageTrend: true,
      GroupDistributionChart: true, ModelDistributionChart: true, EndpointDistributionChart: true,
      UserErrorRequestsTable: true,
    },
  } })
  await flushPromises()
  return w
}
beforeEach(() => {
  vi.clearAllMocks()
  api.query.mockResolvedValue({ items: [row], total: 1 })
  api.getStats.mockResolvedValue({ total_requests: 1, endpoints: [] })
  api.getDashboardSnapshotV2.mockResolvedValue({ trend: [], groups: [] })
  api.getDashboardModels.mockResolvedValue({ models: [] })
  api.listMyErrorRequests.mockResolvedValue({ items: [], total: 0 })
})

it('DC01 restores the requested window, protocol and page before the first query and clears on reset', async () => {
  const w = await open({ ...range, granularity: 'hour', request_type: 'stream', page: '2', group_id: '4' })
  expect(api.query.mock.calls[0][0]).toMatchObject({ ...range, page: 2, request_type: 'stream', group_id: 4, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone })
  expect(api.getDashboardSnapshotV2.mock.calls[0][0]).toMatchObject({ ...range, granularity: 'hour' })
  await w.findAll('button').find(b => b.text() === 'common.reset')!.trigger('click')
  await flushPromises()
  expect(api.query.mock.calls.at(-1)![0].model).toBeUndefined()
  expect(replace.mock.calls.at(-1)![0].query.model).toBeUndefined()
  w.unmount()
})

it('DC02 distinguishes unavailable trend from zero and retries without changing the window or the bill', async () => {
  api.getDashboardSnapshotV2.mockRejectedValueOnce(new Error('offline'))
  const w = await open()
  expect(w.find('[data-test="retry-trend"]').exists()).toBe(true)
  await w.get('[data-test="retry-trend"]').trigger('click')
  await flushPromises()
  expect(w.find('[data-test="retry-trend"]').exists()).toBe(false)
  expect(api.getDashboardSnapshotV2.mock.calls[1][0]).toMatchObject(range)
  expect(api.getStats).toHaveBeenCalledTimes(1)
  expect(w.findComponent({ name: 'UsageStatsCards' }).props('stats')).toMatchObject({ total_requests: 1 })
  w.unmount()
})

it('DC03 loads only expanded traffic, marks hidden errors, stops hidden polling and cancels on leaving', async () => {
  const report = { summary: { inflight: 1, settled: 2, errors: 0 }, errors: { visible: false },
    inflight: { items: [{ request_id: 'mine-42', model: 'client-v1', elapsed_ms: 600, started_at: '2026-06-21T02:00:00Z' }] } }
  api.traffic.mockResolvedValue(report)
  api.trafficKeys.mockResolvedValue({ items: [{ id: 91, name: 'old', deleted: true }] })
  const w = await open()
  expect(api.traffic).not.toHaveBeenCalled()
  expect(w.find('[data-test="toggle-traffic"]').exists()).toBe(true)
  await w.get('[data-test="toggle-traffic"]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('mine-42')
  expect(w.text()).toContain('usagePanel.hiddenErrors')
  expect(w.find('[data-test=traffic-model]').exists()).toBe(true)
  await w.get('[data-test=traffic-model]').setValue('client-v1')
  await w.get('[data-test=traffic-filter]').trigger('submit')
  await flushPromises()
  expect(api.traffic.mock.calls.at(-1)![0].model).toBe('client-v1')
  await w.get('[data-test="traffic-search"]').setValue('#91')
  await w.get('[data-test="traffic-search-form"]').trigger('submit')
  await flushPromises()
  expect(api.trafficKeys.mock.calls.at(-1)![0]).toBe('#91')
  expect(w.text()).toContain('usagePanel.deleted')
  await w.get('[data-test="traffic-key"]').setValue('91')
  await flushPromises()
  expect(api.traffic.mock.calls.at(-1)![0]).toMatchObject({ api_key_id: 91, state: 'all', hours: 24 })
  Object.defineProperty(document, 'hidden', { configurable: true, value: true })
  document.dispatchEvent(new Event('visibilitychange'))
  const count = api.traffic.mock.calls.length
  vi.useFakeTimers()
  await vi.advanceTimersByTimeAsync(16000)
  vi.useRealTimers()
  expect(api.traffic).toHaveBeenCalledTimes(count)
  Object.defineProperty(document, 'hidden', { configurable: true, value: false })
  api.traffic.mockReturnValueOnce(new Promise(() => {}))
  document.dispatchEvent(new Event('visibilitychange'))
  await flushPromises()
  expect(api.traffic).toHaveBeenCalledTimes(count + 1)
  const signal = api.traffic.mock.calls.at(-1)![1]
  w.unmount()
  expect(signal.aborted).toBe(true)
  Reflect.deleteProperty(document, 'hidden')
})

it('DC04 restores independent error filters and pagination; switching records cannot overwrite them', async () => {
  const w = await open({ ...range, tab: 'errors', error_model: 'business', error_status: '429', error_page: '3', error_key: '11' })
  expect(api.listMyErrorRequests).toHaveBeenCalledTimes(1)
  expect(w.findComponent({ name: 'UsageStatsCards' }).exists()).toBe(false)
  expect(api.listMyErrorRequests.mock.calls[0][0]).toMatchObject({ model: 'business', status_code: 429, api_key_id: 11, page: 3 })
  await w.findAll('button').find(b => b.text() === 'usage.tabs.usage')!.trigger('click')
  expect(api.query.mock.calls[0][0]).toMatchObject(range)
  await w.findAll('button').find(b => b.text() === 'usage.tabs.errors')!.trigger('click')
  expect(api.listMyErrorRequests.mock.calls.at(-1)![0].page).toBe(3)
  w.unmount()
})

it('DC05 keeps the request identifier selectable and exports only the public row in the selected window', async () => {
  const w = await open()
  await w.get('[data-testid="usage-column-settings"]').trigger('click')
  expect(w.find('[data-testid="usage-column-toggle-request_id"]').exists()).toBe(true)
  const table = w.findComponent({ name: 'UsageTable' })
  expect(table.props('showAccountBilling')).toBe(false)
  expect(table.props('showUpstreamEndpoint')).toBe(false)
  let csv = ''
  vi.stubGlobal('Blob', class { constructor(parts: string[]) { csv = parts.join('') } })
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  vi.stubGlobal('URL', { createObjectURL: () => 'blob:test', revokeObjectURL: vi.fn() })
  try {
    await w.findAll('button').find(b => b.text() === 'usage.exportCsv')!.trigger('click')
    await flushPromises()
    expect(api.query.mock.calls.at(-1)![0]).toMatchObject({ ...range, page: 1, page_size: 1000 })
    expect(csv).toContain('client-v1')
    expect(csv).toContain('0.50000000')
    expect(csv).not.toMatch(/private-name|345\.8|account_cost/)
  } finally {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
    w.unmount()
  }
})
