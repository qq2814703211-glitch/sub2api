import { expect, it, vi } from 'vitest'
import { flushPromises } from '@vue/test-utils'
import { useAppStore } from '@/stores/app'
import { useAuthStore } from '@/stores/auth'
import { openDocs } from '@/components/docs/__tests__/openDocs'
import router from '@/router'

it('Y01 opens public docs without changing batch image permissions', () => {
  expect(router.resolve('/docs').meta.requiresAuth).toBe(false)
  expect(router.resolve('/docs/batch-image')).toMatchObject({ name: 'BatchImageGuide', meta: { requiresAuth: true } })
})
it('uses the site button and keeps the public and signed-in destinations', async () => {
  const { wrapper } = await openDocs('/docs', 'en')
  try {
    const account = wrapper.get('.docs-account.btn-primary')
    expect(account.attributes('href')).toBe('/login')
    expect(account.text()).toBe('Sign in')
    const auth = useAuthStore()
    auth.$patch({ token: 'test-session', user: { id: 1 } })
    await flushPromises()
    expect(account.attributes('href')).toBe('/keys')
    expect(account.text()).toBe('Manage keys')
  } finally {
    wrapper.unmount()
  }
})
it('switches the reading surface even when the app is using Cosmos', async () => {
  const html = document.documentElement
  const previousClass = html.className
  const previousUniverse = html.getAttribute('data-universe-theme')
  const previousTheme = localStorage.getItem('theme')
  html.classList.remove('dark')
  html.setAttribute('data-universe-theme', 'cosmos')
  const { wrapper } = await openDocs('/docs', 'en')
  try {
    const page = wrapper.get('.docs-center')
    const toggle = wrapper.get('.theme-switch')
    expect(page.attributes('data-docs-theme')).toBe('light')
    await toggle.trigger('click')
    expect(page.attributes('data-docs-theme')).toBe('dark')
    expect(toggle.attributes('aria-pressed')).toBe('true')
    expect(localStorage.getItem('theme')).toBe('dark')
    await toggle.trigger('click')
    expect(page.attributes('data-docs-theme')).toBe('light')
    expect(localStorage.getItem('theme')).toBe('light')
  } finally {
    wrapper.unmount()
    html.className = previousClass
    if (previousUniverse === null) html.removeAttribute('data-universe-theme')
    else html.setAttribute('data-universe-theme', previousUniverse)
    if (previousTheme === null) localStorage.removeItem('theme')
    else localStorage.setItem('theme', previousTheme)
  }
})
it('Y02 reads real protocol, pricing, media and access requirements in both languages', async () => {
  for (const lang of ['zh', 'en']) {
    const { wrapper, history } = await openDocs('/docs', lang)
    for (const [page, term] of Object.entries({
      authentication: 'x-api-key', models: '/v1/models', streaming: 'message_stop', tools: 'tool_calls',
      'image-generation': '/v1/images/edits', 'video-generation': '/v1/videos', gemini: ':generateContent',
      'manage-keys': '/api/v1/keys', 'key-self-service': '/v1/usage', 'deepseek-ocr': '/v1/tools/ocr'
    })) {
      await history.push('/docs?page=' + page)
      expect(wrapper.find('article').exists(), page).toBe(true)
      expect(wrapper.get('article').text(), page).toContain(term)
    }
    wrapper.unmount()
  }
})
it('Y03 has section permalinks, sequential navigation and a mobile contents drawer', async () => {
  const { wrapper } = await openDocs('/docs?page=models#pricing')
  expect(wrapper.find('a[href="/docs?page=models#pricing"]').exists()).toBe(true)
  expect(wrapper.get('a[rel="prev"]').attributes('href')).toBe('/docs?page=authentication')
  expect(wrapper.get('a[rel="next"]').attributes('href')).toBe('/docs?page=agent-setup')
  expect(wrapper.get('dialog nav.index').text()).toContain('模型与价格')
  wrapper.unmount()
})
it('Y04 searches both languages, recovers from no match and targets sections', async () => {
  const { wrapper } = await openDocs('/docs', 'en')
  const input = wrapper.find('input[type=search]')
  expect(input.exists()).toBe(true)
  for (const [term, link] of [['Gemini','gemini'], ['Grok','video-generation'], ['Codex','agent-setup'], ['usdt','orders#usdt'], ['退避','streaming#stream-errors']]) {
    await input.setValue(term)
    expect(wrapper.find(`dialog a[href*="page=${link}"]`).exists(), term).toBe(true)
  }
  await input.setValue('qzzqzzqzz')
  expect(wrapper.get('.docs-search').text()).toContain('No results')
  await wrapper.get('.docs-search button[aria-label="Clear search"]').trigger('click')
  expect(wrapper.find('.docs-search a').exists()).toBe(true)
  wrapper.unmount()
})
it('keeps arrow navigation and respects input method composition in the shared search field', async () => {
  const { wrapper, history } = await openDocs('/docs', 'en')
  try {
    const input = wrapper.get('input[type=search]')
    expect(wrapper.get('.docs-search label').attributes('for')).toBe(input.attributes('id'))
    await input.setValue('Gemini')
    await input.trigger('keydown', { key: 'ArrowDown' })
    const selected = wrapper.get('.docs-search [aria-current="true"]').attributes('href')
    expect(selected).toBe(wrapper.findAll('.docs-search .results a')[1].attributes('href'))
    await input.trigger('keydown', { key: 'Enter', isComposing: true })
    expect(history.currentRoute.value.fullPath).toBe('/docs')
  } finally {
    wrapper.unmount()
  }
})
it('Y05 separates panel/gateway and syncs language across examples', async () => {
  for (const suffix of ['/v1/', '/v1beta', '/api/v1', '/v1/v1//']) {
    const { wrapper, history } = await openDocs('/docs?page=models', 'zh', 'https://gateway.test/edge' + suffix)
    expect(wrapper.findAll('pre').map(p => p.text()).join('\n')).toContain('https://gateway.test/edge/v1/models')
    expect(wrapper.get('#native-models pre').text()).toContain('https://gateway.test/edge/v1beta/models')
    expect(wrapper.get('#native-models pre').text()).toContain('x-goog-api-key')
    await wrapper.get('#list-models button[data-lang="Python"]').trigger('click')
    expect(wrapper.get('#native-models pre').text()).toContain('os.environ')
    await history.push('/docs?page=manage-keys')
    expect(wrapper.get('pre').text()).toContain(location.origin + '/api/v1/user/profile')
    expect(wrapper.get('pre').text()).toContain('PANEL_TOKEN')
    expect(wrapper.get('pre').text()).not.toContain('API_KEY')
    wrapper.unmount()
  }
})

it('Y06 excludes credentials and unrelated query fields from client bookmarks and examples', async () => {
  const { wrapper, history } = await openDocs('/agent-setup/gemini-cli?key=do-not-propagate&device=desktop', 'zh', 'https://u:pass@gateway.test?secret=bad')
  expect(history.currentRoute.value.fullPath).toBe('/docs?page=agent-setup&agent=gemini-cli&device=desktop')
  await history.push('/docs')
  expect(wrapper.get('pre').text()).toContain(location.origin + '/v1/models')
  expect(wrapper.html()).not.toMatch(/do-not-propagate|gateway\.test|u:pass|secret=bad/)
  wrapper.unmount()
})
it('Y03 toggles the index and offers copyable endpoints and fields', async () => {
  const { wrapper } = await openDocs('/docs?page=messages')
  const group = wrapper.find('.index.rail button')
  expect(group.exists()).toBe(true)
  await group.trigger('click')
  expect(group.attributes('aria-expanded')).toBe('false')
  expect(wrapper.get('article .copy-endpoint').text()).toContain('https://gateway.test/edge/v1/messages')
  expect(wrapper.get('article .field-copy').text()).toContain('model')
  wrapper.unmount()
})

it('Y05 confirms a copy on its own button without covering the mobile header', async () => {
  const { wrapper, history } = await openDocs('/docs?page=messages')
  const writeText = vi.fn().mockResolvedValue(undefined)
  vi.stubGlobal('isSecureContext', true)
  vi.stubGlobal('navigator', { clipboard: { writeText } })
  try {
    const toast = vi.spyOn(useAppStore(), 'showSuccess')
    const endpoint = wrapper.get('article .copy-endpoint')
    await endpoint.trigger('click')
    await flushPromises()
    expect(writeText).toHaveBeenCalledWith('https://gateway.test/edge/v1/messages')
    expect(toast).not.toHaveBeenCalled()
    expect(endpoint.attributes('data-copied')).toBe('true')
    expect(wrapper.get('.field-copy').attributes('data-copied')).toBeUndefined()
    await history.push('/docs?page=models')
    await flushPromises()
    expect(wrapper.find('[data-copied]').exists()).toBe(false)
  } finally {
    vi.unstubAllGlobals()
    wrapper.unmount()
  }
})
it('Y03 never leaves a smooth restoration in flight across back/forward anchors', async () => {
  const list = router.resolve('/docs?page=models')
  const section = router.resolve('/docs?page=models#pricing')
  const position = { top: 18, left: 0 }
  const scroll = router.options.scrollBehavior!
  expect(await scroll(list, section, position)).toEqual({ ...position, behavior: 'instant' })
  expect(await scroll(list, section, null)).toEqual({ top: 0, behavior: 'instant' })
  expect(await scroll(section, list, null)).toBe(false)
  expect(await scroll(router.resolve('/login'), list, position)).toEqual(position)
})
