import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import MonitorV3SettingsPanel from '../MonitorV3SettingsPanel.vue'
import type { ChannelMonitorV3Config, ChannelMonitorV3ConfigPayload } from '@/api/channelMonitorV3'

/**
 * V3 面板现在只负责 V3 自己的配置，并且挂在系统设置选中的版本页里。它必须
 *   - V3 自己的 enabled=false 时仍渲染完整可编辑表单；
 *   - 每组只提交 group_id / enabled / probe.{primary_model, interval_seconds}；
 *   - 不渲染、也不提交 Key、Provider、Endpoint、额外模型、主动探测勾选。
 */

const mocks = vi.hoisted(() => ({
  getV3Config: vi.fn(),
  listV3Groups: vi.fn(),
  updateV3Config: vi.fn(),
  probeV3Now: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
}))

vi.mock('@/api/channelMonitorV3', () => ({
  getV3Config: mocks.getV3Config,
  listV3Groups: mocks.listV3Groups,
  updateV3Config: mocks.updateV3Config,
  probeV3Now: mocks.probeV3Now,
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError: mocks.showError, showSuccess: mocks.showSuccess }),
}))

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => (params ? `${key}:${JSON.stringify(params)}` : key) }),
}))

// 候选列表只含有效分组（后端已按 deleted_at IS NULL 过滤）。
const GROUP_ROWS = [
  { id: 7, name: 'claude-main', platform: 'anthropic', status: 'active' },
  { id: 9, name: 'gpt-main', platform: 'openai', status: 'active' },
]

function config(overrides: Partial<ChannelMonitorV3Config> = {}): ChannelMonitorV3Config {
  return {
    version: 1,
    enabled: true,
    cache_average_window_days: 30,
    cache_average_window_value: 30,
    cache_average_window_unit: 'day',
    groups: [{
      group_id: 7,
      enabled: true,
      probe: { primary_model: 'claude-sonnet-4', interval_seconds: 60 },
    }],
    ...overrides,
  }
}

async function mountPanel(value: ChannelMonitorV3Config, rows = GROUP_ROWS) {
  mocks.getV3Config.mockResolvedValue(value)
  mocks.listV3Groups.mockResolvedValue(rows)
  const wrapper = mount(MonitorV3SettingsPanel, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

function saveButton(wrapper: ReturnType<typeof mount>) {
  return wrapper.findAll('button').find((b) => b.text().includes('channelMonitorV3.admin.save'))!
}

function primaryModelInput(wrapper: ReturnType<typeof mount>, groupId: number) {
  return wrapper.get(`[data-group-primary-model="${groupId}"]`)
}

function intervalInput(wrapper: ReturnType<typeof mount>, groupId: number) {
  return wrapper.get(`[data-group-interval="${groupId}"]`)
}

describe('MonitorV3SettingsPanel', () => {
  beforeEach(() => {
    for (const fn of Object.values(mocks)) fn.mockReset()
    mocks.updateV3Config.mockImplementation(async (payload: ChannelMonitorV3ConfigPayload) => ({
      ...config(),
      ...payload,
      groups: payload.groups,
    }))
  })

  it('loads V3 config and its own group candidates', async () => {
    const wrapper = await mountPanel(config())

    expect(mocks.getV3Config).toHaveBeenCalledTimes(1)
    expect(mocks.listV3Groups).toHaveBeenCalledTimes(1)
    const text = wrapper.text()
    expect(text).toContain('claude-main')
    expect(text).toContain('gpt-main')
    expect(text).toContain('channelMonitorV3.admin.groupsSelected:{"selected":1,"total":2}')
    wrapper.unmount()
  })

  it('renders only the primary model and interval fields for a selected group', async () => {
    const wrapper = await mountPanel(config())

    // 7 号已勾选：只出现唯一主模型 + 间隔秒，且回填已保存值。
    expect(wrapper.find('[data-group-probe-fields="9"]').exists()).toBe(false)
    expect((primaryModelInput(wrapper, 7).element as HTMLInputElement).value).toBe('claude-sonnet-4')
    expect((intervalInput(wrapper, 7).element as HTMLInputElement).value).toBe('60')

    // 9 号未勾选：没有额外输入；勾选后才出现两项，默认间隔 300。
    const group9 = wrapper.get('[data-group-id="9"]')
    await group9.get('[role="switch"]').trigger('click')
    await flushPromises()
    const fields = wrapper.get('[data-group-probe-fields="9"]')
    expect(fields.findAll('input')).toHaveLength(2)
    expect((primaryModelInput(wrapper, 9).element as HTMLInputElement).value).toBe('')
    expect((intervalInput(wrapper, 9).element as HTMLInputElement).value).toBe('300')

    // 交互里不再出现 Endpoint / Provider / Key / 额外模型 / 主动探测勾选。
    expect(wrapper.find('input[type="url"]').exists()).toBe(false)
    expect(wrapper.find('input[type="password"]').exists()).toBe(false)
    expect(wrapper.find('input[type="checkbox"]').exists()).toBe(false)
    expect(wrapper.find('[data-group-probe-toggle]').exists()).toBe(false)
    expect(wrapper.find('[data-group-probe-panel]').exists()).toBe(false)
    const text = wrapper.text()
    expect(text).not.toContain('channelMonitorV3.admin.endpoint')
    expect(text).not.toContain('channelMonitorV3.admin.provider')
    expect(text).not.toContain('channelMonitorV3.admin.extraModels')
    expect(text).not.toContain('channelMonitorV3.admin.probeEnabled')
    expect(text).not.toContain('channelMonitorV3.admin.groupApiKey')
    wrapper.unmount()
  })

  it('still renders a fully editable form when V3 is disabled', async () => {
    const wrapper = await mountPanel(config({ enabled: false }))

    expect(wrapper.text()).toContain('channelMonitorV3.admin.enableTitle')
    expect(wrapper.text()).toContain('channelMonitorV3.admin.cacheWindowTitle')
    expect(wrapper.find('[data-group-probe-fields="7"]').exists()).toBe(true)

    // 关闭状态下「立即探测」不可点，但「保存」在改动后仍可用。
    const probeButton = wrapper.findAll('button').find((b) => b.text().includes('channelMonitorV3.admin.probeNow'))!
    expect(probeButton.attributes('disabled')).toBeDefined()

    const enableSwitch = wrapper.find('[role="switch"]')
    await enableSwitch.trigger('click')
    await flushPromises()
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('saves only the V3 fields and each group probes only primary_model + interval_seconds', async () => {
    const wrapper = await mountPanel(config({ enabled: false }))

    await wrapper.find('[role="switch"]').trigger('click')
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    expect(mocks.updateV3Config).toHaveBeenCalledTimes(1)
    const payload = mocks.updateV3Config.mock.calls[0][0] as Record<string, unknown>
    expect(payload).toEqual({
      version: 1,
      enabled: true,
      cache_average_window_days: 30,
      cache_average_window_value: 30,
      cache_average_window_unit: 'day',
      groups: [{
        group_id: 7,
        enabled: true,
        probe_enabled: true,
        probe: { primary_model: 'claude-sonnet-4', interval_seconds: 60 },
      }],
    })
    expect(Object.keys(payload)).not.toContain('probe')
    expect(Object.keys(payload)).not.toContain('api_key')
    expect(Object.keys(payload)).not.toContain('group_api_keys')
    const groups = payload.groups as Array<Record<string, unknown>>
    expect(Object.keys(groups[0]).sort()).toEqual(['enabled', 'group_id', 'probe', 'probe_enabled'])
    expect(Object.keys(groups[0].probe as Record<string, unknown>).sort())
      .toEqual(['interval_seconds', 'primary_model'])
    expect(mocks.showSuccess).toHaveBeenCalledWith('channelMonitorV3.admin.saveSuccess')
    wrapper.unmount()
  })

  it('trims the primary model and saves edited model and interval for a group', async () => {
    const wrapper = await mountPanel(config())

    await primaryModelInput(wrapper, 7).setValue('  claude-opus-4  ')
    await intervalInput(wrapper, 7).setValue('120')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    const payload = mocks.updateV3Config.mock.calls[0][0] as {
      groups: Array<{ group_id: number; enabled: boolean; probe_enabled?: boolean; probe: { primary_model: string; interval_seconds: number } }>
    }
    expect(payload.groups).toEqual([{
      group_id: 7,
      enabled: true,
      probe_enabled: true,
      probe: { primary_model: 'claude-opus-4', interval_seconds: 120 },
    }])
    wrapper.unmount()
  })

  it('ignores legacy response fields and never re-submits them', async () => {
    const legacyConfig = {
      ...config(),
      groups: [{
        group_id: 7,
        enabled: true,
        models: ['old-extra-model'],
        probe_enabled: false,
        api_key_set: true,
        probe: {
          endpoint: 'https://legacy-endpoint.example.com',
          provider: 'legacy-provider',
          primary_model: 'claude-sonnet-4',
          extra_models: ['old-extra-model'],
          interval_seconds: 60,
        },
      }],
    } as unknown as ChannelMonitorV3Config
    const wrapper = await mountPanel(legacyConfig)

    const text = wrapper.text()
    expect(text).not.toContain('legacy-endpoint.example.com')
    expect(text).not.toContain('legacy-provider')
    expect(text).not.toContain('old-extra-model')

    const enableSwitch = wrapper.find('[role="switch"]')
    await enableSwitch.trigger('click')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    const payload = mocks.updateV3Config.mock.calls[0][0] as Record<string, unknown>
    expect(payload).not.toHaveProperty('group_api_keys')
    expect(payload.groups).toEqual([{
      group_id: 7,
      enabled: true,
      probe_enabled: true,
      probe: { primary_model: 'claude-sonnet-4', interval_seconds: 60 },
    }])
    wrapper.unmount()
  })

  it('surfaces a load error instead of rendering an empty page', async () => {
    mocks.getV3Config.mockRejectedValue(new Error('boom'))
    mocks.listV3Groups.mockResolvedValue(GROUP_ROWS)
    const wrapper = mount(MonitorV3SettingsPanel, { global: { stubs: { teleport: true } } })
    await flushPromises()

    expect(mocks.showError).toHaveBeenCalled()
    wrapper.unmount()
  })

  // ── 残留的已删分组 ────────────────────────────────────────────────────────

  it('keeps a stale entry for a deleted group, labelled and impossible to enable', async () => {
    const wrapper = await mountPanel(
      config({
        groups: [
          config().groups[0],
          { group_id: 42, enabled: true },
        ],
      }),
    )

    const stale = wrapper.find('[data-group-id="42"]')
    expect(stale.exists()).toBe(true)
    expect(stale.attributes('data-deleted')).toBe('true')
    expect(stale.text()).toContain('channelMonitorV3.admin.deletedGroupNamed')
    expect(stale.text()).toContain('42')
    expect(stale.text()).toContain('channelMonitorV3.admin.deletedGroupHint')
    expect(stale.find('[role="switch"]').exists()).toBe(false)
    expect(stale.find('[data-group-remove="42"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('drops a stale deleted-group entry from the saved config', async () => {
    const wrapper = await mountPanel(
      config({
        groups: [
          config().groups[0],
          { group_id: 42, enabled: true },
        ],
      }),
    )

    await wrapper.find('[role="switch"]').trigger('click')
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    const payload = mocks.updateV3Config.mock.calls[0][0] as { groups: Array<{ group_id: number }> }
    expect(payload.groups.map((g) => g.group_id)).toEqual([7])
    wrapper.unmount()
  })

  it('lets the operator remove a stale entry explicitly', async () => {
    const wrapper = await mountPanel(
      config({
        groups: [
          config().groups[0],
          { group_id: 42, enabled: true },
        ],
      }),
    )

    await wrapper.find('[data-group-remove="42"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-group-id="42"]').exists()).toBe(false)
    expect(wrapper.find('[data-group-id="7"]').exists()).toBe(true)
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('distinguishes multiple deleted groups from each other', async () => {
    const wrapper = await mountPanel(
      config({
        groups: [
          config().groups[0],
          { group_id: 42, enabled: true },
          { group_id: 43, enabled: true },
        ],
      }),
    )

    const staleRows = wrapper.findAll('[data-deleted="true"]')
    expect(staleRows).toHaveLength(2)
    expect(staleRows[0].text()).toContain('42')
    expect(staleRows[1].text()).toContain('43')
    expect(staleRows[0].text()).not.toBe(staleRows[1].text())
    wrapper.unmount()
  })

  // ── 校验：唯一主模型与间隔 ────────────────────────────────────────────────

  it('refuses to save a selected group without its primary model and points at the group', async () => {
    const wrapper = await mountPanel(config())
    await wrapper.get('[data-group-id="9"] [role="switch"]').trigger('click')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    expect(mocks.updateV3Config).not.toHaveBeenCalled()
    expect(mocks.showError).toHaveBeenCalledWith(expect.stringContaining('gpt-main'))
    expect(wrapper.find('[data-group-probe-fields="9"]').exists()).toBe(true)

    await primaryModelInput(wrapper, 9).setValue('gpt-5')
    await intervalInput(wrapper, 9).setValue('300')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    const payload = mocks.updateV3Config.mock.calls[0][0] as {
      groups: Array<{ group_id: number; enabled: boolean; probe_enabled?: boolean; probe: { primary_model: string; interval_seconds: number } }>
    }
    expect(payload.groups.find((g) => g.group_id === 9)).toEqual({
      group_id: 9,
      enabled: true,
      probe_enabled: true,
      probe: { primary_model: 'gpt-5', interval_seconds: 300 },
    })
    wrapper.unmount()
  })

  it('rejects a probe interval outside 15..3600 seconds before calling the API', async () => {
    const wrapper = await mountPanel(config())
    await intervalInput(wrapper, 7).setValue('5')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()

    expect(mocks.updateV3Config).not.toHaveBeenCalled()
    expect(mocks.showError).toHaveBeenCalledWith(expect.stringContaining('claude-main'))

    await intervalInput(wrapper, 7).setValue('3601')
    await flushPromises()
    await saveButton(wrapper).trigger('click')
    await flushPromises()
    expect(mocks.updateV3Config).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  // ── 窗口单位可选分钟 / 天 ─────────────────────────────────────────────────

  it('renders a unit selector next to the cache window value', async () => {
    const wrapper = await mountPanel(config())

    const numberInput = wrapper
      .findAll('input[type="number"]')
      .find((i) => i.attributes('aria-label') === 'channelMonitorV3.admin.cacheWindowTitle')!
    expect(numberInput.exists()).toBe(true)
    expect((numberInput.element as HTMLInputElement).value).toBe('30')
    expect(wrapper.text()).toContain('channelMonitorV3.admin.windowRangeHint')
    wrapper.unmount()
  })

  it('saves a minute window as value + unit so the backend can hit minute-granularity SQL', async () => {
    const wrapper = await mountPanel(config())

    const numberInput = wrapper
      .findAll('input[type="number"]')
      .find((i) => i.attributes('aria-label') === 'channelMonitorV3.admin.cacheWindowTitle')!
    await numberInput.setValue('30')

    // 切单位：数值不被静默重置。
    const unitSelect = wrapper.findComponent({ name: 'Select' })
    unitSelect.vm.$emit('update:modelValue', 'minute')
    await flushPromises()

    expect((numberInput.element as HTMLInputElement).value).toBe('30')

    await saveButton(wrapper).trigger('click')
    await flushPromises()

    const payload = mocks.updateV3Config.mock.calls[0][0] as Record<string, unknown>
    expect(payload.cache_average_window_value).toBe(30)
    expect(payload.cache_average_window_unit).toBe('minute')
    wrapper.unmount()
  })

  it('rejects a window above the physical limit instead of saving it', async () => {
    const wrapper = await mountPanel(config())

    const numberInput = wrapper
      .findAll('input[type="number"]')
      .find((i) => i.attributes('aria-label') === 'channelMonitorV3.admin.cacheWindowTitle')!
    // 天单位上限 90。
    await numberInput.setValue('91')
    await flushPromises()

    expect(wrapper.text()).toContain('channelMonitorV3.admin.windowInvalid')
    await saveButton(wrapper).trigger('click')
    await flushPromises()
    expect(mocks.updateV3Config).not.toHaveBeenCalled()
    expect(mocks.showError).toHaveBeenCalled()
    wrapper.unmount()
  })

  it('accepts a minute window up to 129600 and rejects one above it', async () => {
    const wrapper = await mountPanel(config())
    const unitSelect = wrapper.findComponent({ name: 'Select' })
    unitSelect.vm.$emit('update:modelValue', 'minute')
    await flushPromises()

    const numberInput = wrapper
      .findAll('input[type="number"]')
      .find((i) => i.attributes('aria-label') === 'channelMonitorV3.admin.cacheWindowTitle')!

    await numberInput.setValue('129600')
    await flushPromises()
    expect(wrapper.text()).not.toContain('channelMonitorV3.admin.windowInvalid')

    await numberInput.setValue('129601')
    await flushPromises()
    expect(wrapper.text()).toContain('channelMonitorV3.admin.windowInvalid')
    wrapper.unmount()
  })

  it('keeps the legacy days field consistent when a minute window is loaded', async () => {
    // 老配置只有 days（没有 value/unit）：UI 回落到「天」单位并按天解释。
    const wrapper = await mountPanel(config({
      cache_average_window_days: 14,
      cache_average_window_value: undefined,
      cache_average_window_unit: undefined,
    }))

    const numberInput = wrapper
      .findAll('input[type="number"]')
      .find((i) => i.attributes('aria-label') === 'channelMonitorV3.admin.cacheWindowTitle')!
    expect((numberInput.element as HTMLInputElement).value).toBe('14')
    wrapper.unmount()
  })
})
