import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { mount, type DOMWrapper } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import ChannelMonitorV3Timeline from '../ChannelMonitorV3Timeline.vue'

// The axis under this component reads "past → now", so the newest bucket has to
// sit flush against the right edge. Padding missing slots on the right (the old
// behaviour) put the newest bar in the middle of the card as soon as a channel
// had fewer filled buckets than the window length.
//
// 18/24/14/30 fixed slots also mean the component must distinguish three states:
// real failure, a materialised bucket with 0 samples, and an absent history slot.

const i18n = createI18n({
  legacy: false,
  locale: 'zh-CN',
  messages: {
    'zh-CN': {
      monitorCommon: { history60pts: '{n} 格', nextUpdateIn: '{n} 秒', past: 'past', now: 'now' },
      channelMonitorV3: {
        timelineTooltip: '{time} {availability} {cache} {ttft}',
        timelineNoSamples: '{time} 无样本',
        emptySlot: '无记录',
      },
    },
  },
})

type BucketOptions = {
  state?: 'healthy' | 'warning' | 'critical' | 'unknown'
  requestCount?: number
  errorRate?: number
  cacheRate?: number | null
  cacheRateKnown?: boolean
  source?: 'real' | 'probe'
}

function bucket(offsetMinutes: number, options: BucketOptions = {}) {
  const state = options.state ?? 'healthy'
  const requestCount = options.requestCount ?? 10
  const errorRate = options.errorRate ?? 0
  return {
    bucket_start: new Date(Date.UTC(2026, 10, 7, 10, offsetMinutes, 0)).toISOString(),
    source: options.source ?? 'real',
    health: { overall: state },
    metrics: {
      request_count: requestCount,
      success_requests: Math.round(requestCount * (1 - errorRate)),
      error_requests: Math.round(requestCount * errorRate),
      error_rate: errorRate,
      cache_rate: options.cacheRate === undefined ? 0.5 : options.cacheRate,
      cache_rate_known: options.cacheRateKnown ?? true,
      ttft: { p50_ms: requestCount > 0 && errorRate < 1 ? 200 : null },
    },
  }
}

function mountTimeline(buckets: ReturnType<typeof bucket>[], length: number) {
  return mount(ChannelMonitorV3Timeline, {
    props: { buckets, length, countdownSeconds: 60 },
    global: { plugins: [i18n] },
  })
}

function slots(wrapper: ReturnType<typeof mountTimeline>): DOMWrapper<Element>[] {
  return wrapper.findAll('.v3-bar-slot')
}

function slotKeys(wrapper: ReturnType<typeof mountTimeline>): string[] {
  return slots(wrapper).map(slot => slot.find('.v3-bar-hitbox').attributes('aria-label') ?? '')
}

describe('ChannelMonitorV3Timeline bucket alignment', () => {
  it('renders 18 slots by default and marks missing past slots as explicit empty slots', () => {
    const wrapper = mountTimeline([bucket(0), bucket(5), bucket(10)] as never, 18)
    const all = slots(wrapper)
    expect(wrapper.get('.v3-timeline-bars').attributes('data-timeline-length')).toBe('18')
    expect(all).toHaveLength(18)

    // 15 个缺历史空位在左侧，显式「无记录」，不是 100% 成功柱，也不是「-」。
    const empty = all.filter((slot: DOMWrapper<Element>) => slot.attributes('data-state') === 'empty')
    expect(empty).toHaveLength(15)
    expect(empty.every((slot: DOMWrapper<Element>) => slot.find('.v3-bar-hitbox').attributes('aria-label') === '无记录')).toBe(true)
    expect(empty.every((slot: DOMWrapper<Element>) => slot.find('.v3-soft-glass-bar').classes().includes('v3-bar-empty'))).toBe(true)
    // 3 根真实桶按时间顺序贴着右边缘。
    expect(all.slice(-3).map(slot => slot.attributes('data-state'))).toEqual(['healthy', 'healthy', 'healthy'])
    expect(all.slice(-3).map(slot => slot.attributes('data-bucket-start'))).toEqual([
      bucket(0).bucket_start,
      bucket(5).bucket_start,
      bucket(10).bucket_start,
    ])
  })

  it.each([
    [16, 2, 16],
    [17, 1, 17],
    [18, 0, 18],
    [19, 0, 18],
  ])('handles %i real buckets -> %i empty slots and %i valid bars', (count: number, emptyCount: number, validCount: number) => {
    const buckets = Array.from({ length: count }, (_, i) => bucket(i * 5))
    const wrapper = mountTimeline(buckets, 18)
    const all = slots(wrapper)
    expect(all).toHaveLength(18)
    expect(all.filter((slot: DOMWrapper<Element>) => slot.attributes('data-state') === 'empty')).toHaveLength(emptyCount)
    expect(all.filter((slot: DOMWrapper<Element>) => slot.attributes('data-state') !== 'empty')).toHaveLength(validCount)
    // 多于 18 条时只保留最新的 18 条，最右仍是最后一条。
    expect(all.at(-1)!.attributes('data-bucket-start')).toBe(buckets[count - 1].bucket_start)
    if (count > 18) {
      expect(all[0].attributes('data-bucket-start')).toBe(buckets[count - 18].bucket_start)
    }
  })

  it('fills every slot when buckets already match the window length', () => {
    const buckets = Array.from({ length: 18 }, (_, i) => bucket(i * 5))
    const wrapper = mountTimeline(buckets, 18)
    const all = slots(wrapper)
    expect(all.every((slot: DOMWrapper<Element>) => slot.attributes('data-state') === 'healthy')).toBe(true)
    expect(slotKeys(wrapper).every(label => label.includes('%'))).toBe(true)
  })

  it('trims to the newest buckets when more are supplied than the window', () => {
    const buckets = Array.from({ length: 10 }, (_, i) => bucket(i * 5))
    const wrapper = mountTimeline(buckets, 3)
    const all = slots(wrapper)
    expect(all).toHaveLength(3)
    expect(all.map((slot: DOMWrapper<Element>) => slot.attributes('data-bucket-start'))).toEqual([
      bucket(35).bucket_start,
      bucket(40).bucket_start,
      bucket(45).bucket_start,
    ])
  })

  it('keeps a real failed probe bucket visible as a critical black bar with 0.0% availability', () => {
    const failed = bucket(30, {
      state: 'critical', requestCount: 1, errorRate: 1, cacheRate: null, cacheRateKnown: false, source: 'probe',
    })
    const wrapper = mountTimeline([failed], 1)
    const slot = slots(wrapper)[0]
    expect(slot.attributes('data-state')).toBe('critical')
    expect(slot.attributes('data-sample-count')).toBe('1')
    const bar = slot.get('.v3-soft-glass-bar')
    // <30% 的可用率配色仍是黑色（深/浅模式不同 class），没有为了可见性改成别的颜色。
    expect(bar.classes()).toContain('bg-gray-950')
    expect(bar.classes()).toContain('dark:bg-black')
    // 暗色模式靠描边提可见性，颜色本身未变。
    expect(bar.classes()).toContain('v3-bar-threshold-black')
    const label = slot.get('.v3-bar-hitbox').attributes('aria-label') ?? ''
    expect(label).toContain('0.00%')
    expect(label).toContain('—')
    // 真实失败样本的 tooltip 不能伪装成无样本或空位。
    expect(label).not.toContain('无样本')
    expect(label).not.toBe('无记录')
  })

  it('classifies a zero-sample bucket as no-samples, never as 100% success', () => {
    const noSamples = bucket(15, {
      state: 'unknown', requestCount: 0, errorRate: 0, cacheRate: null, cacheRateKnown: false,
    })
    const wrapper = mountTimeline([bucket(10), noSamples] as never, 2)
    const all = slots(wrapper)
    const slot = all[1]
    expect(slot.attributes('data-state')).toBe('no-samples')
    expect(slot.attributes('data-sample-count')).toBe('0')
    const label = slot.get('.v3-bar-hitbox').attributes('aria-label') ?? ''
    expect(label).toContain('无样本')
    expect(label).not.toContain('%')
    const bar = slot.get('.v3-soft-glass-bar')
    expect(bar.classes()).toContain('v3-bar-no-samples')
    expect(bar.classes()).toContain('v3-bar-unknown')
    expect(bar.classes()).not.toContain('bg-emerald-500')
    // Cosmos 主题会把 bg-gray-* / dark:bg-dark-* 中性 utility 拍平成卡片底色，
    // 所以零样本柱的填充必须由组件自有 class 提供，不能再带中性 utility。
    expect(bar.classes()).not.toContain('bg-gray-300')
    expect(bar.classes()).not.toContain('dark:bg-dark-600')
    // 真正的失败桶仍保留 critical 状态，两者可区分。
    expect(all[0].attributes('data-state')).toBe('healthy')
  })

  it('gives a sampled-but-unknown bucket the same component-owned visible fill', () => {
    const unknown = bucket(15, { state: 'unknown', requestCount: 4, errorRate: 0.25 })
    const wrapper = mountTimeline([unknown], 1)
    const slot = slots(wrapper)[0]
    expect(slot.attributes('data-state')).toBe('unknown')
    const bar = slot.get('.v3-soft-glass-bar')
    expect(bar.classes()).toContain('v3-bar-unknown')
    expect(bar.classes()).not.toContain('bg-gray-300')
    expect(bar.classes()).not.toContain('dark:bg-dark-600')
    expect(bar.classes()).not.toContain('v3-bar-threshold-black')
  })

  it('declares the no-samples/unknown fill in scoped CSS rather than a neutral utility', () => {
    const src = readFileSync(resolve(__dirname, '../ChannelMonitorV3Timeline.vue'), 'utf8')
    expect(src).toContain('.v3-soft-glass-bar.v3-bar-unknown')
    expect(src).toMatch(/\.v3-soft-glass-bar\.v3-bar-unknown\s*\{[^}]*background-color:\s*rgb\(148 163 184 \/ 0\.85\)/)
    // 零样本柱仍使用 30% 高度（20px 轨道下 6px），不再退回 3px 细线。
    expect(src).toMatch(/unknown:\s*\{\s*colorClass:\s*'v3-bar-unknown',\s*heightPct:\s*30\s*\}/)
  })

  it('keeps a timed gap in place and displays an unknown no-sample marker', () => {
    const gap = bucket(5, { state: 'unknown', requestCount: 0, errorRate: 0, cacheRate: null, cacheRateKnown: false })
    const wrapper = mountTimeline([bucket(0), gap, bucket(10)], 3)
    const all = slots(wrapper)
    expect(all).toHaveLength(3)
    expect(all[1].attributes('data-state')).toBe('no-samples')
    const labels = slotKeys(wrapper)
    expect(labels[0]).toContain('100.0%')
    expect(labels[1]).toContain('无样本')
    expect(labels[1]).not.toContain('%')
    expect(labels[2]).toContain('100.0%')
  })

  it('keeps a graded bucket healthy when a viewer receives redacted zero counters', () => {
    // The visitor API zeroes request_count/success/error during redaction but keeps health.
    const redacted = bucket(15, { state: 'healthy', requestCount: 0, errorRate: 0, cacheRate: 0.4, cacheRateKnown: true })
    const wrapper = mountTimeline([bucket(10), redacted], 2)
    const all = slots(wrapper)
    expect(all[1].attributes('data-state')).toBe('healthy')
    const label = all[1].get('.v3-bar-hitbox').attributes('aria-label') ?? ''
    expect(label).toContain('100.0%')
    expect(label).not.toContain('无样本')
  })

  it('does not disclose whether a bucket came from real traffic or a probe', () => {
    const wrapper = mountTimeline([
      bucket(0, { source: 'probe', state: 'healthy' }),
      bucket(5, { source: 'probe', state: 'critical', requestCount: 1, errorRate: 1 }),
      bucket(10, { source: 'real', state: 'healthy' }),
    ] as never, 3)
    const html = wrapper.html().toLowerCase()
    expect(html).not.toContain('probe')
    expect(html).not.toContain('探针')
    const labels = slotKeys(wrapper).join(' ')
    expect(labels).not.toContain('探针')
    expect(labels).not.toContain('probe')
  })
})
