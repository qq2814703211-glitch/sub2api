import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, expect, it, vi } from 'vitest'
import ProfileView from '@/views/user/ProfileView.vue'

const http = vi.hoisted(() => ({ get: vi.fn(), post: vi.fn(), put: vi.fn(), delete: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: http }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ user: { id: 11 }, refreshUser: async () => {} }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ fetchPublicSettings: async () => null }) }))
vi.mock('vue-i18n', async (load) => ({ ...await load<typeof import('vue-i18n')>(), useI18n: () => ({ t: (s: string) => s }) }))
const path = '/user/personal-api-key'
const active = { exists: true, key_prefix: 'masked', allow_api_key_write: false, last_used_at: '2026-01-01T08:00:00Z' }
beforeEach(() => {
  vi.resetAllMocks()
  http.get.mockImplementation(async (url: string) => ({ data: url === path ? { exists: false } : { enabled: false, method: 'password' } }))
})
async function open() {
  const wrapper = mount(ProfileView, { global: { stubs: {
    AppLayout: { template: '<div><slot /></div>' }, ProfileInfoCard: true, ProfilePasswordForm: true,
    ProfileTotpCard: true, ProfilePasskeyCard: true, RouterLink: true, Icon: true, teleport: true
  } } })
  await flushPromises()
  return wrapper
}
it('PB01 retries a failed status read without treating failure as an empty key', async () => {
  http.get.mockRejectedValueOnce(new Error()).mockResolvedValueOnce({ data: active })
  const w = await open()
  expect(w.find('[data-test="personal-api-key-load-error"]').exists()).toBe(true)
  await w.get('[data-test="personal-api-key-refresh"]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('masked')
  expect(w.get('time').attributes('datetime')).toBe(active.last_used_at)
  w.unmount()
})

it('PB02 confirms rotation with a fresh factor, cancels elevation, downgrades without credentials and revokes', async () => {
  http.get.mockResolvedValueOnce({ data: active })
  const w = await open()
  const click = async (name: string) => {
    if (name === 'confirm') await w.get('form').trigger('submit')
    else await w.get(`[data-test="personal-api-key-${name}"]`).trigger('click')
    await flushPromises()
  }
  expect(w.find('[data-test="personal-api-key-scope"]').exists()).toBe(true)
  await click('scope')
  await click('cancel')
  expect(http.put).not.toHaveBeenCalled()
  await click('scope')
  const writable = { ...active, allow_api_key_write: true }
  http.put.mockResolvedValueOnce({ data: writable }).mockResolvedValueOnce({ data: active })
  await w.get('input[type=password]').setValue('test input')
  await click('confirm')
  expect(http.put).toHaveBeenCalledWith(path, { allow_api_key_write: true, verification: { password: 'test input' } })
  await click('regenerate')
  expect((w.get('input[type=password]').element as HTMLInputElement).value).toBe('')
  await w.get('input[type=password]').setValue('another input')
  http.post.mockResolvedValueOnce({ data: { status: writable, key: 'one-time' } })
  await click('confirm')
  expect(http.post).toHaveBeenCalledWith(path, { allow_api_key_write: true, verification: { password: 'another input' } })
  await click('close')
  await click('scope')
  await click('confirm')
  expect(http.put).toHaveBeenLastCalledWith(path, { allow_api_key_write: false })
  await click('delete')
  http.delete.mockResolvedValueOnce({ data: { deleted: true } })
  await click('confirm')
  expect(http.delete).toHaveBeenCalledWith(path)
  expect(w.text()).toContain('usagePanel.revoked')
  w.unmount()
})
it('PB03 reveals a default read-only key once and never puts it in the example or browser storage', async () => {
  const w = await open()
  expect(w.find('pre').exists()).toBe(true)
  await w.get('[data-test="personal-api-key-create"]').trigger('click')
  await flushPromises()
  http.post.mockResolvedValueOnce({ data: { status: active, key: 'ephemeral-result' } })
  await w.get('input[type=password]').setValue('test input')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(http.post.mock.calls[0][1].allow_api_key_write).toBe(false)
  expect(w.text()).toContain('ephemeral-result')
  expect(w.get('pre').text()).toContain('/api/v1/user/profile')
  expect(w.get('pre').text()).not.toContain('ephemeral-result')
  await w.get('[data-test="personal-api-key-close"]').trigger('click')
  expect(w.text() + JSON.stringify(localStorage) + JSON.stringify(sessionStorage)).not.toContain('ephemeral-result')
  w.unmount()
})

it('PB02 discards verification input on dismissal and allows only a new factor after reopening', async () => {
  const w = await open()
  await w.get('[data-test="personal-api-key-create"]').trigger('click')
  await flushPromises()
  await w.get('input[type=password]').setValue('old input')
  window.dispatchEvent(new Event('pagehide'))
  await flushPromises()
  expect(w.find('input[type=password]').exists()).toBe(false)
  http.get.mockResolvedValueOnce({ data: { enabled: true } })
  await w.get('[data-test="personal-api-key-create"]').trigger('click')
  await flushPromises()
  expect(w.get('input[autocomplete=one-time-code]').attributes('maxlength')).toBe('6')
  expect(http.post).not.toHaveBeenCalled()
  w.unmount()
})
