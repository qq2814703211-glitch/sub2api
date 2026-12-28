import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createI18n } from 'vue-i18n'
import AppLayout from '../AppLayout.vue'
import { useAppStore } from '@/stores/app'
import { useAuthStore } from '@/stores/auth'

vi.mock('@/components/common/LocaleSwitcher.vue', () => ({
  default: { name: 'LocaleSwitcher', template: '<div class="stub-locale-switcher" />' },
}))
vi.mock('@/components/common/SubscriptionProgressMini.vue', () => ({
  default: { name: 'SubscriptionProgressMini', template: '<div class="stub-sub-mini" />' },
}))
vi.mock('@/components/common/AnnouncementBell.vue', () => ({
  default: { name: 'AnnouncementBell', template: '<div class="stub-announcement-bell" />' },
}))
vi.mock('@/components/icons/Icon.vue', () => ({
  default: {
    name: 'Icon',
    props: { name: String, size: String },
    template: '<span class="stub-icon" :data-icon="name" />',
  },
}))

vi.mock('@/composables/useBatchImageAccess', () => ({
  useBatchImageAccess: () => ({ canUseBatchImage: { value: false }, refreshBatchImageAccess: vi.fn() }),
}))
vi.mock('@/composables/useOnboardingTour', () => ({ useOnboardingTour: () => ({ replayTour: vi.fn() }) }))
vi.mock('@/stores/ticketNotifications', () => ({
  useTicketNotificationsStore: () => ({ start: vi.fn(), stop: vi.fn() }),
}))

function createTestI18n(locale: 'zh' | 'en' = 'zh') {
  return createI18n({
    legacy: false,
    locale,
    missingWarn: false,
    fallbackWarn: false,
    messages: {
      zh: {
        common: {
          toggleMenu: '切换菜单',
          userMenu: '用户菜单',
          availableBalance: '可用余额',
          frozenBalance: '冻结金额',
          totalBalance: '总余额',
        },
        nav: {
          docs: '文档',
          modelPlaza: '模型广场',
          creativePlaza: '创意广场',
          headerActions: '顶部快捷入口',
          moreHeaderActions: '更多快捷入口',
          profile: '个人资料',
          logout: '退出登录',
        },
        creative: { title: '创意广场' },
        dashboard: { title: '仪表盘', welcomeMessage: '欢迎' },
      },
      en: {
        common: {
          toggleMenu: 'Toggle Menu',
          userMenu: 'User Menu',
          availableBalance: 'Available',
          frozenBalance: 'Frozen',
          totalBalance: 'Total',
        },
        nav: {
          docs: 'Docs',
          modelPlaza: 'Model Plaza',
          creativePlaza: 'Creative Plaza',
          headerActions: 'Header shortcuts',
          moreHeaderActions: 'More shortcuts',
          profile: 'Profile',
          logout: 'Logout',
        },
        creative: { title: 'Creative Plaza' },
        dashboard: { title: 'Dashboard', welcomeMessage: 'Welcome' },
      },
    },
  })
}

async function mountConsoleAt(path: string, locale: 'zh' | 'en' = 'zh') {
  const pinia = createPinia()
  setActivePinia(pinia)
  const appStore = useAppStore()
  appStore.cachedPublicSettings = { model_plaza_enabled: true } as never
  const authStore = useAuthStore()
  authStore.user = {
    id: 1,
    email: 'demo@example.com',
    username: 'demo',
    role: 'user',
    balance: 100,
    frozen_balance: 0,
    status: 'active',
  } as never

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      {
        path: '/creative-plaza',
        alias: ['/image-studio', '/imagegen'],
        name: 'CreativePlaza',
        component: { template: '<div />' },
        meta: { title: 'Creative Plaza', titleKey: 'creative.title' },
      },
      {
        path: '/dashboard',
        name: 'Dashboard',
        component: { template: '<div />' },
        meta: { title: 'Dashboard', titleKey: 'dashboard.title', descriptionKey: 'dashboard.welcomeMessage' },
      },
      {
        path: '/model-plaza',
        name: 'ModelPlaza',
        component: { template: '<div />' },
        meta: { title: 'Model Plaza' },
      },
      {
        path: '/profile',
        name: 'Profile',
        component: { template: '<div />' },
      },
      {
        path: '/login',
        name: 'Login',
        component: { template: '<div />' },
      },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })

  await router.push(path)
  await router.isReady()

  const i18n = createTestI18n(locale)
  const wrapper = mount(AppLayout, {
    attachTo: document.body,
    global: {
      plugins: [pinia, router, i18n],
      stubs: { VersionBadge: true },
    },
  })
  await flushPromises()
  return { wrapper, router, appStore, authStore }
}

const creativeLink = '[data-test="header-creative-entry"]'
const modelLink = '[data-test="header-model-plaza-entry"]'
const resources = '.sidebar-footer #console-resources'

enableAutoUnmount(afterEach)

it('puts configured shortcuts immediately before the signed-in announcement bell', async () => {
  const { wrapper, appStore, authStore } = await mountConsoleAt('/dashboard')
  const settings = appStore.cachedPublicSettings!
  expect(wrapper.find('[href="/help"]').exists()).toBe(false)
  appStore.cachedPublicSettings = {
    ...settings,
    custom_header_buttons: [{ id: 'help', text: 'Help', action: 'link', icon: '', url: '/help', title: '', content: '', content_format: 'markdown' }],
  }
  await flushPromises()
  const header = wrapper.get('header')
  const bell = header.get('.stub-announcement-bell')
  expect(bell.element.previousElementSibling?.querySelector('a')?.getAttribute('href')).toBe('/help')
  authStore.user = null
  await flushPromises()
  expect(header.find('.stub-announcement-bell').exists()).toBe(false)
  expect(header.find('a[href="/help"]').exists()).toBe(false)
})

describe('Console Creative Plaza navigation', () => {
  beforeEach(() => {
    localStorage.clear()
  })
  afterEach(() => vi.unstubAllGlobals())

  it.each(['/creative-plaza', '/image-studio', '/imagegen'])(
    'marks the docked Creative Plaza link active on %s',
    async (path) => {
      const { wrapper } = await mountConsoleAt(path)
      const entry = wrapper.get(resources).get(creativeLink)
      expect(entry.attributes('href')).toBe('/creative-plaza')
      expect(entry.attributes('aria-current')).toBe('page')
      expect(entry.classes()).toContain('text-primary-700')
      expect(wrapper.get('h1').text()).toBe('创意广场')
    },
  )

  it('uses the English accessible name on the collapsed rail', async () => {
    vi.stubGlobal('innerWidth', 1440)
    const { wrapper, appStore } = await mountConsoleAt('/creative-plaza', 'en')
    appStore.setSidebarCollapsed(true)
    await flushPromises()
    expect(wrapper.get('aside').classes()).toContain('rail-compact')
    const entry = wrapper.get(resources).get(creativeLink)
    expect(entry.attributes('aria-label')).toBe('Creative Plaza')
    expect(entry.attributes('title')).toBe('Creative Plaza')
    expect(entry.attributes('aria-current')).toBe('page')
    expect(wrapper.get('h1').text()).toBe('Creative Plaza')
  })

  it('returns to the creative home and closes the mobile drawer when the active link is clicked', async () => {
    vi.stubGlobal('innerWidth', 390)
    const { wrapper, appStore } = await mountConsoleAt('/creative-plaza')
    appStore.setSidebarCollapsed(true)
    appStore.setMobileOpen(true)
    await flushPromises()
    expect(wrapper.get('aside').classes()).not.toContain('rail-compact')
    expect(wrapper.get('aside').attributes('aria-modal')).toBe('true')
    const handler = vi.fn()
    window.addEventListener('sub2api:creative-plaza-home', handler)
    try {
      await wrapper.get(resources).get(creativeLink).trigger('click')
      expect(handler).toHaveBeenCalledOnce()
      expect(appStore.mobileOpen).toBe(false)
      expect(wrapper.get('aside').attributes('inert')).toBeDefined()
    } finally {
      window.removeEventListener('sub2api:creative-plaza-home', handler)
    }
  })

  it('puts one Creative Plaza link next to Model Plaza in sidebar resources and navigates to it', async () => {
    const { wrapper, router } = await mountConsoleAt('/model-plaza?embedded=1')
    const dock = wrapper.get(resources)
    const modelEntry = dock.get(modelLink)
    const creativeEntry = dock.get(creativeLink)
    expect(modelEntry.attributes('aria-current')).toBe('page')
    expect(modelEntry.attributes('href')).toBe('/model-plaza?embedded=1')
    expect(modelEntry.element.nextElementSibling).toBe(creativeEntry.element)
    expect(creativeEntry.attributes('aria-current')).toBeUndefined()
    expect(wrapper.findAll('a[href="/creative-plaza"]')).toHaveLength(1)
    expect(wrapper.get('header').find(creativeLink).exists()).toBe(false)
    await creativeEntry.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/creative-plaza')
    expect(creativeEntry.attributes('aria-current')).toBe('page')
  })

  it('keeps the links subject to their respective feature and sign-in requirements', async () => {
    const { wrapper, appStore, authStore } = await mountConsoleAt('/dashboard')
    const dock = wrapper.get(resources)
    appStore.cachedPublicSettings = { model_plaza_enabled: false } as never
    await flushPromises()
    expect(dock.find(modelLink).exists()).toBe(false)
    expect(dock.find(creativeLink).exists()).toBe(true)
    authStore.user = null
    appStore.cachedPublicSettings = { model_plaza_enabled: true } as never
    await flushPromises()
    expect(dock.find(modelLink).exists()).toBe(false)
    expect(dock.find(creativeLink).exists()).toBe(false)
  })
})
