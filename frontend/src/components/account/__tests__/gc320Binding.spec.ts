import { beforeEach, expect, it, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { ref } from 'vue'
import type { Account } from '@/types'
import type { BindingOptions } from '@/api/admin/upstreamMonitor'
import EditAccountModal from '../EditAccountModal.vue'
import UpstreamBillingRateCell from '../UpstreamBillingRateCell.vue'
const { update, get, post, put, showError } = vi.hoisted(() => ({
  update: vi.fn(), get: vi.fn(), post: vi.fn(), put: vi.fn(), showError: vi.fn()
}))
vi.mock('@/api/client', () => ({ apiClient: { get, post, put } }))
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError, showSuccess: vi.fn() })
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
function edit(editedAccount = account) {
  return mount(EditAccountModal, {
    props: { show: true, account: editedAccount, groups: [], proxies: [] },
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
const channels = [2, 3].map((id) => ({ id, name: 'Site ' + id }))
const options: BindingOptions = {
  channel_id: 3,
  channel_revision: 8,
  keys: [
    { id: 62, channel_id: 3, name: 'Production', masked_ref: '***11', status: 'active', group_id: 13 },
    { id: 61, channel_id: 3, name: 'Retired', masked_ref: '***12', status: 'removed' },
    { id: 63, channel_id: 3, name: 'Automatic', masked_ref: '***13', status: 'active', group_key: 'name:auto' },
    { id: 64, channel_id: 3, name: 'Unknown', masked_ref: '***14', status: 'active' },
    { id: 65, channel_id: 3, name: 'Missing group', masked_ref: '***15', status: 'active', group_key: 'rid:91' },
    { id: 72, channel_id: 2, name: 'Other site', masked_ref: '***99', status: 'active', group_id: 13 }
  ],
  groups: [
    { group_id: 13, name: 'Green', status: 'active', effective_base_ratio: '0.6', account_rate_multiplier: 0.06, revision: 5, pinned: false },
    { group_id: 14, name: 'Gold', status: 'active', effective_base_ratio: '0.8', account_rate_multiplier: 0.08, revision: 6, pinned: true }
  ],
  cached: false
}
const root = '/admin/upstream-monitor'

beforeEach(() => {
  vi.resetAllMocks()
  update.mockResolvedValue(account)
  put.mockResolvedValue({ data: mail })
  get.mockImplementation(async (path: string) => ({
    data: path.endsWith('email') ? mail : { items: channels }
  }))
  post.mockImplementation(async (path: string) => ({
    data: path === root + '/channels/3/binding-options'
      ? options
      : { ...options, channel_id: 2, keys: options.keys.filter((key) => key.channel_id === 2) }
  }))
})

it('P01 选账号立即读取 Key，固定归属直接使用未置顶分组和折算倍率', async () => {
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  expect(get.mock.calls).toContainEqual([root + '/binding-channels'])
  expect(post).not.toHaveBeenCalled()
  await w.get('[data-channel]').setValue('3')
  expect(post.mock.calls).toEqual([[root + '/channels/3/binding-options']])
  await flushPromises()
  const keyPicker = w.get('[data-key-ref]')
  expect(keyPicker.text()).toContain('Production · ***11 · #62 / Green · #13')
  expect(keyPicker.text()).not.toContain('Retired')
  expect(keyPicker.text()).not.toContain('Other site')
  await keyPicker.setValue('local:62')
  expect(w.get('[data-binding-fixed-group]').text()).toContain('Green')
  expect(w.find('[data-group]').exists()).toBe(false)
  expect(w.get('[data-binding-preview-rate]').text()).toContain('0.06×')
  expect(w.text()).toContain('admin.upstreamMonitor.upstreamGroupRate · 0.6×')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(update.mock.calls[0][1].upstream_monitor_binding).toEqual({
    group_id: 13,
    revision: 5,
    channel_revision: 8,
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
  expect(get).not.toHaveBeenCalled()
  expect(post).not.toHaveBeenCalled()
  expect(payload).not.toHaveProperty('upstream_monitor_binding')
  expect(payload).not.toHaveProperty('rate_multiplier')
  w.unmount()
})
it('P01 动态和未知归属需要确认，切换 Key 后不能沿用已选择的分组', async () => {
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  await w.get('form').trigger('submit')
  expect(update).not.toHaveBeenCalled()
  await w.get('[data-key-ref]').setValue('local:63')
  expect(w.get('[data-group]').findAll('option').map((option) => option.text())).toEqual([
    'admin.upstreamMonitor.choose', 'Gold · #14', 'Green · #13'
  ])
  await w.get('[data-group]').setValue('14')
  await w.get('[data-key-ref]').setValue('local:64')
  expect(w.find('[data-binding-preview-rate]').exists()).toBe(false)
  await w.get('form').trigger('submit')
  expect(update).not.toHaveBeenCalled()
  expect(showError).toHaveBeenLastCalledWith('admin.upstreamMonitor.bindingIncomplete')
  await w.get('[data-group]').setValue('13')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(update.mock.calls[0][1].upstream_monitor_binding).toEqual({
    group_id: 13, revision: 5, channel_revision: 8, remote_key_ref: 'local:64'
  })
  w.unmount()
})

it('P01 固定归属缺失时提示同步，无法提交或手选别组', async () => {
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  await w.get('[data-key-ref]').setValue('local:65')
  expect(w.text()).toContain('admin.upstreamMonitor.bindingGroupMissing')
  expect(w.text()).toContain('rid:91')
  expect(w.find('[data-group]').exists()).toBe(false)
  await w.get('form').trigger('submit')
  expect(update).not.toHaveBeenCalled()
  w.unmount()
})

it('P01 忽略其他账号迟到的响应，回到旧模式时丢弃绑定草稿', async () => {
  let finishOld!: (value: { data: BindingOptions }) => void
  post.mockImplementationOnce(() => new Promise((resolve) => { finishOld = resolve }))
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('2')
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  await w.get('[data-key-ref]').setValue('local:62')
  finishOld({ data: { ...options, channel_id: 2, keys: [options.keys[5]] } })
  await flushPromises()
  expect((w.get('[data-key-ref]').element as HTMLSelectElement).value).toBe('local:62')
  expect(w.get('[data-key-ref]').text()).not.toContain('Other site')
  await w.get('[data-binding-mode]').setValue('keep')
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  expect((w.get('[data-key-ref]').element as HTMLSelectElement).value).toBe('')
  expect(post).toHaveBeenCalledTimes(2)
  w.unmount()
})

it('P01 展示缓存和重试状态，提交冲突后必须重新加载版本', async () => {
  post
    .mockRejectedValueOnce({ message: 'private-connector-details' })
    .mockResolvedValueOnce({ data: { ...options, cached: true, observed_at: '2026-12-10T12:00:00Z' } })
    .mockResolvedValueOnce({ data: { ...options, channel_revision: 9 } })
  update.mockRejectedValueOnce({ status: 409, reason: 'UPSTREAM_MONITOR_REVISION_CONFLICT' })
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  expect(w.text()).toContain('admin.upstreamMonitor.bindingOptionsFailed')
  expect(w.text()).not.toContain('private-connector-details')
  await w.get('[data-binding-reload]').trigger('click')
  await flushPromises()
  expect(w.get('[data-binding-cache]').text()).toContain('admin.upstreamMonitor.bindingCacheAt')
  await w.get('[data-key-ref]').setValue('local:62')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(showError).toHaveBeenLastCalledWith('admin.upstreamMonitor.staleGroup')
  expect(w.text()).toContain('admin.upstreamMonitor.staleGroup')
  await w.get('form').trigger('submit')
  expect(update).toHaveBeenCalledTimes(1)
  await w.get('[data-binding-reload]').trigger('click')
  await flushPromises()
  expect(w.find('[data-binding-cache]').exists()).toBe(false)
  expect((w.get('[data-key-ref]').element as HTMLSelectElement).value).toBe('local:62')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(update.mock.calls[1][1].upstream_monitor_binding.channel_revision).toBe(9)
  w.unmount()
})

it('P01 上游账号读取失败可重试，空账号和空 Key 分别提示', async () => {
  get.mockRejectedValueOnce({ message: 'private-connector-details' }).mockResolvedValueOnce({ data: { items: [] } })
  post.mockResolvedValueOnce({ data: { ...options, keys: options.keys.filter((key) => key.status === 'removed') } })
  const w = edit({ ...account, upstream_monitor_binding: undefined })
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  expect(w.text()).toContain('admin.upstreamMonitor.bindingAccountsFailed')
  await w.get('[data-binding-reload]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('admin.upstreamMonitor.bindingNoChannels')
  await w.get('[data-binding-reload]').trigger('click')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  expect(w.text()).toContain('admin.upstreamMonitor.bindingNoKeys')
  expect(w.get('[data-key-ref]').attributes('disabled')).toBeDefined()
  expect(w.get('[data-binding-mode]').text()).not.toContain('admin.upstreamMonitor.unlink')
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
it('P01 使用返回的账号成本倍率，仅在旧服务省略字段时回退', async () => {
  const g = { revision: 1, status: 'active', pinned: false }
  post.mockResolvedValueOnce({
    data: {
      ...options,
      keys: options.keys.map((key) => key.id === 62 ? { ...key, group_id: 10 } : key),
      groups: [
        { ...g, group_id: 10, name: 'Unavailable', effective_base_ratio: '0.55', account_rate_multiplier: null },
        { ...g, group_id: 11, name: 'Legacy', effective_base_ratio: '0.55678' },
        { ...g, group_id: 12, name: 'Converted', effective_base_ratio: '150', account_rate_multiplier: 15 },
        { ...g, group_id: 13, name: 'Tiny', effective_base_ratio: '0.00001' }
      ]
    }
  })
  const w = edit()
  await w.get('[data-binding-mode]').setValue('link')
  await flushPromises()
  await w.get('[data-channel]').setValue('3')
  await flushPromises()
  await w.get('[data-key-ref]').setValue('local:62')
  expect(w.get('[data-binding-fixed-group]').text()).toContain('Unavailable')
  expect(w.text()).toContain('admin.upstreamMonitor.bindingGroupUnavailable')
  expect(w.find('[data-binding-preview-rate]').exists()).toBe(false)
  await w.get('[data-key-ref]').setValue('local:64')
  expect(w.get('[data-group]').text()).not.toContain('Unavailable')
  expect(w.get('[data-group]').text()).not.toContain('Tiny')
  await w.get('[data-group]').setValue('11')
  expect(w.get('[data-binding-preview-rate]').text()).toContain('0.5568×')
  await w.get('[data-group]').setValue('12')
  expect(w.get('[data-binding-preview-rate]').text()).toContain('15×')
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
