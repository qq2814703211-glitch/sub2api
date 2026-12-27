import { afterEach, expect, it } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import type { ChannelGroup } from '@/api/admin/upstreamMonitor'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import ChannelGroups from '../ChannelGroups.vue'

enableAutoUnmount(afterEach)

const first: ChannelGroup = {
  group_id: 1, channel_id: 7, name: 'Standard', stable_key: 'rid:1',
  status: 'active', pinned: false, revision: 1, effective_base_ratio: '0'
}

function render(groups?: ChannelGroup[]) {
  return mount(ChannelGroups, {
    props: { groups, channelName: 'Upstream A' },
    global: { plugins: [createI18n({ legacy: false, locale: 'en', messages: { en: { admin: en } } })] }
  })
}

it('shows every group inline with pinned groups first and preserves a zero multiplier', async () => {
  const groups: ChannelGroup[] = [
    first,
    { ...first, group_id: 2, name: 'Needs review', status: 'needs_review', effective_base_ratio: undefined },
    { ...first, group_id: 3, name: 'Preferred', status: 'missing', pinned: true, effective_base_ratio: '0.25' },
    { ...first, group_id: 4, name: 'Other', effective_base_ratio: '1.75' }
  ]
  const wrapper = render(groups)
  const list = wrapper.get('[data-group-list]')
  expect(list.attributes('tabindex')).toBe('0')
  expect(list.findAll('[data-group-id]').map((row) => row.attributes('data-group-id'))).toEqual(['3', '1', '2', '4'])
  const pinned = list.get('[data-group-id="3"]').text()
  expect(pinned).toContain('Group missing · Pinned')
  expect(pinned).toContain('0.25×')
  expect(list.get('[data-group-id="1"]').text()).toContain('0×')
  expect(list.get('[data-group-id="2"]').text()).toContain('Rate unavailable')

  await wrapper.setProps({ groups: [{ ...first, effective_base_ratio: '1.125' }] })
  expect(wrapper.findAll('[data-group-id]')).toHaveLength(1)
  expect(wrapper.get('[data-group-id="1"]').text()).toContain('1.125×')
  expect(wrapper.get('[data-group-list]').attributes('tabindex')).toBeUndefined()
  await wrapper.get('[data-manage-groups]').trigger('click')
  expect(wrapper.emitted('manage')).toHaveLength(1)
})

it('distinguishes absent summary data from a channel without synced groups', async () => {
  const wrapper = render()
  expect(wrapper.text()).toContain('No data')
  await wrapper.setProps({ groups: [] })
  expect(wrapper.text()).toContain('No groups yet')
  expect(wrapper.find('[data-group-list]').exists()).toBe(false)
})
