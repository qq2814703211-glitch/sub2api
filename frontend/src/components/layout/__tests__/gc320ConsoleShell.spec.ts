import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createI18n } from 'vue-i18n'
import { authAPI } from '@/api'
import { useAdminSettingsStore, useAppStore, useAuthStore } from '@/stores'
import TablePageLayout from '../TablePageLayout.vue'
import BaseDialog from '../../common/BaseDialog.vue'
import Select from '../../common/Select.vue'
import Input from '../../common/Input.vue'
import DateRangePicker from '../../common/DateRangePicker.vue'
import DataTable from '../../common/DataTable.vue'
import Pagination from '../../common/Pagination.vue'
import AppLayout from '../AppLayout.vue'

vi.mock('@/composables/useBatchImageAccess', () => ({
  useBatchImageAccess: () => ({ canUseBatchImage: { value: false }, refreshBatchImageAccess: vi.fn() })
}))
vi.mock('@/composables/useOnboardingTour', () => ({ useOnboardingTour: () => ({ replayTour: vi.fn() }) }))
vi.mock('@/stores/ticketNotifications', () => ({ useTicketNotificationsStore: () => ({ start: vi.fn(), stop: vi.fn() }) }))
const i18n = createI18n({ legacy: false, locale: 'en', missingWarn: false, fallbackWarn: false })
enableAutoUnmount(afterEach)
beforeEach(() => {
  localStorage.clear()
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: query.includes('min-width'), addEventListener: vi.fn(), removeEventListener: vi.fn() }))
})
afterEach(() => vi.unstubAllGlobals())
async function render(admin = true, fullBleed = false) {
  const pinia = createPinia()
  setActivePinia(pinia)
  useAuthStore().user = { id: 1, role: admin ? 'admin' : 'user' } as never
  vi.spyOn(useAdminSettingsStore(), 'fetch').mockResolvedValue(undefined)
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:pathMatch(.*)*', component: {} }] })
  await router.push(admin ? '/admin/channels/pricing' : '/keys')
  const wrapper = mount(AppLayout, {
    attachTo: document.body, props: { fullBleed }, global: { plugins: [pinia, router, i18n], stubs: { AppHeader: true, VersionBadge: true } }
  })
  await flushPromises()
  return { wrapper, router, app: useAppStore() }
}

it('X01 restores the shared rail width even on a full bleed route', async () => {
  const { wrapper } = await render()
  await wrapper.get('button[title="nav.collapse"]').trigger('click')
  expect(wrapper.element.style.getPropertyValue('--console-rail')).toBe('4rem')
  wrapper.unmount()
  const next = (await render(true, true)).wrapper
  expect(next.element.style.getPropertyValue('--console-rail')).toBe('4rem')
  expect(next.get('main').classes()).toContain('p-0')
})
it('X02 opens the deep link parent and exposes both channel children in the rail', async () => {
  const { wrapper } = await render()
  const group = wrapper.get('button[aria-label="nav.channelManagement"]')
  expect(group.attributes('aria-expanded')).toBe('true')
  await wrapper.get('button[title="nav.collapse"]').trigger('click')
  await group.trigger('click')
  await flushPromises()
  const flyout = document.querySelector('.sidebar-flyout')!
  expect([...flyout.querySelectorAll('a')].map(a => a.pathname)).toEqual(['/admin/channels/pricing', '/admin/channels/monitor'])
  document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
  await flushPromises()
  expect(document.querySelector('.sidebar-flyout')).toBeNull()
  expect(document.activeElement).toBe(group.element)
})
it('X03 limits the keyboard palette to visible routes, restores focus and respects typing', async () => {
  const { wrapper, router } = await render(false)
  const button = wrapper.get<HTMLButtonElement>('.console-search-trigger')
  button.element.focus()
  await button.trigger('keydown', { ctrlKey: true, key: 'k' })
  await flushPromises()
  const input = document.querySelector<HTMLInputElement>('[role="combobox"]')!
  expect(document.activeElement).toBe(input)
  expect(document.querySelector('[role="listbox"]')?.textContent).not.toContain('nav.users')
  input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
  await flushPromises()
  expect(document.activeElement).toBe(button.element)
  const field = document.body.appendChild(document.createElement('input'))
  field.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', metaKey: true, bubbles: true }))
  await flushPromises()
  expect(document.querySelector('[role="combobox"]')).toBeNull()
  field.remove()
  await button.trigger('click')
  await flushPromises()
  const query = document.querySelector<HTMLInputElement>('[role="combobox"]')!
  query.value = 'profile'
  query.dispatchEvent(new Event('input'))
  await flushPromises()
  for (const key of ['ArrowDown', 'Enter']) query.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true }))
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/profile')
})
it('X04 opens a full mobile drawer independently of the rail and closes on Escape and navigation', async () => {
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const { wrapper, router, app } = await render()
  app.setSidebarCollapsed(true)
  app.setMobileOpen(true)
  await flushPromises()
  expect(wrapper.get('aside').attributes('aria-modal')).toBe('true')
  expect(wrapper.get('aside').classes()).not.toContain('rail-compact')
  expect(wrapper.get('#sidebar-channel-manage').attributes('href')).toBe('/admin/accounts')
  expect(wrapper.get('[data-tour="sidebar-my-keys"]').attributes('href')).toBe('/keys')
  document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
  await flushPromises()
  expect(app.mobileOpen).toBe(false)
  app.setMobileOpen(true)
  await router.push('/admin/groups')
  await flushPromises()
  expect(app.mobileOpen).toBe(false)
  expect(wrapper.get('aside').attributes('inert')).toBeDefined()
})
it('X05 keeps table actions before the filters at every width', async () => {
  const host = document.body.appendChild(document.createElement('div'))
  host.className = 'console-shell'
  host.innerHTML = '<header></header>'
  vi.stubGlobal('innerWidth', 1440)
  const wrapper = mount(TablePageLayout, { attachTo: host, slots: { actions: '<button>Create</button>', filters: '<input />' } })
  await flushPromises()
  const create = wrapper.get('button').element
  for (const width of [1440, 390, 1024]) {
    vi.stubGlobal('innerWidth', width)
    window.dispatchEvent(new Event('resize'))
    await flushPromises()
    expect(host.querySelector('header button')).toBeNull()
    expect(wrapper.get('.layout-section-fixed:first-child button').element).toBe(create)
    expect(wrapper.find('.layout-section-fixed:nth-child(2) input').exists()).toBe(true)
    expect(host.querySelectorAll('button')).toHaveLength(1)
  }
  wrapper.unmount()
  host.remove()
})
it('X06 keeps Escape and Tab inside the topmost open control', async () => {
  const first = document.body.appendChild(document.createElement('button'))
  first.focus()
  const dialog = mount(BaseDialog, { props: { show: true, title: 'Edit' }, slots: { footer: '<button>Save</button>' } })
  const select = mount(Select, { attachTo: document.querySelector('.modal-body')!, global: { plugins: [i18n] }, props: { modelValue: 'a', options: ['a', 'b'] } })
  await select.get('button').trigger('click')
  await flushPromises()
  document.querySelector('[role=listbox]')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', cancelable: true, bubbles: true }))
  await flushPromises()
  expect(dialog.emitted('close')).toBeUndefined()
  expect(document.activeElement).toBe(select.get('button').element)
  const save = document.querySelector<HTMLButtonElement>('.modal-footer button')!
  save.focus()
  save.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', cancelable: true, bubbles: true }))
  expect(document.activeElement).toBe(document.querySelector('.modal-header button'))
  expect(document.body.classList.contains('modal-open')).toBe(true)
  await dialog.setProps({ show: false })
  expect(document.activeElement).toBe(first)
  expect(document.body.classList.contains('modal-open')).toBe(false)
  first.remove()
})
it('X07 links field errors and never commits a disabled or partial date range', async () => {
  const field = mount(Input, { props: { modelValue: 'query', label: 'Query', error: 'Too long' } })
  expect(field.get('input').attributes('aria-invalid')).toBe('true')
  expect(field.get('input').attributes('aria-describedby')).toBe(field.get('p').attributes('id'))
  await field.get('input').setValue('')
  expect(field.emitted('update:modelValue')).toEqual([['']])
  const range = mount(DateRangePicker, { global: { plugins: [i18n] }, props: { disabled: true, startDate: '2025-02-01', endDate: '2025-02-20' } })
  expect(range.get('button').attributes('disabled')).toBeDefined()
  await range.setProps({ disabled: false })
  await range.get('button').trigger('click')
  const inputs = range.findAll('input')
  await inputs[0].setValue('')
  expect(range.get('.date-picker-apply').attributes('disabled')).toBeDefined()
  await inputs[0].setValue('2025-01-17')
  await range.get('.date-picker-apply').trigger('click')
  expect(range.emitted('update:startDate')).toEqual([['2025-01-17']])
  expect(range.emitted('update:endDate')).toEqual([['2025-02-20']])
  expect(range.emitted('change')).toEqual([[{ startDate: '2025-01-17', endDate: '2025-02-20', preset: null }]])
})
it('X08 sorts by keyboard without losing selection and disables Next for empty results', async () => {
  const global = { plugins: [i18n] }
  const table = mount(DataTable, { global, props: { selectable: true, serverSideSort: true, rowKey: 'id',
    columns: [{ key: 'id', label: 'ID', sortable: true }], data: [{ id: 1 }, { id: 2 }] } })
  const heading = table.get('th[aria-sort]')
  expect(heading.attributes('tabindex')).toBe('0')
  await table.get<HTMLInputElement>('[data-test="select-all"]').setValue(true)
  await heading.trigger('keydown', { key: 'Enter' })
  expect(table.emitted('sort')).toEqual([['id', 'asc']])
  expect(table.emitted('update:selectedKeys')).toEqual([[[1, 2]]])
  const pager = mount(Pagination, { global, props: { page: 1, pageSize: 20, total: 0 } })
  const next = pager.get('button[aria-label="pagination.next"]')
  expect(next.attributes('disabled')).toBeDefined()
  await pager.setProps({ total: 50 })
  await next.trigger('click')
  expect(pager.emitted('update:page')).toEqual([[2]])
})
it('X09 clears the drawer lock on unmount without changing the next page or the rail preference', async () => {
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const { app, wrapper } = await render(false)
  app.setSidebarCollapsed(true)
  app.setMobileOpen(true)
  await flushPromises()
  expect(wrapper.get('.console-panel').attributes('inert')).toBeDefined()
  expect(wrapper.get('main').classes()).toContain('console-content')
  wrapper.unmount()
  expect(app.mobileOpen).toBe(false)
  expect(app.sidebarCollapsed).toBe(true)
  expect(document.querySelector('.console-palette')).toBeNull()
})
it('X06 opens above the pager even if a max-height has already compressed the panel', async () => {
  vi.stubGlobal('innerHeight', 900)
  const select = mount(Select, { attachTo: document.body, global: { plugins: [i18n] }, props: { modelValue: 'a', options: ['a', 'b'] } })
  vi.spyOn(select.element, 'getBoundingClientRect').mockReturnValue(new DOMRect(100, 840, 80, 36))
  const height = vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(12)
  try {
    await select.get('button').trigger('click')
    await flushPromises()
    const id = select.get('button').attributes('aria-controls')
    expect(document.getElementById(id)?.style.bottom).toBe('64px')
  } finally { height.mockRestore() }
})
it('X09 exposes the in-flight profile to simple-mode route guards on a hard reload', async () => {
  setActivePinia(createPinia())
  const auth = useAuthStore()
  localStorage.setItem('auth_user', JSON.stringify({ id: 1, role: 'admin' }))
  localStorage.setItem('auth_token', 'local-test')
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  const me = vi.spyOn(authAPI, 'getCurrentUser').mockImplementation(async () => {
    await pending
    return { data: { id: 1, role: 'admin', run_mode: 'simple' } } as never
  })
  try {
    let settled = false
    const restored = Promise.resolve(auth.checkAuth()).then(() => { settled = true })
    await flushPromises()
    expect(settled).toBe(false)
    finish()
    await restored
    expect(auth.isSimpleMode).toBe(true)
    expect(me).toHaveBeenCalledOnce()
  } finally {
    finish()
    me.mockRestore()
    auth.$dispose()
    localStorage.clear()
  }
})
it('X03 withdraws both user links and quick search when backend-only mode turns on', async () => {
  const { wrapper, app } = await render(false)
  expect(wrapper.find('.sidebar-nav a[href="/keys"]').exists()).toBe(true)
  expect(wrapper.find('.console-search-trigger').exists()).toBe(true)
  app.cachedPublicSettings = { backend_mode_enabled: true } as never
  await flushPromises()
  expect(wrapper.findAll('.sidebar-nav a')).toHaveLength(0)
  expect(wrapper.find('.console-search-trigger').exists()).toBe(false)
  document.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', ctrlKey: true }))
  await flushPromises()
  expect(document.querySelector('.console-palette')).toBeNull()
})
