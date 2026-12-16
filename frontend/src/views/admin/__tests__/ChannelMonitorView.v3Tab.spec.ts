import { defineComponent } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import ChannelMonitorView from '@/views/admin/ChannelMonitorView.vue'

/**
 * 系统设置里的 channel_monitor_mode 是唯一版本选择器：
 *   - 监控页只挂载系统设置选中的那个版本，页内没有页签；
 *   - 旧链接 / ?tab= 不能覆盖系统设置；
 *   - 总开关关闭时，页面仍只按系统设置挂载，不会串到 V3 或其他版本。
 */

const routeState = vi.hoisted(() => ({
  query: {} as Record<string, string | string[] | undefined>,
}))
const routerReplace = vi.hoisted(() => vi.fn())

const { listMonitors } = vi.hoisted(() => ({ listMonitors: vi.fn() }))

const { mode } = vi.hoisted(() => ({ mode: { value: 'v1' as 'v1' | 'v2' | 'v3', enabled: true } }))

vi.mock('vue-router', () => ({
  useRoute: () => routeState,
  useRouter: () => ({ replace: routerReplace }),
}))

vi.mock('@/utils/featureFlags', () => ({
  isChannelMonitorRouteEnabled: () => mode.enabled,
  isChannelMonitorV1Mode: () => mode.enabled && mode.value === 'v1',
  isChannelMonitorV2Mode: () => mode.enabled && mode.value === 'v2',
  isChannelMonitorPassiveMode: () => mode.enabled && mode.value !== 'v1',
  isChannelMonitorHybridMode: () => mode.enabled && mode.value === 'v3',
  getChannelMonitorMode: () => mode.value,
}))

vi.mock('@/features/channel-monitor-v2/MonitorSettingsPanel.vue', () => ({
  default: { name: 'MonitorSettingsPanel', template: '<div data-testid="v2-settings" />' },
}))

vi.mock('@/features/channel-monitor-v3/MonitorV3SettingsPanel.vue', () => ({
  default: { name: 'MonitorV3SettingsPanel', template: '<div data-testid="v3-settings" />' },
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    channelMonitor: {
      list: listMonitors,
      duplicate: vi.fn(),
      update: vi.fn(),
      runNow: vi.fn(),
      del: vi.fn(),
    },
  },
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess: vi.fn(), showError: vi.fn() }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  }
})

const AppLayoutStub = defineComponent({ template: '<main><slot /></main>' })
const TablePageLayoutStub = defineComponent({
  template: '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>',
})

function mountView() {
  return mount(ChannelMonitorView, {
    global: {
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        DataTable: true,
        MonitorFiltersBar: true,
        Pagination: true,
        ConfirmDialog: true,
        EmptyState: true,
        HelpTooltip: true,
        Toggle: true,
        MonitorFormDialog: true,
        MonitorTemplateManagerDialog: true,
        MonitorRunResultDialog: true,
        MonitorPrimaryModelCell: true,
      },
    },
  })
}

describe('ChannelMonitorView version selection', () => {
  beforeEach(() => {
    localStorage.clear()
    routeState.query = {}
    routerReplace.mockReset()
    listMonitors.mockReset()
    listMonitors.mockResolvedValue({ items: [], total: 0, page: 1, page_size: 20, pages: 1 })
    mode.value = 'v1'
    mode.enabled = true
  })

  it.each([
    ['v2', 'v2', 'v3'],
    ['v3', 'v3', 'v2'],
  ] as const)('mounts only the %s version selected in system settings', async (systemMode: 'v1' | 'v2' | 'v3', expectedTestId: string, otherTestId: string) => {
    mode.value = systemMode
    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.find(`[data-testid="${expectedTestId}-settings"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="${otherTestId}-settings"]`).exists()).toBe(false)
    // 不再有页内页签，任何角色都找不到 tab。
    expect(wrapper.findAll('[role="tab"]')).toHaveLength(0)
    wrapper.unmount()
  })

  it('shows the V1 monitor list only when system mode is v1', async () => {
    mode.value = 'v1'
    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.find('[data-testid="v2-settings"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="v3-settings"]').exists()).toBe(false)
    expect(wrapper.findAll('[role="tab"]')).toHaveLength(0)
    expect(listMonitors).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('ignores ?tab= from an old link even when it names another version', async () => {
    mode.value = 'v2'
    routeState.query = { tab: 'v3' }
    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.find('[data-testid="v2-settings"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="v3-settings"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="v1-settings"]').exists()).toBe(false)
    expect(routerReplace).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('still follows system settings when the global channel-monitor switch is off', async () => {
    mode.enabled = false
    mode.value = 'v2'
    const wrapper = mountView()
    await flushPromises()

    // 系统选的是 V2：即使总开关关闭也只挂 V2（不再自动落到 V3），且不渲染页签。
    expect(wrapper.find('[data-testid="v2-settings"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="v3-settings"]').exists()).toBe(false)
    expect(wrapper.findAll('[role="tab"]')).toHaveLength(0)
    expect(routerReplace).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('loads V1 monitor rows only when the system mode is v1', async () => {
    mode.value = 'v1'
    const v1 = mountView()
    await flushPromises()
    expect(listMonitors).toHaveBeenCalledTimes(1)
    v1.unmount()

    listMonitors.mockClear()
    mode.value = 'v3'
    const v3 = mountView()
    await flushPromises()
    expect(listMonitors).not.toHaveBeenCalled()
    v3.unmount()
  })
})
