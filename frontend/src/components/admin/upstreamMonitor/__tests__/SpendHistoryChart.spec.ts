import { mount } from '@vue/test-utils'
import type { Chart, ChartData, ChartEvent, ChartOptions } from 'chart.js'
import { expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { Overview } from '@/api/admin/upstreamMonitor'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import SpendHistoryChart from '../SpendHistoryChart.vue'

vi.mock('vue-chartjs', () => ({
  Bar: { name: 'Bar', props: ['data', 'options'], template: '<canvas />' }
}))

const days = ['2026-12-31', '2027-01-01', '2027-01-02']
const point = (day: string, currency: string, value: string | null): Overview['series'][number] => ({
  day, currency, amount: { value, currency, timezone: 'UTC' }
})
function render(series: Overview['series']) {
  return mount(SpendHistoryChart, {
    props: { days, series, selectedDay: days[1] },
    global: { plugins: [createI18n({ legacy: false, locale: 'en', messages: { en: { admin: en } } })] }
  })
}

it('uses separate zero-based plots and keeps missing values distinct from recorded zero', async () => {
  const wrapper = render([
    point(days[0], 'USD', '9.50'),
    point(days[1], 'USD', '0'),
    point(days[2], 'USD', null),
    point(days[0], 'CNY', '7.25000017'),
    point(days[0], '', '3')
  ])
  const plots = wrapper.findAllComponents({ name: 'Bar' })
  const data = plots.map((plot) => plot.props('data') as ChartData<'bar'>)
  expect(data.map(({ labels }) => labels)).toEqual([days, days, days])
  expect(data.map(({ datasets }) => datasets[0].data)).toEqual([[3, null, null], [7.25000017, null, null], [9.5, 0, null]])
  expect(wrapper.findAll('figcaption span').map((node) => node.text())).toEqual([
    'Daily spend (unknown currency)', '2027-01-01 · No data',
    'Daily spend (CNY)', '2027-01-01 · No data', 'Daily spend (USD)', '2027-01-01 · USD 0.00'
  ])

  const options = plots[2].props('options') as ChartOptions<'bar'>
  expect(options.scales?.y).toMatchObject({ beginAtZero: true })
  const chart = { scales: { x: { getValueForPixel: () => 0 } } } as unknown as Chart
  options.onClick?.({ x: 25 } as ChartEvent, [], chart)
  expect(wrapper.emitted('select')).toEqual([[days[0]]])
  await wrapper.setProps({ selectedDay: days[0] })
  expect(wrapper.findAll('figcaption')[1].text()).toContain('CNY 7.25000017')
})

it('shows an empty state when observations are unavailable', () => {
  const wrapper = render(days.map((day) => point(day, '', null)))
  expect(wrapper.find('canvas').exists()).toBe(false)
  expect(wrapper.text()).toBe('No spend data was collected in this date range.')
})
