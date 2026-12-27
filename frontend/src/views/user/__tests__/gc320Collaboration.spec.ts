import { describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive, type Component } from 'vue'
import { routeLocationKey, routerKey } from 'vue-router'
import { afterEach, vi } from 'vitest'
import { apiClient } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import zh from '@/i18n/locales/zh'
import router from '@/router'

describe('TD01 team routes', () => {
  it.each([
    ['/teams', 'Teams', true, false],
    ['/teams/42', 'TeamWorkspace', true, false],
    ['/teams/invite/demo', 'TeamInviteAccept', false, false],
    ['/admin/teams', 'AdminTeams', true, true],
  ] as const)('TD01 %s resolves with the intended access level', (path, name, auth, admin) => {
    const target = router.resolve(path)
    expect(target.name).toBe(name)
    expect(target.meta.requiresAuth).toBe(auth)
    expect(Boolean(target.meta.requiresAdmin)).toBe(admin)
  })
})

const team = {
  id: 42,
  name: '北辰',
  my_role: 'owner',
  status: 'active',
  member_count: 1,
  balance: 5,
  my_quota_used: 0,
  my_quota_limit: 0,
}
const invitation = {
  id: 8,
  team_id: 42,
  team_name: '银杏',
  role: 'member',
  status: 'pending',
  expires_at: '2099-01-01T00:00:00Z',
}
const get = () =>
  vi.spyOn(apiClient, 'get').mockImplementation(async (path) => ({
    data: (
      {
        '/teams': { items: [team] },
        '/teams/invitations/mine': { items: [invitation] },
        '/teams/42': team,
        '/teams/invitations/preview': {
          ...invitation,
          valid: false,
          invalid_reason: 'INVITATION_EXPIRED',
        },
        '/admin/teams': { items: [team], total: 1 },
      } as Record<string, unknown>
    )[path] ?? { items: [], total: 0, members: [], actual_cost: 0, requests: 0 },
  }))
async function visit(path: string) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const auth = useAuthStore()
  auth.$patch({ user: { id: 1, role: 'admin' }, token: 'local' })
  const match = reactive(router.resolve(path))
  const load = match.matched[0].components!.default as () => Promise<{ default: Component }>
  const view = (await load()).default
  const wrapper = mount(view, {
    attachTo: document.body,
    global: {
      plugins: [pinia, createI18n({ legacy: false, locale: 'zh', messages: { zh } })],
      provide: { [routerKey as symbol]: router, [routeLocationKey as symbol]: match },
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        AuthLayout: { template: '<div><slot /></div>' },
        RouterLink: { template: '<a><slot /></a>' },
        teleport: true,
      },
    },
  })
  await flushPromises()
  return wrapper
}
afterEach(() => {
  vi.restoreAllMocks()
})
it('TD02 我的团队和待处理邀请同时可达', async () => {
  get()
  const page = await visit('/teams')
  expect(page.text()).toContain('银杏')
  expect(page.text()).toContain('北辰')
  expect(page.text()).toContain('创建团队')
  page.unmount()
})
it('TD02 管理列表展示真实返回团队和调账入口', async () => {
  get()
  const page = await visit('/admin/teams')
  expect(page.text()).toContain('北辰')
  expect(page.text()).toContain('调账')
  page.unmount()
})
it('TD02 拥有者有六个面板和团队余额', async () => {
  get()
  const page = await visit('/teams/42')
  for (const label of ['北辰', '概览', '成员与邀请', 'API 密钥', '用量统计', '钱包与账单', '设置', '$5'])
    expect(page.text()).toContain(label)
  page.unmount()
})
it('TD03 过期链接不给接受入口', async () => {
  get()
  const page = await visit('/teams/invite/demo')
  expect(page.text()).toContain('已过期')
  expect(page.text()).not.toContain('接受并加入')
  page.unmount()
})
it('TD03 空团队可创建', async () => {
  get().mockResolvedValue({ data: { items: [] } })
  const page = await visit('/teams')
  expect(page.text()).toContain('暂无团队')
  expect(page.text()).toContain('创建团队')
  page.unmount()
})
it.each([403, 404])('TD03 %i 后不再渲染旧成员数据，重试可恢复', async (status) => {
  const client = get()
  const page = await visit('/teams/42')
  expect(page.text()).toContain('北辰')
  client.mockRejectedValueOnce({ status })
  await page.get('[data-testid="team-refresh"]').trigger('click')
  await flushPromises()
  expect(page.text()).not.toContain('北辰')
  expect(page.text()).not.toContain('钱包与账单')
  await page.get('[data-testid="team-retry"]').trigger('click')
  await flushPromises()
  expect(page.text()).toContain('北辰')
  page.unmount()
})
it('TD03 成员直达账单仅回到自己的概览，不发管理请求', async () => {
  const client = get().mockResolvedValueOnce({
    data: { ...team, my_role: 'member', balance: undefined },
  })
  const page = await visit('/teams/42?tab=billing')
  expect(page.text()).toContain('我的配额')
  expect(page.text()).not.toContain('钱包与账单')
  expect(client.mock.calls.map(([path]) => path)).not.toContain('/teams/42/wallet/ledger')
  page.unmount()
})
it('TD03 预览标记已加入但当前已无成员权限时不能给出工作台入口', async () => {
  get()
    .mockResolvedValueOnce({ data: { ...invitation, already_member: true, valid: true } })
    .mockRejectedValueOnce({ status: 403, reason: 'TEAM_NOT_MEMBER' })
  const page = await visit('/teams/invite/demo')
  expect(page.text()).not.toContain('进入工作台')
  expect(page.text()).toContain('无权访问')
  page.unmount()
})
it('TD03 离开邀请页清空参数不发送空 token', async () => {
  const request = get()
  const page = await visit('/teams/invite/demo')
  expect(page.text()).toContain('已过期')
  const route = page.vm.$.appContext.provides[routeLocationKey as symbol]
  route.params = {}
  await flushPromises()
  expect(request.mock.calls.filter(([url]) => url === '/teams/invitations/preview')).toHaveLength(1)
  page.unmount()
})
it('TD03 收件箱接受时邀请已撤回，刷新读回并清除失效动作', async () => {
  const client = get()
  const page = await visit('/teams')
  expect(page.text()).toContain('银杏')
  vi.spyOn(apiClient, 'post').mockRejectedValueOnce({ status: 400, reason: 'TEAM_INVITATION_INVALID' })
  client.mockResolvedValue({ data: { items: [] } })
  await page
    .findAll('button')
    .find((b) => b.text() === '接受加入')!
    .trigger('click')
  await flushPromises()
  expect(page.text()).not.toContain('银杏')
  expect(page.text()).toContain('暂无团队')
  page.unmount()
})
it('TD03 取消账单操作恢复键盘焦点到原按钮', async () => {
  get()
  const page = await visit('/teams/42?tab=billing')
  try {
    expect(page.text()).toContain('转入团队')
    const trigger = page.findAll('button').find((b) => b.text() === '转入团队')!
    trigger.element.focus()
    await trigger.trigger('click')
    await flushPromises()
    const cancel = page.findAll('button').find((b) => b.text() === '取消')!
    cancel.element.focus()
    expect(document.activeElement).toBe(cancel.element)
    await cancel.trigger('click')
    await flushPromises()
    expect(document.activeElement).toBe(trigger.element)
  } finally {
    page.unmount()
  }
})

it('窄屏团队列表保留余额、团队状态和工作台入口', async () => {
  const matchMedia = window.matchMedia
  vi.spyOn(window, 'matchMedia').mockImplementation((query) => ({ ...matchMedia(query), matches: false }))
  get()
  const page = await visit('/teams')
  try {
    const row = page.get('.table-cards')
    expect(row.text()).toContain('北辰')
    expect(row.text()).toContain('$5.00')
    expect(row.text()).toContain('正常')
    expect(row.text()).toContain('进入工作台')
  } finally {
    page.unmount()
  }
})

it('管理员可以从表格打开调账对话框并提交负数', async () => {
  get()
  const post = vi.spyOn(apiClient, 'post').mockResolvedValue({ data: {} })
  const page = await visit('/admin/teams')
  try {
    await page.findAll('button').find((button) => button.text() === '调账')!.trigger('click')
    const dialog = page.get('[role="dialog"]')
    const input = dialog.get('input[type="number"]')
    await input.setValue('-2.75')
    const submit = dialog.get('button[type="submit"]')
    expect(submit.element.form).toBe(dialog.get('form').element)
    await submit.trigger('click')
    await flushPromises()
    expect(post).toHaveBeenCalledWith('/admin/teams/42/balance', {
      amount: -2.75,
      note: '',
      ref_id: expect.any(String),
    })
    expect(page.find('[role="dialog"]').exists()).toBe(false)
  } finally {
    page.unmount()
  }
})
