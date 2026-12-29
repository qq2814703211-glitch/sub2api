import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { Detail } from '@/api/admin/upstreamMonitor'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import ChannelActivity from '../ChannelActivity.vue'

const api = vi.hoisted(() => ({ get: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: api }))

enableAutoUnmount(afterEach)
beforeEach(() => api.get.mockReset())

function render() {
  return mount(ChannelActivity, {
    props: {
      detail: { ID: 8, Type: 'sub2api', SubscriptionEnabled: true, Name: 'North' } as Detail
    },
    global: {
      stubs: { ConfirmDialog: true },
      plugins: [createI18n({
        legacy: false,
        locale: 'en',
        messages: { en: { admin: en, common: { loading: 'Loading' } } }
      })]
    }
  })
}

const reply = (items: unknown[], page: number, pages: number, total: number, upstream_state?: string) =>
  ({ data: { items, page, pages, total, upstream_state } })
const rate = { id: 1, model_name: 'Gold', old_ratio: 1, new_ratio: 2 }
const notice = { id: 1, title: 'First notice', content: 'Maintenance' }

it('joins an in-flight activity read and requests the group-only history page', async () => {
  let resolve!: (value: unknown) => void
  api.get.mockReturnValueOnce(new Promise((done) => { resolve = done }))
  const wrapper = render()
  const changes = wrapper.get('[data-changes]')
  await changes.trigger('click')
  await changes.trigger('click')
  expect(api.get).toHaveBeenCalledTimes(1)
  expect(api.get).toHaveBeenCalledWith('/admin/upstream-monitor/channels/8/rate-changes', {
    params: { page: '1', group_only: '1', timezone: expect.any(String) }
  })
  resolve(reply([rate], 1, 2, 22))
  await flushPromises()
  expect(wrapper.get('[data-rate-change]').text()).toContain('Gold')
  expect(wrapper.text()).toContain('1 / 2')
})

it('preserves the last successful page and retries the failed page', async () => {
  api.get.mockResolvedValueOnce(reply([rate], 1, 2, 22))
    .mockRejectedValueOnce(new Error('Service busy'))
    .mockResolvedValueOnce(reply([{ ...rate, model_name: 'Silver' }], 2, 2, 22))
  const wrapper = render()
  await wrapper.get('[data-changes]').trigger('click')
  await flushPromises()
  await wrapper.get('[data-channel-activity-next]').trigger('click')
  await flushPromises()
  expect(wrapper.get('[role=alert]').text()).toBe('Service busy')
  expect(wrapper.get('[data-rate-change]').text()).toContain('Gold')
  expect(wrapper.text()).toContain('1 / 2')
  await wrapper.findAll('button').find((button) => button.text() === 'Retry')!.trigger('click')
  await flushPromises()
  expect(api.get.mock.calls.map(([, options]) => options.params.page)).toEqual(['1', '2', '2'])
  expect(wrapper.get('[data-rate-change]').text()).toContain('Silver')
  expect(wrapper.text()).toContain('2 / 2')
})

it('reads stored announcements when paging back or when the last page disappears', async () => {
  api.get.mockResolvedValueOnce(reply([notice], 1, 2, 22, 'unavailable'))
    .mockResolvedValueOnce(reply([{ ...notice, title: 'Earlier notice' }], 2, 2, 22))
    .mockResolvedValueOnce(reply([notice], 1, 2, 22))
    .mockResolvedValueOnce(reply([], 2, 1, 5))
    .mockResolvedValueOnce(reply([notice], 1, 1, 5))
  const wrapper = render()
  await wrapper.get('[data-announcements]').trigger('click')
  await flushPromises()
  await wrapper.get('[data-channel-activity-next]').trigger('click')
  await flushPromises()
  expect(wrapper.text()).toContain('Showing saved announcements')
  await wrapper.get('[data-channel-activity-previous]').trigger('click')
  await flushPromises()
  await wrapper.get('[data-channel-activity-next]').trigger('click')
  await flushPromises()
  expect(api.get.mock.calls.map(([, options]) => [options.params.page, options.params.live])).toEqual([
    ['1', '1'], ['2', '0'], ['1', '0'], ['2', '0'], ['1', '0']
  ])
  expect(wrapper.text()).toContain('First notice')
  expect(wrapper.find('[data-channel-activity-next]').exists()).toBe(false)
})
