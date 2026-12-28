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
  { id: 'status', text: 'Status', icon: '', action: 'link', url: '/status', title: '', content: '', content_format: 'markdown' },
]

const overflow = 'button[aria-controls]'
const inline = 'ul:not(.header-actions-menu) [data-header-button-id]'

function mockLayout(available: number) {
  const widths = new Map([['QQ', 52], ['WeChat', 83.25], [longText, 96], ['Status', 59]])
  let container: Element
  let row: Element
  let onResize: ResizeObserverCallback
  vi.stubGlobal('ResizeObserver', class {
    constructor(callback: ResizeObserverCallback) { onResize = callback }
    observe(element: Element) {
      if (element.matches('.justify-end')) container = element
      if (element.matches('.w-max')) row = element
    }
    disconnect() {}
  })
  // jsdom has no CSS layout. Emulate the fractional CSS pixels the browser reports.
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    if (this === container || this.matches('.justify-end')) return DOMRect.fromRect({ width: available })
    return DOMRect.fromRect({ width: widths.get(this.textContent ?? '') ?? 36 })
  })
  const getComputedStyle = window.getComputedStyle
  vi.spyOn(window, 'getComputedStyle').mockImplementation(element => {
    const style = getComputedStyle(element)
    if (element === row || element.matches('.w-max')) style.columnGap = '4px'
    return style
  })
  return {
    resize(width: number) {
      available = width
      onResize([], {} as ResizeObserver)
    },
    setButtonWidth(label: string, width: number) {
      widths.set(label, width)
      onResize([], {} as ResizeObserver)
    },
  }
}

function mountButtons(buttons: CustomHeaderButton[] = links) {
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
afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('custom header buttons', () => {
  it('shows all four at the exact width they need and moves only the remainder into more', async () => {
    const layout = mockLayout(302.25)
    const wrapper = mountButtons()
    await flushPromises()
    expect(wrapper.findAll(inline).map(link => link.text())).toEqual(['QQ', 'WeChat', longText, 'Status'])
    expect(wrapper.find(overflow).exists()).toBe(false)
    expect(wrapper.get('a[target="_blank"]').attributes()).toMatchObject({
      href: 'https://example.org/qq',
      rel: 'noopener noreferrer',
    })
    expect(wrapper.get('svg.tabler-icon-brand-qq').attributes('aria-hidden')).toBe('true')
    expect(wrapper.get('svg.tabler-icon-brand-wechat').attributes('aria-hidden')).toBe('true')
    layout.resize(302.234375)
    await flushPromises()
    expect(wrapper.findAll(inline).map(link => link.text())).toEqual(['QQ', 'WeChat', longText])
    layout.resize(179.25)
    await flushPromises()
    expect(wrapper.findAll(inline).map(link => link.text())).toEqual(['QQ', 'WeChat'])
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

  it('responds to rendered label widths and preserves keyboard focus as shortcuts move', async () => {
    const layout = mockLayout(220)
    const wrapper = mountButtons(links.slice(0, 3))
    await flushPromises()
    const wechat = '[data-header-button-id="wechat"]'
    wrapper.get(wechat).element.focus()
    layout.setButtonWidth('WeChat', 124.25)
    await flushPromises()
    expect(wrapper.findAll(inline).map(link => link.text())).toEqual(['QQ'])
    const trigger = wrapper.get(overflow)
    expect(document.activeElement).toBe(trigger.element)
    await trigger.trigger('click')
    expect(trigger.attributes('aria-expanded')).toBe('true')
    wrapper.get(wechat).element.focus()
    layout.resize(400)
    await flushPromises()
    expect(wrapper.find(overflow).exists()).toBe(false)
    expect(document.activeElement).toBe(wrapper.get(wechat).element)
  })

  it('uses a single overflow control when no shortcut fits beside it and restores dialog focus', async () => {
    mockLayout(70)
    const wrapper = mountButtons()
    await flushPromises()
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

  it('shows a single shortcut whenever it fits and omits untrusted destinations', async () => {
    mockLayout(96)
    const wrapper = mountButtons([
      links[2],
      ...['javascript:void(0)', '//example.org', '/\\example.org', '/%2fexample.org'].map((url, index) => ({
        ...links[0], id: String(index), url,
      })),
    ])
    await flushPromises()
    expect(wrapper.find(overflow).exists()).toBe(false)
    expect(wrapper.findAll('a')).toHaveLength(1)
    expect(wrapper.get('a').attributes('title')).toBe(longText)
  })

  it('uses uploaded icons inline and in more with built-in fallback', async () => {
    const iconUrl = '/api/v1/announcements/images/' + 'a'.repeat(64) + '.png'
    const layout = mockLayout(400)
    const wrapper = mountButtons(links.map(button => button.id === 'status' || button.id === 'qq'
      ? { ...button, icon_url: iconUrl }
      : button.id === 'telegram' ? { ...button, icon_url: 'https://example.org/pixel.png' } : button))
    await flushPromises()
    const qq = wrapper.get('[data-header-button-id="qq"]')
    expect(qq.get('img').attributes()).toMatchObject({ src: iconUrl, alt: '', width: '16', height: '16' })
    expect(qq.find('svg.tabler-icon-brand-qq').exists()).toBe(false)
    expect(wrapper.get('[data-header-button-id="telegram"]').find('img').exists()).toBe(false)
    await qq.get('img').trigger('error')
    expect(qq.find('img').exists()).toBe(false)
    expect(qq.find('svg.tabler-icon-brand-qq').exists()).toBe(true)

    layout.resize(86)
    await flushPromises()
    await wrapper.get(overflow).trigger('click')
    expect(wrapper.get('.header-actions-menu [data-header-button-id="status"] img').attributes('src')).toBe(iconUrl)
  })
})
