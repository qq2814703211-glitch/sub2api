import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { HealthState, MonitorMatrixBucket, MonitorMatrixRow } from '@/api/channelMonitorV2'
import ChannelMonitorV3Card from '../ChannelMonitorV3Card.vue'

const i18n = createI18n({
  legacy: false,
  locale: 'en',
  messages: {
    en: {
      channelMonitorV3: {
        cacheRate: 'Cache rate', successRate: 'Availability', ttft: 'First token',
        userRate: 'Your rate', unknown: 'Low sample', sampleTime: 'Sample {time}',
        timelineTooltip: '{time} {availability} {cache} {ttft}', timelineNoSamples: '{time} No samples',
      },
      monitorCommon: {
        providers: { openai: 'OpenAI' }, history60pts: '{n}', nextUpdateIn: '{n}', past: 'Past', now: 'Now',
      },
    },
  },
})

function bucket(minute: number, overall: HealthState, errorRate = 0, cacheRate?: number, ttft?: number): MonitorMatrixBucket {
  return {
    bucket_start: new Date(Date.UTC(2026, 11, 28, 1, minute)).toISOString(),
    health: { overall, error_rate: overall, ttft: ttft == null ? 'unknown' : 'healthy', minimum_sample: 1 },
    metrics: {
      // The viewer API keeps rates and percentiles while clearing all counts.
      request_count: 0, success_requests: 0, error_requests: 0, token_count: 0,
      rpm: 0, tpm: 0, error_rate: errorRate, cache_rate: cacheRate ?? 0,
      cache_rate_known: cacheRate !== undefined, cache_rate_numerator: 0, cache_rate_denominator: 0,
      ttft: { sample_count: 0, p50_ms: ttft ?? null, avg_ms: ttft ?? null },
      duration: { sample_count: 0, p50_ms: null, avg_ms: null },
    },
  }
}

function mountCard(buckets: MonitorMatrixBucket[]) {
  const { metrics, health } = bucket(0, 'unknown')
  const row: MonitorMatrixRow = { group_id: 7, group_name: 'Example', platform: 'openai', buckets, metrics, health }
  return mount(ChannelMonitorV3Card, {
    props: { row, countdownSeconds: 60, timelineLength: buckets.length, userRateMultiplier: 1 },
    global: { plugins: [i18n], stubs: { ProviderIcon: true } },
  })
}

describe('ChannelMonitorV3Card sample selection', () => {
  it('shows the latest measured bucket while the current timeline slot has no sample', () => {
    const older = bucket(40, 'healthy', 0, 0.2, 150)
    const measured = bucket(45, 'healthy', 0, 0.4, 230)
    const empty = bucket(50, 'unknown')
    const card = mountCard([empty, older, measured])

    const headline = card.get('.channel-signal-card__metrics').text()
    expect(headline).toContain('40.0%')
    expect(headline).toContain('100.0%')
    expect(headline).toContain('230ms')
    expect(card.get('time').attributes('datetime')).toBe(measured.bucket_start)
    expect(card.find('[data-testid="channel-status-sample-badge"]').exists()).toBe(false)
    expect(card.findAll('.v3-bar-slot').at(-1)?.attributes('data-state')).toBe('no-samples')
  })

  it('shows an observed failure without borrowing a previously measured first token', () => {
    const measured = bucket(40, 'healthy', 0, 0.4, 230)
    const failed = bucket(45, 'critical', 1)
    const card = mountCard([measured, failed, bucket(50, 'unknown')])

    const headline = card.findAll('.channel-signal-card__metric').map(metric => metric.text())
    expect(headline).toEqual(['Cache rate—', 'Availability0.00%', 'First token-'])
    expect(card.get('time').attributes('datetime')).toBe(failed.bucket_start)
  })

  it('shows unknown metrics where the entire window has no sample', () => {
    const card = mountCard([bucket(50, 'unknown')])

    const headline = card.findAll('.channel-signal-card__metric').map(metric => metric.text())
    expect(headline).toEqual(['Cache rate—', 'Availability—', 'First token-'])
    expect(card.find('time').exists()).toBe(false)
    expect(card.get('[data-testid="channel-status-sample-badge"]').text()).toBe('Low sample')
  })
})
