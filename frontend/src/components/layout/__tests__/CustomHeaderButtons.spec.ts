import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import CustomHeaderButtons from '../CustomHeaderButtons.vue'
import type { CustomHeaderButton } from '@/types'

const longText = 'A helpful link with a label that is longer than the header can fit'
const links: CustomHeaderButton[] = [
  { id: 'qq', text: 'QQ', icon: 'qq', action: 'link', url: 'https://example.org/qq', title: '', content: '', content_format: 'markdown' },
  { id: 'wechat', text: 'WeChat', icon: 'wechat', action: 'dialog', url: '', title: 'Join us on WeChat', content: '<p><strong>Scan with WeChat</strong></p>', content_format: 'html' },
  { id: 'telegram', text: longText, icon: 'telegram', action: 'link', url: '/help?from=header#telegram', title: '', content: '', content_format: 'markdown' },
]

const overflow = 'button[aria-controls]'

function mountButtons(buttons: CustomHeaderButton[] = links, desktop = false) {
  const matchMedia = window.matchMedia
  vi.spyOn(window, 'matchMedia').mockImplementation(query => ({
    ...matchMedia(query),
    matches: desktop,
  }))
  const i18n = createI18n({ legacy: false, locale: 'en', messages: {
    en: { nav: { headerActions: 'Header shortcuts', moreHeaderActions: 'More shortcuts' } },
  } })
  return mount(CustomHeaderButtons, {
    attachTo: document.body,
    props: { buttons },
    global: { plugins: [i18n], stubs: { Transition: true } },
  })
}

enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())

describe('custom header buttons', () => {
  it('keeps the first two shortcuts inline on desktop and shows the full overflow text', async () => {
    const wrapper = mountButtons(links, true)
    expect(wrapper.get('a[target="_blank"]').attributes()).toMatchObject({
      href: 'https://example.org/qq',
      rel: 'noopener noreferrer',
    })
    expect(wrapper.get('svg.tabler-icon-brand-qq').attributes('aria-hidden')).toBe('true')
    expect(wrapper.get('svg.tabler-icon-brand-wechat').attributes('aria-hidden')).toBe('true')
    const trigger = wrapper.get(overflow)
    const menu = wrapper.get('#' + trigger.attributes('aria-controls'))
    expect(menu.isVisible()).toBe(false)
    await trigger.trigger('click')
    expect(trigger.attributes('aria-expanded')).toBe('true')
    expect(menu.isVisible()).toBe(true)
    const localLink = menu.get('a')
    expect(localLink.text()).toBe(longText)
    expect(localLink.attributes('href')).toBe('/help?from=header#telegram')
    expect(localLink.attributes('target')).toBeUndefined()
    expect(localLink.get('svg.tabler-icon-brand-telegram').attributes('aria-hidden')).toBe('true')
  })

  it('uses a single overflow control on compact screens and returns focus after closing a rich dialog', async () => {
    const wrapper = mountButtons()
    const trigger = wrapper.get(overflow)
    expect(trigger.attributes('aria-label')).toBe('More shortcuts')
    expect(wrapper.findAll('ul')).toHaveLength(1)
    await trigger.trigger('click')
    const dialogEntry = wrapper.get('[aria-haspopup="dialog"]')
    await dialogEntry.trigger('click')
    await flushPromises()
    const dialog = document.body.querySelector<HTMLElement>('[role="dialog"]')!
    expect(dialog.querySelector('h3')?.textContent?.trim()).toBe('Join us on WeChat')
    expect(dialog.querySelector('strong')?.textContent).toBe('Scan with WeChat')
    expect(trigger.attributes('aria-expanded')).toBe('false')
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    await flushPromises()
    expect(document.body.querySelector('[role="dialog"]')).toBeNull()
    expect(document.activeElement).toBe(trigger.element)
  })

  it('keeps one shortcut inline on a narrow screen and omits untrusted destinations', () => {
    const wrapper = mountButtons([
      links[2],
      ...['javascript:void(0)', '//example.org', '/\\example.org', '/%2fexample.org'].map((url, index) => ({
        ...links[0], id: String(index), url,
      })),
    ])
    expect(wrapper.find(overflow).exists()).toBe(false)
    expect(wrapper.findAll('a')).toHaveLength(1)
    expect(wrapper.get('a').attributes('title')).toBe(longText)
  })
})
