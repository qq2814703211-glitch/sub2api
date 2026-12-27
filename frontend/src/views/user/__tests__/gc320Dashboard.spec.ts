import { beforeAll, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { i18n, loadLocaleMessages } from '@/i18n'
import DashboardView from '../DashboardView.vue'
import router from '@/router'

vi.mock('vue-chartjs', () => ({ Line: { template: '<canvas />' }, Doughnut: { template: '<canvas />' } }))

const api = vi.hoisted(() => ({
  getDashboardStats: vi.fn(), getDashboardSnapshotV2: vi.fn(), query: vi.fn(),
  getByDateRange: vi.fn(), getDashboardTrend: vi.fn(), getDashboardModels: vi.fn(),
  quotas: vi.fn(), refreshUser: vi.fn()
}))
const auth = reactive({ user: { id: 7, balance: 123.45 }, isSimpleMode: false, refreshUser: api.refreshUser })
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))
vi.mock('@/api/usage', () => ({ usageAPI: api, default: api }))
vi.mock('@/api/user', () => ({ getMyPlatformQuotas: api.quotas, default: {} }))
vi.mock('@/composables/useBatchImageAccess', () => ({
  useBatchImageAccess: () => ({ canUseBatchImage: false, refreshBatchImageAccess: vi.fn() })
}))

const snapshot = (model: string, tokens = 200) => ({
  models: [{ model, total_tokens: tokens, requests: 2, actual_cost: 0.5, cost: 1 }],
  trend: [{ date: '2026-01-01', total_tokens: tokens, requests: 2, actual_cost: 0.5, cost: 1 }]
})

function render() {
  const history = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/:path(.*)', component: { template: '<div />' } }
  ] })
  return mount(DashboardView, { global: {
    plugins: [history, i18n],
    stubs: { AppLayout: { template: '<main><slot /></main>' }, Line: true, Doughnut: true }
  } })
}

beforeAll(async () => {
  await loadLocaleMessages('zh')
  i18n.global.locale.value = 'zh'
})
beforeEach(() => {
  vi.resetAllMocks()
  auth.user.id = 7
  auth.isSimpleMode = false
  api.getDashboardStats.mockResolvedValue({
    total_api_keys: 1,
    active_api_keys: 1,
    total_requests: 0,
    total_input_tokens: 0,
    total_output_tokens: 0,
    total_cache_creation_tokens: 0,
    total_cache_read_tokens: 0,
    total_tokens: 0,
    total_cost: 0,
    total_actual_cost: 0,
    today_requests: 77,
    today_input_tokens: 0,
    today_output_tokens: 0,
    today_cache_creation_tokens: 0,
    today_cache_read_tokens: 0,
    today_tokens: 0,
    today_cost: 0,
    today_actual_cost: 0,
    average_duration_ms: 0,
    rpm: 0,
    tpm: 0,
    by_platform: [],
  })
  api.getDashboardSnapshotV2.mockResolvedValue(snapshot('model-A'))
  api.getDashboardTrend.mockResolvedValue({ trend: [] })
  api.getDashboardModels.mockResolvedValue({ models: [] })
  api.query.mockResolvedValue({ items: [] })
  api.getByDateRange.mockResolvedValue({ items: [] })
  api.quotas.mockResolvedValue({ platform_quotas: [] })
})

it('DA01 resolves exactly one protected user dashboard separately from admin', () => {
  expect(router.getRoutes().filter(route => route.path === '/dashboard')).toHaveLength(1)
  expect(router.resolve('/dashboard')).toMatchObject({ name: 'Dashboard', meta: { requiresAuth: true, requiresAdmin: false } })
  expect(router.resolve('/admin/dashboard')).toMatchObject({ name: 'AdminDashboard', meta: { requiresAdmin: true } })
})

it('DA02 starts with skeleton, retries one failed snapshot without blanking current stats', async () => {
  api.getDashboardSnapshotV2.mockRejectedValueOnce(new Error('unavailable'))
  const page = render()
  expect(page.find('[data-testid="dashboard-skeleton"]').exists()).toBe(true)
  await flushPromises()
  expect(page.text()).toContain('77')
  await page.get('[role="alert"] button').trigger('click')
  await flushPromises()
  expect(page.find('[role="alert"]').exists()).toBe(false)
  expect(page.text()).toContain('model-A')
  expect(api.getDashboardStats).toHaveBeenCalledTimes(1)
  page.unmount()
})
it('DA02 ignores a late response after switching granularity, keeps data on refresh failure', async () => {
  let resolveOld!: (value: ReturnType<typeof snapshot>) => void
  api.getDashboardSnapshotV2.mockImplementationOnce(() => new Promise(resolve => { resolveOld = resolve }))
  const page = render()
  await flushPromises()
  await page.get('select').setValue('hour')
  await flushPromises()
  resolveOld(snapshot('old-model'))
  await flushPromises()
  expect(page.text()).not.toContain('old-model')
  expect(page.text()).toContain('model-A')
  expect(api.getDashboardSnapshotV2.mock.calls[1][0].granularity).toBe('hour')
  api.getDashboardSnapshotV2.mockRejectedValueOnce(new Error('offline'))
  await page.get('[role="group"] button.btn').trigger('click')
  await flushPromises()
  expect(page.find('[role="alert"]').exists()).toBe(true)
  expect(page.text()).toContain('model-A')
  page.unmount()
})

it('DA03 shows interval actuals separately, leaving balance to the header; drops prior account data', async () => {
  const page = render()
  await flushPromises()
  expect(page.text()).not.toContain('123.45')
  expect(page.text()).toContain('区间实扣')
  expect(page.text()).toContain('$0.5000')
  api.getDashboardStats.mockRejectedValueOnce(new Error('not available'))
  api.getDashboardSnapshotV2.mockResolvedValue({ trend: [], models: [] })
  auth.user.id = 8
  await flushPromises()
  expect(page.text()).not.toContain('model-A')
  expect(page.text()).not.toContain('77')
  expect(page.text()).not.toContain('$0.5000')
  page.unmount()
})
it('DA04 ranks by tokens, keeps zero-token requests, and links the exact snapshot window', async () => {
  api.getDashboardSnapshotV2.mockResolvedValue({
    ...snapshot('x'), models: [snapshot('slow', 10), snapshot('fast/v2', 30), snapshot('media', 0)].flatMap(s => s.models)
  })
  const page = render()
  await flushPromises()
  const links = page.findAll('a[href*="model="]')
  expect(links.map(link => link.text())).toEqual(['fast/v2', 'slow', 'media'])
  const query = new URL(links[0].attributes('href'), 'http://localhost').searchParams
  const { start_date, end_date } = api.getDashboardSnapshotV2.mock.calls[0][0]
  expect(Object.fromEntries(query)).toEqual({ start_date, end_date, granularity: 'day', model: 'fast/v2' })
  expect(page.text()).toContain('75%')
  await page.get('button[aria-pressed="false"]').trigger('click')
  expect(page.get('button[aria-pressed="true"]').text()).toBe('明细')
  page.unmount()
})
it('DA05 fetches only opened details, updates dates and cancels pending work on unmount', async () => {
  const page = render()
  await flushPromises()
  expect(api.query).not.toHaveBeenCalled()
  expect(api.quotas).not.toHaveBeenCalled()
  await page.get('[aria-controls="dashboard-platforms"]').trigger('click')
  expect(api.quotas).toHaveBeenCalledTimes(1)
  await page.get('[aria-controls="dashboard-recent"]').trigger('click')
  expect(api.query.mock.calls[0][0]).toMatchObject({ page_size: 5, sort_order: 'desc' })
  await page.get('.date-picker-trigger').trigger('click')
  await page.get('.date-picker-preset').trigger('click')
  await page.get('.date-picker-apply').trigger('click')
  await flushPromises()
  const { start_date, end_date } = api.getDashboardSnapshotV2.mock.calls[1][0]
  expect(start_date).toBe(end_date)
  expect(api.query.mock.calls[1][0]).toMatchObject({ start_date, end_date })
  page.unmount()
  expect(api.query.mock.calls[1][1].signal.aborted).toBe(true)
})

it('DA05 hides inaccessible actions and usage drill-down in simple mode', async () => {
  auth.isSimpleMode = true
  const page = render()
  await flushPromises()
  expect(page.text()).not.toContain('兑换码')
  expect(page.text()).not.toContain('最近使用')
  expect(page.find('a[href^="/usage"]').exists()).toBe(false)
  expect(page.find('a[href="/keys"]').exists()).toBe(true)
  expect(api.quotas).not.toHaveBeenCalled()
  page.unmount()
})
it('DA05 reports the recent failure locally, retries and links each record in the selected period', async () => {
  api.query.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce({ items: [{
    id: 1, model: 'model-A', created_at: '2026-01-01T00:00:00Z', actual_cost: 0.5, total_cost: 1,
    input_tokens: 100, output_tokens: 20, cache_creation_tokens: 5, cache_read_tokens: 3
  }] })
  const page = render()
  await page.get('[aria-controls="dashboard-recent"]').trigger('click')
  await flushPromises()
  await page.get('#dashboard-recent [role="alert"] button').trigger('click')
  await flushPromises()
  expect(page.get('#dashboard-recent a').text()).toContain('128 Token')
  expect(page.get('#dashboard-recent a').attributes('href')).toBe(page.get('table a').attributes('href'))
  expect(api.getDashboardSnapshotV2).toHaveBeenCalledTimes(1)
  page.unmount()
})
