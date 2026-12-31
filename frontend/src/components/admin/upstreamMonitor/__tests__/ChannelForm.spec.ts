import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import en from '@/i18n/locales/en/admin/upstreamMonitor'
import ChannelForm from '../ChannelForm.vue'

const monitor = vi.hoisted(() => ({ detail: vi.fn(), credential: vi.fn(), patch: vi.fn(), create: vi.fn() }))
vi.mock('@/api/admin/upstreamMonitor', () => ({ monitor, timezone: () => 'UTC' }))

const detail = {
  ID: 8, Revision: 3, Name: 'North', Type: 'sub2api', SiteURL: 'https://example.invalid',
  Currency: 'USD', Timezone: 'UTC', MonitorEnabled: true, RefreshIntervalSeconds: 75, Notes: '',
  RechargeMultiplier: '2', RechargeMultiplierMode: 'multiply'
}

enableAutoUnmount(afterEach)
beforeEach(() => {
  vi.resetAllMocks()
  monitor.detail.mockResolvedValue(detail)
  monitor.credential.mockResolvedValue({ credential_mode: '', state: 'missing', has_credential: false })
  monitor.patch.mockResolvedValue({ data: detail })
  monitor.create.mockResolvedValue({ data: detail })
})

function render(id?: number) {
  return mount(ChannelForm, {
    props: { show: true, id },
    global: {
      stubs: { BaseDialog: { template: '<div><slot /></div>' } },
      plugins: [createI18n({
        legacy: false, locale: 'en',
        messages: { en: { admin: en, common: { loading: 'Loading', cancel: 'Cancel', save: 'Save' } } }
      })]
    }
  })
}

it('defaults a channel with no credential row to password sign-in and allows saving other settings', async () => {
  const wrapper = render(8)
  await flushPromises()
  expect((wrapper.get('[data-credential-mode]').element as HTMLSelectElement).value).toBe('password')
  expect(wrapper.text()).toContain(en.upstreamMonitor.credentialMissing)
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(monitor.patch).toHaveBeenCalledTimes(1)
  const update = monitor.patch.mock.calls[0][2]
  expect(wrapper.text()).not.toMatch(/Top-up conversion rate|Conversion|Multiply by|Divide by/)
  expect(update).not.toHaveProperty('recharge_multiplier')
  expect(update).not.toHaveProperty('recharge_multiplier_mode')
  expect(update).not.toHaveProperty('credential')
  expect(update).not.toHaveProperty('refresh_interval_seconds')
})

it('validates channel interval limits and sends null only when removing an override', async () => {
  const wrapper = render(8)
  await flushPromises()
  const interval = wrapper.get('input[type=number]')
  await interval.setValue('2147483648')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(monitor.patch).not.toHaveBeenCalled()
  expect(wrapper.get('[role=alert]').text()).toContain('2147483647')
  await interval.setValue('')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(monitor.patch.mock.calls[0][2]).toMatchObject({ refresh_interval_seconds: null })
})

it('keeps the complete NewAPI ID as a string and rejects IDs larger than the server allows', async () => {
  const wrapper = render()
  await wrapper.get('form select').setValue('newapi')
  await wrapper.get('[data-credential-mode]').setValue('token')
  await wrapper.get('[data-credential]').setValue('fixture')
  await wrapper.get('[data-newapi-id]').setValue('9223372036854775808')
  await wrapper.get('form').trigger('submit')
  expect(wrapper.get('[role=alert]').text()).toBe(en.upstreamMonitor.validNewAPIId)
  expect(monitor.create).not.toHaveBeenCalled()
  await wrapper.get('[data-newapi-id]').setValue('9223372036854775807')
  await wrapper.get('form').trigger('submit')
  expect(JSON.parse(monitor.create.mock.calls[0][0].credential)).toEqual({
    access_token: 'fixture', user_id: '9223372036854775807'
  })
})
