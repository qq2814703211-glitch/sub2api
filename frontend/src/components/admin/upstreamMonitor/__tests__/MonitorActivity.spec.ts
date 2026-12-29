import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import zh from '@/i18n/locales/zh/admin/upstreamMonitor'
import MonitorActivity from '../MonitorActivity.vue'

const api = vi.hoisted(() => ({ rateChanges: vi.fn(), news: vi.fn() }))
vi.mock('@/api/admin/upstreamMonitor', () => ({ monitor: api }))

const date = '2026-12-28T01:02:03Z'
const change = { id: 1, channel_id: 8, channel_name: 'North', model_name: 'Pro', changed_at: date }
const notice = { id: 3, channel_id: 8, channel_name: 'North', published_at: date }
const page = <T,>(items: T[], page = 1, pages = 1) => ({ items, page, pages })

function render() {
  return mount(MonitorActivity, {
    props: { version: 0 },
    global: {
      plugins: [createI18n({
        legacy: false,
        locale: 'zh',
        messages: { zh: { admin: zh, common: { loading: '加载中', expand: '展开', collapse: '收起' } } }
      })]
    }
  })
}

enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())
beforeEach(() => {
  api.rateChanges.mockReset().mockResolvedValue(page([]))
  api.news.mockReset().mockResolvedValue(page([]))
})

it('expands only the announcement whose preview is clipped', async () => {
  // jsdom has no layout engine, so represent a three-line preview at 60px.
  vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(60)
  vi.spyOn(HTMLElement.prototype, 'scrollHeight', 'get').mockImplementation(function (this: HTMLElement) {
    return this.textContent?.startsWith('Long text') ? 180 : 60
  })
  api.news.mockResolvedValue(page([
    { ...notice, content: 'Long text' },
    { ...notice, id: 4, published_at: undefined, first_seen_at: date, content: 'Short text' }
  ]))
  const wrapper = render()
  await flushPromises()
  const [long, short] = wrapper.findAll('[data-announcement-card]')
  const toggle = long.get('[data-announcement-expand]')
  expect(short.find('[data-announcement-expand]').exists()).toBe(false)
  expect(short.get('time').attributes('datetime')).toBe(date)
  expect(toggle.attributes('aria-expanded')).toBe('false')
  expect(long.get('p').classes()).toContain('line-clamp-3')
  await toggle.trigger('click')
  expect(toggle.attributes('aria-expanded')).toBe('true')
  expect(long.get('p').classes()).not.toContain('line-clamp-3')
  await toggle.trigger('click')
  expect(long.get('p').classes()).toContain('line-clamp-3')
})

it('shows real group changes and renders two independent announcements as text', async () => {
  api.rateChanges.mockResolvedValue(page([
    { ...change, old_ratio: null, new_ratio: 0, old_completion_ratio: 0, new_completion_ratio: 0 },
    { ...change, id: 2, model_name: 'Output only', old_ratio: 1, new_ratio: 1, new_completion_ratio: 2 }
  ]))
  api.news.mockResolvedValue(page([
    { ...notice, title: 'Maintenance', content: '<strong>plain text</strong>' },
    { ...notice, id: 4, title: 'Billing', content: 'March invoice' }
  ]))
  const wrapper = render()
  expect(wrapper.get('[data-monitor-rates] [role=status]').text()).toBe('加载中')
  expect(wrapper.get('[data-monitor-news] [role=status]').text()).toBe('加载中')
  await flushPromises()

  const rates = wrapper.get('[data-monitor-rates]')
  expect(rates.findAll('[data-rate-change]')).toHaveLength(1)
  expect(rates.text()).toContain('暂无数据→0')
  expect(rates.text()).toContain('Pro')
  expect(rates.text()).toContain('North')
  expect(rates.get('time').attributes('datetime')).toBe(date)
  expect(rates.text()).not.toContain(zh.upstreamMonitor.completion)

  const cards = wrapper.findAll('[data-announcement-card]')
  expect(cards).toHaveLength(2)
  expect(cards[0].text()).toContain('<strong>plain text</strong>')
  expect(cards[0].find('strong').exists()).toBe(false)
  expect(cards[1].text()).toContain('March invoice')
})

it('retries only the failed page and ignores a stale response after a version change', async () => {
  let resolveStale!: (value: unknown) => void
  api.rateChanges
    .mockReturnValueOnce(new Promise((resolve) => { resolveStale = resolve }))
    .mockResolvedValueOnce(page([{ ...change, old_ratio: 0, new_ratio: 2 }], 1, 2))
    .mockRejectedValueOnce(new Error('请求失败'))
    .mockResolvedValueOnce(page([{ ...change, model_name: 'Second page', old_ratio: 3, new_ratio: 0 }], 2, 2))
  const wrapper = render()
  await wrapper.setProps({ version: 1 })
  await flushPromises()
  resolveStale(page([{ ...change, model_name: 'Stale result', old_ratio: 0, new_ratio: 3 }]))
  await flushPromises()
  const rates = wrapper.get('[data-monitor-rates]')
  expect(rates.text()).toContain('0→2')
  expect(rates.text()).not.toContain('Stale result')

  await rates.get('[data-activity-next]').trigger('click')
  await flushPromises()
  expect(rates.get('[role=alert]').text()).toBe('请求失败')
  expect(rates.text()).toContain('0→2')
  expect(wrapper.get('[data-monitor-news]').find('[role=alert]').exists()).toBe(false)
  await rates.get('[data-activity-retry]').trigger('click')
  await flushPromises()
  expect(api.news).toHaveBeenCalledTimes(2)
  expect(api.rateChanges).toHaveBeenLastCalledWith(2, 6)
  expect(rates.text()).toContain('3→0')
  expect(rates.text()).toContain('2 / 2')
})

it('returns to the first page without another request when history becomes empty', async () => {
  const empty = { ...page([], 2, 1), total: 0 }
  api.rateChanges.mockResolvedValueOnce(page([{ ...change, old_ratio: 0, new_ratio: 2 }], 1, 2))
    .mockResolvedValueOnce(page([{ ...change, old_ratio: 2, new_ratio: 3 }], 2, 2))
    .mockResolvedValueOnce(empty)
  const wrapper = render()
  await flushPromises()
  const rates = wrapper.get('[data-monitor-rates]')
  await rates.get('[data-activity-next]').trigger('click')
  await flushPromises()
  await wrapper.setProps({ version: 1 })
  await flushPromises()
  expect(api.rateChanges).toHaveBeenCalledTimes(3)
  expect(rates.text()).toContain(zh.upstreamMonitor.activityRatesEmpty)
  await wrapper.setProps({ version: 2 })
  await flushPromises()
  expect(api.rateChanges).toHaveBeenLastCalledWith(1, 6)
})
