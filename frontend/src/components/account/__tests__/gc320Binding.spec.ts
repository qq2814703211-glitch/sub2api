import { beforeEach, expect, it, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { ref } from 'vue'
import type { Account } from '@/types'
import EditAccountModal from '../EditAccountModal.vue'
import UpstreamBillingRateCell from '../UpstreamBillingRateCell.vue'
const { update, get, put } = vi.hoisted(() => ({ update: vi.fn(), get: vi.fn(), put: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: { get, put } }))
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError: vi.fn(), showSuccess: vi.fn() })
}))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ isSimpleMode: true }) }))
vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: { update },
    settings: {
      getSettings: async () => ({}),
      getWebSearchEmulationConfig: async () => ({ enabled: false })
    },
    tlsFingerprintProfiles: { list: async () => [] }
  }
}))
vi.mock('vue-i18n', async () => ({
  ...(await vi.importActual<typeof import('vue-i18n')>('vue-i18n')),
  useI18n: () => ({ t: (k: string) => k, locale: ref('zh') })
}))
const binding = {
  binding_id: 1,
  channel_id: 2,
  group_id: 4,
  group_name: 'Gold',
  group_status: 'active',
  anomaly: 'group_not_pinned',
  rate_applied: 0.25,
  restore_rate_multiplier: 1.45,
  last_success_at: '2026-12-03T12:14:19Z',
  remote_key_id: null,
  remote_key_masked: ''
}
const account = {
  id: 1,
  name: 'Edge',
  platform: 'openai',
  type: 'apikey',
  status: 'active',
  proxy_id: null,
  credentials: { api_key: 'unit-only', base_url: 'https://example.invalid' },
  extra: {},
  group_ids: [],
  concurrency: 1,
  priority: 1,
  rate_multiplier: 0.25,
  upstream_monitor_binding: binding
} as unknown as Account
function edit() {
  return mount(EditAccountModal, {
    props: { show: true, account, groups: [], proxies: [] },
    global: {
      stubs: {
        BaseDialog: { template: '<div><slot/></div>' },
        Select: true,
        Icon: true,
        ProxySelector: true,
        GroupSelector: true,
        ModelWhitelistSelector: true
      }
    }
  })
}
const rule = {
  id: 1,
  revision: 7,
  name: 'Balance',
  enabled: true,
  mode: 'all',
  groups: [],
  thresholds: {},
  channel_ids: [],
  events: ['balance_low'],
  recipient_count: 1,
  recipients_masked: ['a***b@example.invalid']
}
const mail = {
  shared_recipients_masked: ['s***e@example.invalid'],
  supported_events: ['balance_low', 'announcement'],
  rules: [rule, { ...rule, id: 2 }],
  delivery_status: { undelivered: 0, pending: 0, dead: 2, sent: 1, last_error: '' }
}
beforeEach(() => {
  vi.resetAllMocks()
  update.mockResolvedValue(account)
  put.mockResolvedValue({ data: mail })
  get.mockImplementation(async (p: string) => ({
    data: p.endsWith('email')
      ? mail
      : {
          items: p.endsWith('pinned-groups')
            ? [2, 3].map((i) => ({
                group_id: i + 10,
                name: 'Green',
                channel_id: i,
                channel_name: 'Site ' + i,
                status: 'active',
                effective_base_ratio: '0.6',
                revision: 5
              }))
            : p.endsWith('/remote-keys')
              ? [
                  { id: 62, channel_id: 3, name: 'Shared', masked_ref: '***11', status: 'active' },
                  { id: 61, channel_id: 3, name: 'Retired', masked_ref: '***12', status: 'removed' }
                ]
              : []
        }
  }))
})
it('P01 按渠道区分同名组，确认远端引用和版本', async () => {
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await w.get('[data-group]').setValue('13')
  await flushPromises()
  expect(w.get('[data-key-ref]').text()).toContain('***11')
  expect(w.get('[data-key-ref]').text()).not.toContain('Retired')
  await w.get('[data-key-ref]').setValue('local:62')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(update.mock.calls[0][1].upstream_monitor_binding).toEqual({
    group_id: 13,
    revision: 5,
    remote_key_ref: 'local:62'
  })
  expect(update.mock.calls[0][1]).not.toHaveProperty('rate_multiplier')
  w.unmount()
})
it('P02 保持时省略绑定和手动倍率', async () => {
  const w = edit()
  await w.get('form').trigger('submit')
  await flushPromises()
  const payload = update.mock.calls[0][1]
  expect(payload).not.toHaveProperty('upstream_monitor_binding')
  expect(payload).not.toHaveProperty('rate_multiplier')
  w.unmount()
})
it('loads keys only for an eligible group and keeps the selected key across a reload', async () => {
  const w = edit()
  const keyReads = () => get.mock.calls.filter(([path]) => path.endsWith('/remote-keys'))
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  expect(keyReads()).toHaveLength(0)

  await w.get('[data-group]').setValue('13')
  await flushPromises()
  expect(keyReads()).toHaveLength(1)
  await w.get('[data-key-ref]').setValue('local:62')
  const reload = w.findAll('button').find((button) => button.text().endsWith('.reload'))!
  await reload.trigger('click')
  await flushPromises()
  expect(keyReads()).toHaveLength(2)
  expect((w.get('[data-key-ref]').element as HTMLSelectElement).value).toBe('local:62')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(update.mock.calls[0][1].upstream_monitor_binding.remote_key_ref).toBe('local:62')
  w.unmount()
})
it('P02 显式解绑传 null', async () => {
  const w = edit()
  await w.get('[data-binding-mode]').setValue('unlink')
  expect(w.text()).toContain('1.45×')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(update.mock.calls[0][1].upstream_monitor_binding).toBeNull()
  w.unmount()
})
it('P03 非 API Key 账号保留最后倍率和绑定异常', () => {
  const w = mount(UpstreamBillingRateCell, {
    props: { account: { ...account, type: 'oauth' }, now: Date.now() }
  })
  expect(w.text()).toContain('Gold')
  expect(w.text()).toContain('2026')
  expect(w.text()).toContain('0.25')
  expect(w.text()).toContain('anomaly')
  w.unmount()
})
const pages = import.meta.glob('../../../views/admin/settings/*.vue')
it('P04 显示已删除渠道并保留原有规则范围', async () => {
  const load = pages['../../../views/admin/settings/UpstreamMonitorEmail.vue']
  get.mockResolvedValueOnce({ data: { ...mail, rules: [{ ...rule, channel_ids: [171] }] } })
  const w = mount(((await load()) as { default: import('vue').Component }).default)
  await flushPromises()
  expect(w.get('[data-missing-channel]').text()).toContain('171')
  expect(w.get('[data-missing-channel] input').attributes('disabled')).toBeDefined()
  expect(w.text()).not.toContain('allChannels')
  w.unmount()
})
it('P04 单改规则保留其它规则和收件人，不回写掩码', async () => {
  const load = pages['../../../views/admin/settings/UpstreamMonitorEmail.vue']
  expect(load).toBeDefined()
  const w = mount(((await load()) as { default: import('vue').Component }).default)
  await flushPromises()
  expect(w.text()).toContain('dead')
  expect(w.text()).not.toContain('pending')
  await w.get('[data-rule-enabled]').setValue(false)
  await w.get('[data-save-mail]').trigger('click')
  await flushPromises()
  const payload = put.mock.calls[0][1]
  expect(payload.rules).toHaveLength(2)
  expect(payload.rules[0]).toMatchObject({ enabled: false, revision: 7 })
  expect(payload.rules[1].enabled).toBe(true)
  expect(JSON.stringify(payload)).not.toContain('***')
  expect(payload).not.toHaveProperty('shared_recipients')
  expect(payload.rules[0]).not.toHaveProperty('recipients')
  w.unmount()
})
it('P01 预览写回精度，拒绝四舍五入后为零的组', async () => {
  const g = { channel_id: 3, channel_name: 'West', revision: 1, status: 'active' }
  get.mockResolvedValueOnce({
    data: {
      items: [
        { ...g, group_id: 10, name: 'Tiny', effective_base_ratio: '0.00001' },
        { ...g, group_id: 11, name: 'Valid', effective_base_ratio: '0.55678' }
      ]
    }
  })
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  expect(w.get('[data-group]').text()).not.toContain('Tiny')
  await w.get('[data-group]').setValue('11')
  expect(w.text()).toContain('0.5568×')
  w.unmount()
})
it('P04 保存整份规则前发现新增规则，保留草稿并停止覆盖', async () => {
  const load = pages['../../../views/admin/settings/UpstreamMonitorEmail.vue']
  expect(load).toBeDefined()
  const w = mount(((await load()) as { default: import('vue').Component }).default)
  await flushPromises()
  await w.get('[data-rule-enabled]').setValue(false)
  get.mockResolvedValueOnce({ data: { ...mail, rules: [...mail.rules, { ...rule, id: 3 }] } })
  await w.get('[data-save-mail]').trigger('click')
  await flushPromises()
  expect(put).not.toHaveBeenCalled()
  expect(w.get('[role=alert]').text()).toContain('conflict')
  expect((w.get('[data-rule-enabled]').element as HTMLInputElement).checked).toBe(false)
  w.unmount()
})
