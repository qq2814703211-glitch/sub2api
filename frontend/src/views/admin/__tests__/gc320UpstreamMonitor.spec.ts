import { beforeEach, expect, it, vi } from 'vitest'
import type { RouteRecordRaw } from 'vue-router'

const captured = vi.hoisted(() => ({ routes: [] as unknown[] }))

vi.mock('vue-router', () => ({
  createWebHistory: vi.fn(() => ({})),
  createRouter: vi.fn((options: { routes: unknown[] }) => {
    captured.routes = options.routes
    return {
      beforeEach: vi.fn(),
      afterEach: vi.fn(),
      onError: vi.fn()
    }
  })
}))

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({}) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({}) }))
vi.mock('@/stores/adminSettings', () => ({
  useAdminSettingsStore: () => ({ customMenuItems: [] })
}))
vi.mock('@/stores/adminCompliance', () => ({ useAdminComplianceStore: () => ({}) }))
vi.mock('@/composables/useNavigationLoading', () => ({
  useNavigationLoadingState: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false }
  }),
  useNavigationLoading: () => ({
    startNavigation: vi.fn(),
    endNavigation: vi.fn(),
    isLoading: { value: false }
  })
}))
vi.mock('@/composables/useRoutePrefetch', () => ({
  useRoutePrefetch: () => ({
    triggerPrefetch: vi.fn(),
    cancelPendingPrefetch: vi.fn(),
    resetPrefetchState: vi.fn()
  })
}))
vi.mock('@/api/setup', () => ({ getSetupStatus: vi.fn() }))

it('O01 上游监控和渠道监控是两个管理员页面', async () => {
  await import('@/router')
  for (const path of ['/admin/channels/monitor', '/admin/upstream-monitor']) {
    const route = (captured.routes as RouteRecordRaw[]).find((r) => r.path === path)
    expect(route?.meta, path).toMatchObject({ requiresAuth: true, requiresAdmin: true })
  }
})
import { mount, flushPromises } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { defineComponent } from 'vue'
const http = vi.hoisted(() => ({ get: vi.fn(), patch: vi.fn(), post: vi.fn(), delete: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: http }))
vi.mock('@/components/layout/AppLayout.vue', () => ({
  default: { template: '<main><slot/></main>' }
}))
const amount = (value: string | null, currency = 'USD') => ({ value, currency })
const channel = {
  id: 4,
  name: 'North',
  display_name: 'North',
  revision: 3,
  type: 'sub2api',
  balance: amount('0'),
  today_spent: amount(null),
  monitor_enabled: true
}
const group = {
  group_id: 8,
  channel_id: 4,
  name: 'Gold',
  status: 'active',
  revision: 2,
  effective_base_ratio: '0.25'
}
const day = '2026-11-30'
beforeEach(() => {
  vi.clearAllMocks()
  http.get.mockImplementation(async (path: string, opts) => {
    const selected = opts?.params?.day === day
    if (path.endsWith('/channels'))
      return {
        data: {
          items: [
            channel,
            { ...channel, id: 5, name: 'West', display_name: 'West', monitor_enabled: false }
          ]
        }
      }
    if (path.endsWith('/overview'))
      return {
        data: {
          series: [{ day, currency: 'USD', amount: amount(null) }],
          selected_day: selected ? day : '2026-12-01',
          selected_spend: [
            { channel_id: 4, channel_name: 'North', spent: amount(selected ? '7.25' : null) },
            { channel_id: 5, channel_name: 'West', spent: amount('0') }
          ],
          current_balances: [
            { channel_id: 4, channel_name: 'North', balance: amount('0') },
            { channel_id: 5, channel_name: 'West', balance: amount('6', 'CNY') }
          ]
        }
      }
    if (path.endsWith('/pinned-groups')) return { data: { items: [group] } }
    if (path.endsWith('/groups'))
      return { data: { items: [{ ...group, stable_key: 'rid:9', pinned: false }] } }
    if (path.endsWith('/credential'))
      return { data: { has_credential: true, credential_mode: 'token', state: 'wrapped' } }
    if (path.endsWith('/rate-changes'))
      return {
        data: {
          items: [{ id: 1, model_name: 'Standard', old_ratio: 1, new_ratio: 0.25 }],
          page: 1,
          pages: 1
        }
      }
    if (path.endsWith('/announcements'))
      return {
        data: {
          items: [{ id: 1, title: 'Update', content: 'New rates' }],
          upstream_state: 'unavailable',
          page: 1,
          pages: 1
        }
      }
    if (path.endsWith('/bindings'))
      return {
        data: {
          active_account_count: 1,
          accounts_by_group: { 8: 1 },
          upstream_summary: {
            today: '0',
            selected: null,
            total: '0.53',
            currency: 'USD',
            key_count: 1,
            shared_key_count: 1
          },
          selected_day: day,
          currency: 'USD',
          rows: [
            {
              account_name: 'Lily',
              group_name: 'Gold',
              binding_id: 1,
              today_local_cost: '1.5',
              selected_local_cost: '0',
              total_local_cost: '2.4',
              remote_key_id: 8,
              upstream_selected_debit: null,
              upstream_today_debit: '0',
              upstream_total_debit: '0.53',
              upstream_coverage_from: '2026-10-01',
              upstream_coverage_to: '2026-12-01',
              upstream_shared: true,
              upstream_shared_account_count: 2
            }
          ],
          history: [{ account_name: 'Lily', group_name: 'Silver', local_cost: '0.5' }]
        }
      }
    return {
      data: {
        ID: 4,
        Name: 'North',
        Type: 'sub2api',
        Revision: 3,
        SiteURL: 'https://example.invalid',
        Notes: 'note',
        MonitorEnabled: true
      }
    }
  })
})
async function render() {
  await import('@/router')
  const route = (captured.routes as RouteRecordRaw[]).find(
    (r) => r.path === '/admin/upstream-monitor'
  )
  expect(route?.component).toBeDefined()
  const View = (
    await (route!.component as () => Promise<{ default: ReturnType<typeof defineComponent> }>)()
  ).default
  const w = mount(View, {
    global: {
      plugins: [
        createI18n({ legacy: false, locale: 'zh', missingWarn: false, fallbackWarn: false })
      ],
      stubs: { teleport: true, DateRangePicker: true, Icon: true }
    }
  })
  await flushPromises()
  return w
}
it('O02 搜索只过滤渠道卡', async () => {
  const w = await render()
  expect(w.findAll('article')).toHaveLength(2)
  await w.get('input[type=search]').setValue('West')
  expect(w.findAll('article')).toHaveLength(1)
  expect(w.get('article').text()).toContain('West')
  w.unmount()
})
it('O03 选择空观测日也查所有上游消费，不重查今日渠道', async () => {
  const w = await render()
  await w.get(`[data-day="${day}"]`).trigger('click')
  await flushPromises()
  expect(w.get('[data-spend]').text()).toContain('7.25')
  expect(w.get('[data-spend]').text()).toContain('West')
  expect(http.get.mock.calls.filter(([p]) => p.endsWith('/channels'))).toHaveLength(1)
  w.unmount()
})
it('O04 独立分币种余额，真零和未知分开', async () => {
  const w = await render()
  const box = w.get('[data-balances]')
  expect(box.text()).toContain('USD 0.00')
  expect(box.text()).toContain('CNY 6.00')
  expect(w.get('article').text()).toContain('noData')
  w.unmount()
})
it('O05 整卡使用原生按钮；编辑不打开详情', async () => {
  const w = await render()
  expect(w.get('article button[aria-haspopup=dialog]').text()).toContain('North')
  await w.get('article [data-edit]').trigger('click')
  await flushPromises()
  expect(w.find('[data-bindings]').exists()).toBe(false)
  expect(w.find('[role=dialog] form').exists()).toBe(true)
  w.unmount()
})
it('O06 现绑和历史分开，实扣未知，本站真实零', async () => {
  const w = await render()
  await w.get('article button[aria-haspopup=dialog]').trigger('click')
  await flushPromises()
  const text = w.get('[data-bindings]').text()
  for (const word of ['Lily', 'Gold', '1.50', '0.00', '2.40', 'noData', 'Silver', '0.50'])
    expect(text).toContain(word)
  w.unmount()
})
it('O07 停用带版本且不打开详情', async () => {
  const w = await render()
  await w.get('article [data-toggle]').trigger('click')
  await flushPromises()
  expect(http.patch).toHaveBeenCalledWith('/admin/upstream-monitor/channels/4', {
    revision: 3,
    monitor_enabled: false
  })
  expect(w.find('[role=dialog]').exists()).toBe(false)
  w.unmount()
})
it('O06 未配置间隔显示系统默认，不把排序文案当成刷新设置', async () => {
  const w = await render()
  await w.get('article button[aria-haspopup=dialog]').trigger('click')
  await flushPromises()
  expect(w.get('[role=dialog] dl').text()).toContain('defaultInterval')
  w.unmount()
})
it('O02 单渠道刷新失败不展示上游内部连接信息，保留其他成功结果', async () => {
  http.post.mockResolvedValueOnce({
    data: {
      items: [
        { channel_id: 4, applied: true, last_error: 'GET http://127.0.0.1/internal-path: reset' },
        { channel_id: 5, applied: true }
      ]
    }
  })
  const w = await render()
  const refresh = w.findAll('button').find((b) => b.text().includes('allRefresh'))!
  expect(refresh).toBeDefined()
  await refresh.trigger('click')
  await flushPromises()
  expect(w.text()).toContain('refreshFailed')
  expect(w.text()).toContain('refreshed')
  expect(w.text()).not.toContain('internal-path')
  w.unmount()
})

it('O06 一次请求展示三窗、去重汇总及覆盖，双向置顶使用组版本', async () => {
  const w = await render()
  await w.get('article button[aria-haspopup=dialog]').trigger('click')
  await flushPromises()
  expect(w.get('[data-bindings]').text()).toContain('2026-10-01')
  expect(w.get('[data-key-summary]').text()).toContain('0.53')
  expect(w.get('[data-bindings]').text()).toContain('sharedKey')
  await w.get('[data-bindings] input').setValue('2026-11-30')
  await flushPromises()
  expect(http.get.mock.calls.filter(([p]) => p.endsWith('/bindings'))).toHaveLength(2)
  await w.get('[data-pin]').trigger('click')
  expect(http.patch).toHaveBeenCalledWith('/admin/upstream-monitor/groups/8', {
    pinned: true,
    revision: 2
  })
  w.unmount()
})
it('O07 保留旧凭据，非空替换连同修订号提交', async () => {
  const w = await render()
  await w.get('article [data-edit]').trigger('click')
  await flushPromises()
  expect((w.get('[data-credential-mode]').element as HTMLSelectElement).value).toBe('token')
  const field = w.get('[data-credential]')
  expect((field.element as HTMLInputElement).value).toBe('')
  http.patch.mockRejectedValueOnce({ status: 409 })
  await field.setValue('   ')
  await w.get('form').trigger('submit')
  await flushPromises()
  expect(http.patch.mock.calls[0][1]).not.toHaveProperty('credential')
  expect(w.get('[role=alert]').text()).toContain('conflict')
  await field.setValue('only-for-test')
  await w.get('form').trigger('submit')
  expect(http.patch.mock.calls[1][1]).toMatchObject({
    revision: 3,
    credential: 'only-for-test',
    credential_mode: 'token'
  })
  w.unmount()
})
it('O06 登录测试读取真实结果，历史与缓存公告按需展开', async () => {
  const w = await render()
  await w.get('article button[aria-haspopup=dialog]').trigger('click')
  await flushPromises()
  http.post.mockResolvedValueOnce({ data: { ok: false, kind: 'login_failed' } })
  await w.get('[data-test-login]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('login_failed')
  await w.get('[data-changes]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('Standard')
  expect(w.text()).toContain('0.25')
  await w.get('[data-announcements]').trigger('click')
  await flushPromises()
  expect(w.text()).toContain('New rates')
  expect(w.text()).toContain('cached')
  w.unmount()
})

it('M06 渠道翻页保留筛选条件，搜索重置页码且忽略迟到结果', async () => {
  const original = http.get.getMockImplementation()!
  let finishOld!: (result: unknown) => void
  const old = new Promise(resolve => { finishOld = resolve })
  http.get.mockImplementation(async (path: string, opts) => {
    if (!path.endsWith('/channels')) return original(path, opts)
    const { page, search } = opts.params
    if (page === '2') return old
    return { data: { items: [{ ...channel, display_name: search || 'first-page' }], total: 25, pages: 2 } }
  })
  const w = await render()
  expect(w.get('article').text()).toContain('first-page')
  await w.get('.table-pager button:nth-of-type(2)').trigger('click')
  await flushPromises()
  await w.get('input[type=search]').setValue('new-query')
  await flushPromises()
  finishOld({ data: { items: [{ ...channel, display_name: 'late-result' }], total: 25, pages: 2 } })
  await flushPromises()
  expect(w.get('article').text()).toContain('new-query')
  const pages = http.get.mock.calls.filter(([url]) => url.endsWith('/channels'))
    .map(([, opts]) => [opts.params.page, opts.params.search])
  expect(pages).toEqual([['1', ''], ['2', ''], ['1', 'new-query']])
  w.unmount()
})
