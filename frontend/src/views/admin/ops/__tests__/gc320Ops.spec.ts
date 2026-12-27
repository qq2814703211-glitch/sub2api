import { flushPromises, mount, shallowMount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import OpsErrorTrendChart from '../components/OpsErrorTrendChart.vue'
import OpsErrorDetailsModal from '../components/OpsErrorDetailsModal.vue'
import OpsDashboardHeader from '../components/OpsDashboardHeader.vue'
import OpsDashboard from '../OpsDashboard.vue'
import { opsAPI } from '@/api/admin/ops'

vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { name: 'AppLayout', template: '<div><slot /></div>' } }))
vi.mock('vue-router', () => ({ useRoute: () => ({ query: { group_id: '1', platform: 'anthropic' } }), useRouter: () => ({}) }))
vi.mock('@/stores', () => ({
  useAppStore: () => ({}),
  useAdminSettingsStore: () => ({ opsMonitoringEnabled: true, opsRealtimeMonitoringEnabled: true, fetch: vi.fn() })
}))
vi.mock('@/api', () => ({ adminAPI: { groups: { getAll: async () => [] } } }))
vi.mock('@/api/admin/ops', () => ({ default: {}, opsAPI: {
  getRealtimeTrafficSummary: vi.fn(async () => ({ enabled: true, summary: null })),
  getDashboardSnapshotV2: async () => ({ overview: { start_time: '2026-12-20T13:00:00Z', end_time: '2026-12-20T13:03:00Z' } }),
  getAdvancedSettings: async () => ({ auto_refresh_enabled: false }),
  getMetricThresholds: vi.fn(), getLatencyHistogram: async () => null, getErrorDistribution: async () => null,
  listUpstreamErrors: vi.fn(async () => ({ items: [], total: 0 })),
  listRequestErrors: vi.fn(async () => ({ items: [], total: 0 }))
} }))

const chartStub = vi.hoisted(() => ({
  props: ['data', 'options'],
  template: '<div data-testid="chart"></div>'
}))

vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key })
}))
vi.mock('vue-chartjs', () => ({ Line: chartStub, Doughnut: chartStub, Bar: chartStub }))
vi.mock('@/features/universe/theme', () => ({ isDarkSurface: () => false }))
vi.mock('@/components/common/HelpTooltip.vue', () => ({ default: { template: '<span />' } }))
vi.mock('@/components/common/EmptyState.vue', () => ({ default: { template: '<div data-testid="empty" />' } }))

const points = [
  {
    bucket_start: '2026-12-24T10:00:00.000Z',
    error_count_total: 0,
    business_limited_count: 0,
    error_count_sla: 0,
    upstream_error_count_excl_429_529: 0,
    upstream_429_count: 0,
    upstream_529_count: 0
  },
  {
    bucket_start: '2026-12-24T10:01:00.000Z',
    error_count_total: 3,
    business_limited_count: 2,
    error_count_sla: 1,
    upstream_error_count_excl_429_529: 1,
    upstream_429_count: 0,
    upstream_529_count: 0
  }
]

describe('DD01 realtime traffic', () => {
  it('refreshes once per completed dashboard update without waiting for a zero countdown', async () => {
    const traffic = vi.mocked(opsAPI.getRealtimeTrafficSummary)
    traffic.mockClear()
    const wrapper = shallowMount(OpsDashboardHeader, {
      props: {
        platform: 'openai', groupId: 14, timeRange: '30m', queryMode: 'auto',
        loading: false, lastUpdated: null, autoRefreshEnabled: true, autoRefreshCountdown: 15
      }
    })
    await flushPromises()
    expect(traffic).toHaveBeenCalledTimes(1)
    expect(traffic).toHaveBeenCalledWith('1min', 'openai', 14)
    for (const cycle of [1, 2]) {
      await wrapper.setProps({ autoRefreshCountdown: 1 })
      await wrapper.setProps({ loading: true })
      expect(traffic).toHaveBeenCalledTimes(cycle)
      await wrapper.setProps({ loading: false, lastUpdated: new Date(cycle), autoRefreshCountdown: 15 })
      await flushPromises()
      expect(traffic).toHaveBeenCalledTimes(cycle + 1)
      expect(traffic).toHaveBeenLastCalledWith('1min', 'openai', 14)
    }
    await wrapper.setProps({ autoRefreshEnabled: false, autoRefreshCountdown: 0 })
    expect(traffic).toHaveBeenCalledTimes(3)
    await wrapper.get('button[title="common.refresh"]').trigger('click')
    expect(wrapper.emitted('refresh')).toHaveLength(1)
    await wrapper.setProps({ loading: true, platform: 'anthropic', groupId: 18 })
    await wrapper.setProps({ loading: false, lastUpdated: new Date(3) })
    await flushPromises()
    expect(traffic).toHaveBeenCalledTimes(4)
    expect(traffic).toHaveBeenLastCalledWith('1min', 'anthropic', 18)
    wrapper.unmount()
  })
})

describe('OpsErrorTrendChart SLA drill', () => {
  it('DD04 keeps SLA membership across pages and resets it on the ordinary request entry', async () => {
    const wrapper = shallowMount(OpsDashboard, {
      global: { stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        OpsErrorDetailsModal: false,
        BaseDialog: { props: ['title'], template: '<div>{{ title }}<slot /></div>' },
        OpsErrorLogTable: { name: 'OpsErrorLogTable', template: '<div />' }
      } }
    })
    await flushPromises()
    const chart = wrapper.getComponent(OpsErrorTrendChart)
    const list = wrapper.getComponent(OpsErrorDetailsModal)
    const start = '2026-12-20T13:01:00Z'
    const end = '2026-12-20T13:02:00Z'
    chart.vm.$emit('openBucket', start, end, 'request')
    await flushPromises()
    const scoped = { platform: 'anthropic', group_id: 1, start_time: start, end_time: end, request_scope: 'sla_terminal', view: 'errors' }
    expect(opsAPI.listRequestErrors).toHaveBeenLastCalledWith(expect.objectContaining({ ...scoped, page: 1 }))
    list.getComponent({ name: 'OpsErrorLogTable' }).vm.$emit('update:page', 2)
    await flushPromises()
    expect(opsAPI.listRequestErrors).toHaveBeenLastCalledWith(expect.objectContaining({ ...scoped, page: 2 }))
    list.vm.$emit('update:show', false)
    await flushPromises()
    chart.vm.$emit('openRequestErrors')
    await flushPromises()
    const ordinary = vi.mocked(opsAPI.listRequestErrors).mock.calls.at(-1)?.[0]
    expect(ordinary).toMatchObject({ page: 1, start_time: '2026-12-20T13:00:00Z' })
    expect(ordinary).not.toHaveProperty('request_scope')
    wrapper.unmount()
  })

  it('DD04 scopes only the upstream point and keeps that scope on page changes', async () => {
    const wrapper = shallowMount(OpsDashboard, {
      global: { stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        OpsErrorDetailsModal: false,
        BaseDialog: { props: ['title'], template: '<div>{{ title }}<slot /></div>' },
        OpsErrorLogTable: { name: 'OpsErrorLogTable', template: '<div />' }
      } }
    })
    await flushPromises()
    const chart = wrapper.getComponent(OpsErrorTrendChart)
    const list = wrapper.getComponent(OpsErrorDetailsModal)
    const start = '2026-12-20T13:01:00Z'
    const end = '2026-12-20T13:02:00Z'
    chart.vm.$emit('openBucket', start, end, 'upstream')
    await flushPromises()
    const scoped = { platform: 'anthropic', group_id: 1, start_time: start, end_time: end, upstream_scope: 'excl_rate_limit' }
    expect(opsAPI.listUpstreamErrors).toHaveBeenLastCalledWith(expect.objectContaining({ ...scoped, page: 1 }))
    expect(list.text()).toContain('admin.ops.errorDetails.upstreamErrorsExcl429529')
    list.getComponent({ name: 'OpsErrorLogTable' }).vm.$emit('update:page', 2)
    await flushPromises()
    expect(opsAPI.listUpstreamErrors).toHaveBeenLastCalledWith(expect.objectContaining({ ...scoped, page: 2 }))
    list.vm.$emit('update:show', false)
    await flushPromises()
    chart.vm.$emit('openUpstreamErrors')
    await flushPromises()
    const all = vi.mocked(opsAPI.listUpstreamErrors).mock.calls.at(-1)?.[0]
    expect(all).toMatchObject({ page: 1, start_time: '2026-12-20T13:00:00Z' })
    expect(all).not.toHaveProperty('upstream_scope')
    list.vm.$emit('update:show', false)
    await flushPromises()
    chart.vm.$emit('openBucket', start, end, 'business')
    await flushPromises()
    const business = vi.mocked(opsAPI.listRequestErrors).mock.calls.at(-1)?.[0]
    expect(business).toMatchObject({ view: 'excluded' })
    expect(business).not.toHaveProperty('upstream_scope')
    expect(business).not.toHaveProperty('request_scope')
    wrapper.unmount()
  })

  it('DD04 renders all-zero buckets as a chart line instead of an empty state', () => {
    const wrapper = mount(OpsErrorTrendChart, {
      props: {
        points: points.slice(0, 1),
        loading: false,
        timeRange: '1h',
        bucket: '1m',
        windowStart: '2026-12-24T10:00:00.000Z',
        windowEnd: '2026-12-24T10:02:00.000Z'
      },
      global: { stubs: { Line: chartStub } }
    })
    expect(wrapper.find('[data-testid="chart"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="empty"]').exists()).toBe(false)
  })

  it('DD04 maps a chart bucket click to the corresponding window and exposes error filters', async () => {
    const wrapper = mount(OpsErrorTrendChart, {
      props: {
        points,
        loading: false,
        timeRange: '1h',
        bucket: '1m',
        windowStart: '2026-12-24T10:00:00.000Z',
        windowEnd: '2026-12-24T10:02:00.000Z'
      },
      global: { stubs: { Line: chartStub } }
    })
    const options = (wrapper.vm as unknown as { options: { onClick: Function } }).options
    options.onClick({ native: new MouseEvent('click') }, [], { getElementsAtEventForMode: () => [{ index: 1, datasetIndex: 0 }] })
    expect(wrapper.emitted('openBucket')).toEqual([['2026-12-24T10:01:00.000Z', '2026-12-24T10:02:00.000Z', 'request']])
    await wrapper.get('button').trigger('click')
    expect(wrapper.emitted('openRequestErrors')).toBeTruthy()
  })

  it('DD04 uses natural bucket starts and clips an unaligned window at both edges', () => {
    const unalignedPoints = [
      '2026-12-24T10:00:00.000Z',
      '2026-12-24T10:01:00.000Z',
      '2026-12-24T10:02:00.000Z',
      '2026-12-24T10:03:00.000Z'
    ].map((bucket_start) => ({
      bucket_start,
      error_count_total: 1,
      business_limited_count: 0,
      error_count_sla: 1,
      upstream_error_count_excl_429_529: 1,
      upstream_429_count: 0,
      upstream_529_count: 0
    }))
    const wrapper = mount(OpsErrorTrendChart, {
      props: {
        points: unalignedPoints,
        loading: false,
        timeRange: 'custom',
        bucket: '1m',
        windowStart: '2026-12-24T10:00:30.000Z',
        windowEnd: '2026-12-24T10:03:30.000Z'
      },
      global: { stubs: { Line: chartStub } }
    })
    const options = (wrapper.vm as unknown as { options: { onClick: Function } }).options
    const chart = { getElementsAtEventForMode: () => [{ index: 1, datasetIndex: 0 }] }
    options.onClick({ native: new MouseEvent('click') }, [], chart)
    expect(wrapper.emitted('openBucket')?.at(-1)).toEqual([
      '2026-12-24T10:01:00.000Z',
      '2026-12-24T10:02:00.000Z',
      'request'
    ])
    chart.getElementsAtEventForMode = () => [{ index: 0, datasetIndex: 1 }]
    options.onClick({ native: new MouseEvent('click') }, [], chart)
    expect(wrapper.emitted('openBucket')?.at(-1)).toEqual([
      '2026-12-24T10:00:30.000Z',
      '2026-12-24T10:01:00.000Z',
      'upstream'
    ])
    chart.getElementsAtEventForMode = () => [{ index: 3, datasetIndex: 2 }]
    options.onClick({ native: new MouseEvent('click') }, [], chart)
    expect(wrapper.emitted('openBucket')?.at(-1)).toEqual([
      '2026-12-24T10:03:00.000Z',
      '2026-12-24T10:03:30.000Z',
      'business'
    ])
  })

  it('DD04 drills only the nearest visible point, ignoring tooltip peers, empty space and unknown datasets', () => {
    const wrapper = mount(OpsErrorTrendChart, {
      props: {
        points, loading: false, timeRange: '1h', bucket: '1m',
        windowStart: '2026-12-24T10:00:00.000Z', windowEnd: '2026-12-24T10:02:00.000Z'
      },
      global: { stubs: { Line: chartStub } }
    })
    const options = (wrapper.vm as unknown as { options: { onClick: Function } }).options
    const native = new MouseEvent('click')
    const peers = [0, 1, 2].map(datasetIndex => ({ index: 1, datasetIndex }))
    for (const datasetIndex of [1, 2, 0, 3, -1]) {
      const getElementsAtEventForMode = vi.fn(() => datasetIndex < 0 ? [] : [{ index: 1, datasetIndex }])
      options.onClick({ native }, peers, { getElementsAtEventForMode })
      expect(getElementsAtEventForMode).toHaveBeenCalledWith(native, 'nearest', { axis: 'xy', intersect: true }, false)
    }
    expect(wrapper.emitted('openBucket')?.map(args => args[2])).toEqual(['upstream', 'business', 'request'])
  })
})


describe('DD03 SLA', () => {
  it('DD03 distinguishes an empty window from a real outage and keeps the server denominator', async () => {
    const { formatSla } = await import('../utils/opsSla')
    expect(formatSla({ request_count_sla: 0, sla: 0 })).toBe('—')
    expect(formatSla({ request_count_sla: 1, sla: 0 })).toBe('0.000%')
    for (const business_limited_count of [2, 5]) {
      const sample = { sla: 0.9, request_count_sla: 10, business_limited_count, error_count_sla: 1 }
      expect(formatSla(sample)).toBe('90.000%')
    }
    expect(formatSla({ request_count_sla: 6, sla: 0.1667 })).toBe('16.670%')
  })
})
