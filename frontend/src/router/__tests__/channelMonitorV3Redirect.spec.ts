import { beforeAll, describe, expect, it, vi } from 'vitest'
import type { RouteRecordRaw } from 'vue-router'

/**
 * 渠道监控只有一个版本选择入口：系统设置里的 channel_monitor_mode。
 * 监控设置页只挂载该版本；旧路径重定向不再补 tab，页内也没有页签切换。
 */

const captured = vi.hoisted(() => ({ routes: [] as unknown[] }))

vi.mock('vue-router', () => ({
  createWebHistory: vi.fn(() => ({})),
  createRouter: vi.fn((options: { routes: unknown[] }) => {
    captured.routes = options.routes
    return {
      beforeEach: vi.fn(),
      afterEach: vi.fn(),
      onError: vi.fn(),
    }
  }),
}))

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({}) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({}) }))
vi.mock('@/stores/adminSettings', () => ({ useAdminSettingsStore: () => ({ customMenuItems: [] }) }))
vi.mock('@/stores/adminCompliance', () => ({ useAdminComplianceStore: () => ({}) }))
vi.mock('@/composables/useNavigationLoading', () => ({
  useNavigationLoadingState: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false },
  }),
  useNavigationLoading: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false },
  }),
}))
vi.mock('@/composables/useRoutePrefetch', () => ({
  useRoutePrefetch: () => ({
    triggerPrefetch: vi.fn(),
    cancelPendingPrefetch: vi.fn(),
    resetPrefetchState: vi.fn(),
  }),
}))
vi.mock('@/api/setup', () => ({ getSetupStatus: vi.fn() }))

type RedirectFn = (to: { query: Record<string, unknown> }) => { path: string; query: Record<string, unknown> }

describe('channel monitor routes', () => {
  beforeAll(async () => {
    await import('@/router')
  })

  const routes = () => captured.routes as RouteRecordRaw[]

  it('keeps one admin monitor page for V1, V2 and V3', () => {
    const monitorRoutes = routes().filter((route) => route.path === '/admin/channels/monitor')
    expect(monitorRoutes).toHaveLength(1)
    expect(monitorRoutes[0].name).toBe('AdminChannelMonitor')
  })

  it('redirects the retired V3 page to the monitor page without selecting a version', () => {
    const legacy = routes().find((route) => route.path === '/admin/channel-monitor-v3')
    expect(legacy).toBeDefined()
    expect(legacy!.component).toBeUndefined()
    expect(legacy!.name).toBeUndefined()

    const redirect = legacy!.redirect as RedirectFn
    expect(typeof redirect).toBe('function')
    expect(redirect({ query: {} })).toEqual({
      path: '/admin/channels/monitor',
      query: {},
    })
    // 保留其他 query，但不补 tab；旧链接带来的 tab=v3 也要剥掉，不能覆盖系统设置。
    expect(redirect({ query: { range: '24h' } })).toEqual({
      path: '/admin/channels/monitor',
      query: { range: '24h' },
    })
    expect(redirect({ query: { tab: 'v3', range: '24h' } })).toEqual({
      path: '/admin/channels/monitor',
      query: { range: '24h' },
    })
  })
})
