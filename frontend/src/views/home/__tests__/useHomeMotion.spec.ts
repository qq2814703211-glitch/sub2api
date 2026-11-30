import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest'
import { defineComponent, h, nextTick } from 'vue'
import { enableAutoUnmount, mount } from '@vue/test-utils'

import { setHomeMotionPaused, useCountUp, useReveal } from '../useHomeMotion'
import SectionReveal from '../SectionReveal.vue'

enableAutoUnmount(afterEach)

const revealHost = defineComponent({
  setup() {
    const { target, revealed } = useReveal<HTMLDivElement>()
    return { target, revealed }
  },
  render() {
    return h('div', { ref: 'target' }, this.revealed ? 'shown' : 'hidden')
  },
})

const countHost = defineComponent({
  props: { end: { type: Number, required: true } },
  setup(props) {
    const { target, display } = useCountUp(props.end)
    return { target, display }
  },
  render() {
    return h('span', { ref: 'target' }, this.display)
  },
})

function installIntersectionObserver() {
  const callbacks: Array<(entries: Array<{ isIntersecting: boolean }>) => void> = []

  class Observer {
    constructor(callback: (entries: Array<{ isIntersecting: boolean }>) => void) {
      callbacks.push(callback)
    }
    observe = vi.fn()
    disconnect = vi.fn()
    unobserve = vi.fn()
  }

  vi.stubGlobal('IntersectionObserver', Observer)

  return {
    intersectAll: async () => {
      callbacks.forEach((callback) => callback([{ isIntersecting: true }]))
      await nextTick()
    },
  }
}

function settle(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

describe('useHomeMotion', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    setHomeMotionPaused(false)
    vi.spyOn(window, 'matchMedia').mockReturnValue({ matches: false } as MediaQueryList)
  })

  afterEach(() => {
    setHomeMotionPaused(false)
    vi.unstubAllGlobals()
  })

  it('shows the final value immediately when homepage motion is explicitly paused', () => {
    setHomeMotionPaused(true)

    const wrapper = mount(countHost, { props: { end: 1234 } })

    expect(wrapper.text()).toBe('1,234')
  })

  it('keeps count-up active even when OS prefers-reduced-motion matches unless paused', async () => {
    vi.spyOn(window, 'matchMedia').mockReturnValue({ matches: true } as MediaQueryList)
    const { intersectAll } = installIntersectionObserver()

    const wrapper = mount(countHost, { props: { end: 500 } })
    expect(wrapper.text()).toBe('0')

    await intersectAll()
    await settle(1200)

    expect(wrapper.text()).toBe('500')
  })

  it('shows the final value immediately when there is no IntersectionObserver', async () => {
    vi.stubGlobal('IntersectionObserver', undefined)

    const wrapper = mount(countHost, { props: { end: 42 } })
    await nextTick()

    expect(wrapper.text()).toBe('42')
  })

  it('keeps the revealed boolean compatible when homepage motion is paused', () => {
    setHomeMotionPaused(true)
    expect(mount(revealHost).text()).toBe('shown')
  })
})

describe('scroll-driven SectionReveal', () => {
  let layoutTop: number
  let height: number
  let frames: Map<number, FrameRequestCallback>
  let requestFrame: ReturnType<typeof vi.fn>
  let cancelFrame: ReturnType<typeof vi.fn>

  async function flushFrame() {
    const pending = [...frames.values()]
    frames.clear()
    pending.forEach((callback) => callback(performance.now()))
    await nextTick()
  }

  async function scrollTo(y: number) {
    vi.stubGlobal('scrollY', y)
    window.dispatchEvent(new Event('scroll'))
    await flushFrame()
  }

  function reveal(delay = 0) {
    return mount(SectionReveal, {
      attachTo: document.body,
      props: delay ? { delay } : undefined,
      attrs: { class: 'h-full md:col-span-2', 'data-test': 'card' },
      slots: { default: () => h('button', { type: 'button' }, 'Action') },
    })
  }

  beforeEach(() => {
    setHomeMotionPaused(false)
    installIntersectionObserver()
    layoutTop = 1200
    height = 300
    frames = new Map()
    let frameId = 0
    requestFrame = vi.fn((callback: FrameRequestCallback) => {
      frames.set(++frameId, callback)
      return frameId
    })
    cancelFrame = vi.fn((id: number) => frames.delete(id))
    vi.stubGlobal('requestAnimationFrame', requestFrame)
    vi.stubGlobal('cancelAnimationFrame', cancelFrame)
    vi.stubGlobal('innerHeight', 1000)
    vi.stubGlobal('scrollY', 0)
    vi.spyOn(HTMLElement.prototype, 'offsetTop', 'get').mockImplementation(function () {
      return (this as HTMLElement).hasAttribute('data-test') ? layoutTop : 0
    })
    vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockImplementation(() => height)
  })

  afterEach(() => {
    setHomeMotionPaused(false)
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    document.body.replaceChildren()
  })

  it('maps the entrance range to eased intermediate progress and reverses at the same positions', async () => {
    const wrapper = reveal()
    await nextTick()
    const element = wrapper.element as HTMLElement
    expect(element.style.opacity).toBe('0')
    expect(element.style.transform).toBe('translateY(36px) scale(0.97)')

    // top = 1200 - 400 = 800: halfway through 94% (940) -> 66% (660), eased(0.5) = 0.875
    await scrollTo(400)
    expect(Number(element.style.opacity)).toBeCloseTo(0.875, 3)
    expect(element.style.willChange).toBe('opacity, transform')
    const middle = element.style.cssText
    expect(frames.size).toBe(0)
    await flushFrame()
    expect(element.style.cssText).toBe(middle)

    await scrollTo(600)
    expect(element.style.opacity).toBe('1')
    expect(element.style.transform).toBe('none')
    expect(element.style.willChange).toBe('')
    await scrollTo(1800)
    expect(element.style.opacity).toBe('1')
    await scrollTo(400)
    expect(element.style.cssText).toBe(middle)
    await scrollTo(250)
    expect(element.style.opacity).toBe('0')
  })

  it('preserves single-root class/height/grid inheritance without layout writes', async () => {
    const wrapper = reveal()
    await scrollTo(400)
    expect(wrapper.classes()).toEqual(['h-full', 'md:col-span-2'])
    expect(wrapper.element.children).toHaveLength(1)
    expect(wrapper.element.firstElementChild?.tagName).toBe('BUTTON')
    const style = (wrapper.element as HTMLElement).style
    expect([style.height, style.margin, style.top, style.transition, style.filter]).toEqual(['', '', '', '', ''])
  })

  it('shows a tall mobile hero immediately and keeps its initial visible segment readable', async () => {
    vi.stubGlobal('innerHeight', 844)
    layoutTop = 40
    height = 1600
    const wrapper = reveal(200)
    await nextTick()
    expect((wrapper.element as HTMLElement).style.opacity).toBe('1')
    await scrollTo(300)
    await scrollTo(0)
    expect((wrapper.element as HTMLElement).style.opacity).toBe('1')
  })

  it('turns delay into bounded spatial stagger without any reveal timer', async () => {
    const wrapper = reveal(100)
    await scrollTo(400)
    const staggered = Number((wrapper.element as HTMLElement).style.opacity)
    expect(staggered).toBeGreaterThan(0)
    expect(staggered).toBeLessThan(0.875)
    await scrollTo(600)
    expect((wrapper.element as HTMLElement).style.opacity).toBe('1')
  })

  it('responds to explicit motion pause immediately and resumes smoothly', async () => {
    const wrapper = reveal()
    await scrollTo(400)
    expect(Number((wrapper.element as HTMLElement).style.opacity)).toBeLessThan(1)

    setHomeMotionPaused(true)
    await nextTick()
    expect((wrapper.element as HTMLElement).style.opacity).toBe('1')
    expect((wrapper.element as HTMLElement).style.transform).toBe('none')

    setHomeMotionPaused(false)
    await flushFrame()
    expect(Number((wrapper.element as HTMLElement).style.opacity)).toBeLessThan(1)
  })

  it('exposes focusin targets synchronously and shares one passive scroll listener', async () => {
    const add = vi.spyOn(window, 'addEventListener')
    const remove = vi.spyOn(window, 'removeEventListener')
    const first = reveal()
    const second = reveal()
    const scrollCalls = add.mock.calls.filter(([type]) => type === 'scroll')
    expect(scrollCalls).toHaveLength(1)
    expect(scrollCalls[0]?.[2]).toEqual({ passive: true })

    first.get('button').element.dispatchEvent(new FocusEvent('focusin', { bubbles: true }))
    expect((first.element as HTMLElement).style.opacity).toBe('1')

    first.unmount()
    expect(remove.mock.calls.filter(([type]) => type === 'scroll')).toHaveLength(0)
    second.unmount()
    expect(remove.mock.calls.filter(([type]) => type === 'scroll')).toHaveLength(1)
  })
})
