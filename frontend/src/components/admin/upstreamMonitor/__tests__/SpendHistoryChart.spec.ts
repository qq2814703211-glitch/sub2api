import { mount } from '@vue/test-utils'
import type { Chart, ChartData, ChartEvent, ChartOptions, Plugin } from 'chart.js'
import { expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { BillingSeriesPoint, ProfitMetric } from '@/api/admin/upstreamMonitor'
import HelpTooltip from '@/components/common/HelpTooltip.vue'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import SpendHistoryChart from '../SpendHistoryChart.vue'

vi.mock('vue-chartjs', () => ({
  Bar: { name: 'Bar', props: ['data', 'options', 'plugins'], template: '<canvas />' }
}))

const days = ['2026-12-30', '2026-12-31', '2027-01-01', '2027-01-02', '2027-01-03', '2027-01-04']
function point(
  day: string, sale: string | null, cost: string | null, unattributed: string | null,
  flags: Partial<ProfitMetric> = {}, coverage: Partial<BillingSeriesPoint> = {}
): BillingSeriesPoint {
  return {
    day,
    total: { site_spend: sale, upstream_cost: cost, profit: null, ...flags },
    unattributed_spend: unattributed,
    observed_channels: cost === null ? 0 : 2,
    total_channels: 2,
    key_only_channels: 0,
    unresolved_spend: sale === null ? null : '0',
    partial_costs: cost === null,
    ...coverage
  }
}
function render(billingSeries: BillingSeriesPoint[], selectedDay = days[0]) {
  return mount(SpendHistoryChart, {
    props: { days, billingSeries, selectedDay },
    global: { plugins: [createI18n({ legacy: false, locale: 'en', messages: { en: { admin: en } } })] }
  })
}
const field = (key: string) => '[data-bill-chart-field="' + key + '"]'

it('shows verified sales in one stack and pending amounts on the same date', async () => {
  const wrapper = render([
    point(days[0], '10', '5', '2', { profit: '5' }),
    point(days[1], '4', '7', '2', { profit: '-3' }),
    point(days[2], '0', '4', '0', { profit: '-4' }),
    point(days[3], null, null, '1', {}, { unresolved_spend: '2' }),
    point(days[4], '0', '0', '0', { profit: '0' })
  ])
  const bar = wrapper.getComponent({ name: 'Bar' })
  const data = bar.props('data') as ChartData<'bar'>
  const options = bar.props('options') as ChartOptions<'bar'>
  expect(data.labels).toEqual(days)
  expect(Object.fromEntries(data.datasets.map(({ label, data }) => [label, data]))).toEqual({
    cost: [5, 4, 0, null, 0, null],
    profit: [5, null, null, null, null, null],
    unresolved: [null, null, null, 2, null, null],
    unattributed: [2, 2, null, 1, null, null],
    deficit: [null, -3, -4, null, null, null]
  })
  expect(Object.fromEntries(data.datasets.map(({ label, stack }) => [label, stack]))).toEqual({
    cost: 'confirmed', profit: 'confirmed', deficit: 'confirmed', unresolved: 'pending', unattributed: 'pending'
  })
  expect(options.scales).toMatchObject({ x: { stacked: true }, y: { beginAtZero: true, stacked: true } })
  const detail = wrapper.get('[data-bill-chart-detail]')
  expect(detail.get(field('profit')).text()).toBe('USD 5.00')

  await wrapper.setProps({ selectedDay: days[1] })
  expect(detail.get(field('sale')).text()).toBe('USD 4.00')
  expect(detail.get(field('cost')).text()).toBe('USD 7.00')
  expect(detail.get(field('profit')).text()).toBe('USD -3.00')
  expect(detail.get(field('unattributed')).text()).toBe('USD 2.00')
  expect(detail.get(field('deficit')).text()).toBe('USD -3.00')

  await wrapper.setProps({ selectedDay: days[3] })
  expect(detail.get(field('profit')).text()).toBe('No data')
  expect(detail.get(field('deficit')).text()).toBe('No data')
  await wrapper.setProps({ selectedDay: days[4] })
  expect(detail.get(field('profit')).text()).toBe('USD 0.00')
  await wrapper.setProps({ selectedDay: days[5] })
  expect(detail.get(field('sale')).text()).toBe('No data')
})

it('keeps exact amounts and marks estimates independently of partial coverage', async () => {
  const estimated = point(days[0], '2.000000000001', '2.000000000002', '0.000000000001', {
    cost_estimated: true, cost_source: 'api_key', profit: '-0.000000000001', partial: true
  }, { key_only_channels: 1, partial_costs: true })
  const wrapper = render([
    estimated,
    point(days[1], '9.50', '8.25', '0.50', { cost_source: 'account', profit: '1.25', partial: true }),
    point(days[2], null, '1', null, { reason: 'history_unavailable' })
  ])
  const detail = wrapper.get('[data-bill-chart-detail]')
  expect(detail.get(field('sale')).text()).toBe('USD 2.000000000001')
  expect(detail.get(field('cost')).text()).toBe('USD 2.000000000002*')
  expect(detail.get(field('cost')).get('button').attributes('data-profit-source')).toBe(en.upstreamMonitor.profit.estimatedKeyProbe)
  expect(detail.get(field('profit')).text()).toBe('USD -0.000000000001*')
  expect(detail.get(field('deficit')).text()).toBe('USD -0.000000000001*')
  expect(detail.text()).toContain(en.upstreamMonitor.billChartPartialCosts)
  expect(detail.text()).toContain('1 channels have verified key costs')

  await wrapper.setProps({ selectedDay: days[1] })
  expect(detail.get(field('profit')).text()).toBe('USD 1.25')
  expect(detail.get(field('profit')).find('sup').exists()).toBe(false)
  expect(detail.text()).not.toContain(en.upstreamMonitor.billChartPartialCosts)

  await wrapper.setProps({ selectedDay: days[2] })
  expect(detail.get(field('cost')).text()).toBe('USD 1.00')
  expect(detail.get(field('sale')).text()).toBe('No data')
  expect(detail.get(field('profit')).text()).toBe('No data')
  expect(detail.get(field('deficit')).text()).toBe('No data')
})

it('holds sales with missing channel costs out of the profit and cost segments', () => {
  const wrapper = render([
    point(days[0], '10', '12', '0', { partial: true, profit: '-2' }, { unresolved_spend: '100', partial_costs: true }),
    point(days[1], '10', '12', '3', { partial: true, profit: '-2' }, { unresolved_spend: '100', partial_costs: true })
  ])
  const data = wrapper.getComponent({ name: 'Bar' }).props('data') as ChartData<'bar'>
  expect(Object.fromEntries(data.datasets.map(({ label, data }) => [label, data.slice(0, 2)]))).toEqual({
    cost: [10, 10], profit: [null, null], unresolved: [100, 100], unattributed: [null, 3], deficit: [-2, -2]
  })
  const detail = wrapper.get('[data-bill-chart-detail]')
  expect(detail.get(field('sale')).text()).toBe('USD 10.00')
  expect(detail.get(field('cost')).text()).toBe('USD 12.00')
  expect(detail.get(field('profit')).text()).toBe('USD -2.00')
  expect(detail.get(field('unresolved')).text()).toBe('USD 100.00')
  expect(detail.get(field('deficit')).text()).toBe('USD -2.00')
  expect(detail.find('sup').exists()).toBe(false)
  expect(detail.text()).toContain(en.upstreamMonitor.billChartPartialCosts)
  expect(wrapper.get('ul').findAllComponents(HelpTooltip).map(tip => tip.props('content'))).toEqual([
    en.upstreamMonitor.billChartUnresolvedHint,
    en.upstreamMonitor.billChartUnattributedHint
  ])
})

it('keeps date and values fixed during hover and selects dates by click or keyboard', async () => {
  const wrapper = render([
    point(days[0], '12', '5', '2'),
    point(days[2], null, '0', null, { reason: 'history_unavailable' }),
    point(days[3], '0', '0', '0')
  ])
  const bar = wrapper.getComponent({ name: 'Bar' })
  const options = bar.props('options') as ChartOptions<'bar'>
  const [plugin] = bar.props('plugins') as Plugin<'bar'>[]
  const ctx = {
    save: vi.fn(), restore: vi.fn(), beginPath: vi.fn(), closePath: vi.fn(),
    moveTo: vi.fn(), lineTo: vi.fn(), fill: vi.fn(), arc: vi.fn(), stroke: vi.fn()
  }
  const chart = {
    ctx, chartArea: { top: 30, width: 100 },
    getDatasetMeta: () => ({ data: [] }),
    scales: { x: { getValueForPixel: () => 2, getPixelForValue: (index: number) => 10 * index }, y: { getPixelForValue: () => 100 } }
  } as unknown as Chart<'bar'>
  plugin.afterDatasetsDraw?.(chart, {}, {})
  expect(ctx.moveTo).toHaveBeenCalledWith(20, 33)
  expect(ctx.fill).toHaveBeenCalledTimes(1)
  expect(ctx.arc).toHaveBeenCalledTimes(1)
  expect(ctx.arc).toHaveBeenCalledWith(30, 100, 3, 0, Math.PI * 2)
  expect(wrapper.get('ul').text()).toContain('Cost recorded without sales data')

  expect(options.events).toEqual(['click'])
  expect(plugin.afterEvent).toBeUndefined()
  const plot = wrapper.get('[data-bill-chart-plot]')
  await bar.get('canvas').trigger('mousemove', { clientX: 25 })
  await bar.get('canvas').trigger('touchmove')
  await plot.trigger('mouseleave')
  const detail = wrapper.get('[data-bill-chart-detail]')
  expect(detail.get('time').text()).toBe(days[0])
  expect(detail.get(field('sale')).text()).toBe('USD 12.00')
  expect(detail.get(field('cost')).text()).toBe('USD 5.00')
  expect(wrapper.emitted('select')).toBeUndefined()

  options.onClick?.({ x: 25, type: 'click' } as ChartEvent, [], chart)
  expect(wrapper.emitted('select')).toEqual([[days[2]]])
  expect(detail.get('time').text()).toBe(days[0])
  await wrapper.setProps({ selectedDay: days[2] })
  expect(detail.get('time').text()).toBe(days[2])
  expect(detail.get(field('cost')).text()).toBe('USD 0.00')
  expect(detail.get(field('sale')).text()).toBe('No data')
  expect(detail.get(field('profit')).text()).toBe('No data')
  expect(detail.get(field('deficit')).text()).toBe('No data')
  expect(detail.text()).toContain('Cost recorded without sales data')
  await wrapper.setProps({ selectedDay: days[1] })
  await plot.trigger('keydown', { key: 'ArrowRight' })
  await plot.trigger('keydown', { key: 'End' })
  expect(wrapper.emitted('select')).toEqual([[days[2]], [days[2]], [days[5]]])
})

it('keeps details on the selected date beyond the plotted range and uses the range boundary on arrow keys', async () => {
  const wrapper = render([
    point(days[0], '10', '2', '1', {}, { unresolved_spend: undefined, partial_costs: true }),
    point(days[1], '8', '2', '1'),
    point(days[5], '123', '2', '1')
  ])
  expect(wrapper.find(field('unresolved')).exists()).toBe(false)
  const bar = wrapper.getComponent({ name: 'Bar' })
  const [plugin] = bar.props('plugins') as Plugin<'bar'>[]
  const ctx = { save: vi.fn(), restore: vi.fn(), fillRect: vi.fn(), beginPath: vi.fn(), moveTo: vi.fn(), lineTo: vi.fn(), stroke: vi.fn() }
  const chart = {
    ctx, chartArea: { top: 30, height: 100, width: 120 },
    scales: { x: { getPixelForValue: () => 30 }, y: { getPixelForValue: () => 100 } }
  } as unknown as Chart<'bar'>
  plugin.beforeDatasetsDraw?.(chart, {}, {})
  expect(ctx.fillRect).toHaveBeenCalledTimes(1)
  ctx.fillRect.mockClear()

  await wrapper.setProps({ days: days.slice(0, 2), selectedDay: days[5] })
  expect(wrapper.get('[data-bill-chart-detail] time').text()).toBe(days[5])
  expect(wrapper.get(field('sale')).text()).toBe('USD 123.00')
  expect(wrapper.get('[aria-live]').text()).toBe('Selected: ' + days[5])
  plugin.beforeDatasetsDraw?.(chart, {}, {})
  expect(ctx.fillRect).not.toHaveBeenCalled()
  const plot = wrapper.get('[data-bill-chart-plot]')
  await plot.trigger('keydown', { key: 'ArrowLeft' })

  await wrapper.setProps({ selectedDay: '2026-12-29' })
  expect(wrapper.get('[data-bill-chart-detail] time').text()).toBe('2026-12-29')
  expect(wrapper.get(field('sale')).text()).toBe('No data')
  await plot.trigger('keydown', { key: 'ArrowRight' })
  expect(wrapper.emitted('select')).toEqual([[days[1]], [days[0]]])
})

it('uses the preceding or following loaded day when the selected chart day has not loaded', async () => {
  const wrapper = render([point(days[0], '12', '5', '2')], days[1])
  await wrapper.setProps({ days: [days[0], days[2]] })
  const plot = wrapper.get('[data-bill-chart-plot]')
  await plot.trigger('keydown', { key: 'ArrowLeft' })
  await plot.trigger('keydown', { key: 'ArrowRight' })
  expect(wrapper.emitted('select')).toEqual([[days[0]], [days[2]]])

  await wrapper.setProps({ days: days.slice(0, 3), billingSeries: [point(days[1], '19', '5', '2')] })
  expect(wrapper.get('[data-bill-chart-detail] time').text()).toBe(days[1])
  expect(wrapper.get(field('sale')).text()).toBe('USD 19.00')
})

it('shows an empty state for missing bills and renders a range with only cost observations', async () => {
  const wrapper = render([point(days[0], null, null, null)])
  expect(wrapper.find('canvas').exists()).toBe(false)
  expect(wrapper.get('p').text()).toBe('No billing data for this date range.')
  expect(wrapper.get('[data-bill-chart-detail] time').text()).toBe(days[0])
  expect(wrapper.get(field('sale')).text()).toBe('No data')

  await wrapper.setProps({ billingSeries: [point(days[0], null, null, '2.25', {}, { unresolved_spend: '3.5' })] })
  expect(wrapper.find('canvas').exists()).toBe(true)
  expect(wrapper.get(field('profit')).text()).toBe('No data')

  await wrapper.setProps({ billingSeries: [point(days[0], null, '2.50', null)] })
  const data = wrapper.getComponent({ name: 'Bar' }).props('data') as ChartData<'bar'>
  expect(data.datasets.every(({ data }) => data.every((value) => value === null))).toBe(true)
  expect(wrapper.get(field('cost')).text()).toBe('USD 2.50')
  expect(wrapper.get(field('profit')).text()).toBe('No data')
})
