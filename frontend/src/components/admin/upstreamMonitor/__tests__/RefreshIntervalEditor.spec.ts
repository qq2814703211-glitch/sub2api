import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import enCommon from '@/i18n/locales/en/common'
import zh from '@/i18n/locales/zh/admin/upstreamMonitor'
import zhCommon from '@/i18n/locales/zh/common'
import RefreshIntervalEditor from '../RefreshIntervalEditor.vue'

const put = vi.hoisted(() => vi.fn())
vi.mock('@/api/client', () => ({ apiClient: { put } }))

function render(seconds: number, locale = 'zh') {
  return mount(RefreshIntervalEditor, {
    attachTo: document.body,
    props: { seconds },
    global: {
      plugins: [createI18n({
        legacy: false,
        locale,
        messages: { en: { admin: en, ...enCommon }, zh: { admin: zh, ...zhCommon } }
      })]
    }
  })
}

enableAutoUnmount(afterEach)
beforeEach(() => {
  put.mockReset()
})

it('saves whole minutes as seconds and announces the result', async () => {
  put.mockResolvedValue({ data: { default_refresh_interval_seconds: 120 } })
  const wrapper = render(300)
  expect(wrapper.get('dd').text()).toContain('每 5 分钟')
  expect(wrapper.get('button').text()).toBe('修改')
  await wrapper.get('button').trigger('click')
  expect(wrapper.get('form').text()).toContain('此周期用于今日账单，以及未单独设置刷新周期的渠道。')
  const input = wrapper.get('input')
  expect(document.activeElement).toBe(input.element)
  expect(input.element.value).toBe('5')
  expect(wrapper.get('select').element.value).toBe('minutes')
  await input.setValue('2')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(put).toHaveBeenCalledTimes(1)
  expect(put).toHaveBeenCalledWith('/admin/upstream-monitor/refresh-interval', {
    default_refresh_interval_seconds: 120
  })
  expect(wrapper.emitted('saved')).toEqual([[120]])
  await wrapper.setProps({ seconds: 120 })
  expect(wrapper.find('form').exists()).toBe(false)
  expect(wrapper.get('dd').text()).toContain('每 2 分钟')
  expect(wrapper.get('[role="status"]').text()).toBe('默认刷新周期已保存。')
  expect(document.activeElement).toBe(wrapper.get('button').element)
})

it('rejects invalid and out-of-range values and accepts the largest allowed interval in seconds', async () => {
  put.mockResolvedValue({ data: { default_refresh_interval_seconds: 2_147_483_647 } })
  const wrapper = render(300)
  await wrapper.get('button').trigger('click')
  const input = wrapper.get('input')
  for (const invalid of ['0', '', '-1', '1.5', '1e3', '35791395']) {
    await input.setValue(invalid)
    await wrapper.get('form').trigger('submit')
    expect(input.attributes('aria-invalid')).toBe('true')
    expect(wrapper.get('[role="alert"]').text()).toContain('35791394')
  }
  await wrapper.get('select').setValue('seconds')
  await input.setValue('2147483648')
  await wrapper.get('form').trigger('submit')
  expect(wrapper.get('[role="alert"]').text()).toContain('2147483647')
  expect(put).not.toHaveBeenCalled()
  await input.setValue('2147483647')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(wrapper.emitted('saved')).toEqual([[2_147_483_647]])
})

it('preserves the seconds draft after a failed save and supports Escape', async () => {
  let rejectSave!: (reason: Error) => void
  put.mockReturnValue(new Promise((_, reject) => { rejectSave = reject }))
  const wrapper = render(75, 'en')
  expect(wrapper.get('dd').text()).toContain('Every 75 seconds')
  await wrapper.get('button').trigger('click')
  const input = wrapper.get('input')
  const form = wrapper.get('form')
  expect(wrapper.get('select').element.value).toBe('seconds')
  expect(input.element.value).toBe('75')
  await input.setValue('1')
  await form.trigger('submit')
  expect(form.attributes('aria-busy')).toBe('true')
  expect(wrapper.get('button[type="submit"]').text()).toBe('Saving...')
  await form.trigger('submit')
  await input.trigger('keydown', { key: 'Escape' })
  expect(put).toHaveBeenCalledTimes(1)
  expect(put).toHaveBeenCalledWith('/admin/upstream-monitor/refresh-interval', {
    default_refresh_interval_seconds: 1
  })
  rejectSave(new Error('Network unavailable'))
  await flushPromises()
  expect(wrapper.get('[role="alert"]').text()).toBe('Could not save the default refresh interval. Try again.')
  expect(input.element.value).toBe('1')
  expect(document.activeElement).toBe(input.element)
  expect(wrapper.emitted('saved')).toBeUndefined()
  await input.trigger('keydown', { key: 'Escape' })
  expect(wrapper.find('form').exists()).toBe(false)
  expect(document.activeElement).toBe(wrapper.get('button').element)
  await wrapper.get('button').trigger('click')
  expect(wrapper.get('input').element.value).toBe('75')
})
