import { beforeEach, describe, expect, it, vi } from 'vitest'

import { apiClient } from '../../client'
import { getCnyOfficialConfig, getStatus, updateCnyOfficialConfig } from '../modelPricingSync'
import type { ModelPricingSyncStatus, PricingCnyOfficialUpdate } from '../modelPricingSync'

vi.mock('../../client', () => ({ apiClient: { get: vi.fn(), put: vi.fn() } }))

const configEndpoint = '/admin/model-pricing-sync/cny-official'
const config = {
  enabled: true,
  source_url: 'https://example.test/prices.json',
  revision: 'rev-1',
  manual_overrides: {
    workdays: {
      input: 1,
      time_windows: [
        {
          timezone: 'Asia/Shanghai',
          weekdays: [1, 2, 3, 4, 5],
          start: '09:00',
          end: '18:00',
          exclude_cn_holidays: true,
          multiplier: 1.5
        },
        {
          timezone: 'Asia/Shanghai',
          weekdays: [0],
          start: '22:00',
          end: '02:00',
          exclude_cn_holidays: false,
          multiplier: 0.5
        },
        { timezone: 'America/New_York', start: '23:00', end: '24:00', multiplier: 2 }
      ]
    },
    legacy: { input: 1 }
  }
} satisfies PricingCnyOfficialUpdate

beforeEach(() => vi.resetAllMocks())

describe('manual pricing windows', () => {
  it.each([
    { format: 'an object', payload: config },
    { format: 'a JSON string', payload: JSON.stringify(config) }
  ])('preserves windows on read and write when the response is $format', async ({ payload }) => {
    vi.mocked(apiClient.get).mockResolvedValueOnce({ data: payload })
    vi.mocked(apiClient.put).mockResolvedValueOnce({ data: payload })

    const loaded = await getCnyOfficialConfig()
    expect(apiClient.get).toHaveBeenCalledWith(configEndpoint)
    expect(loaded).toEqual(config)
    expect(loaded.manual_overrides.legacy).not.toHaveProperty('time_windows')
    expect(await updateCnyOfficialConfig(loaded)).toEqual(config)
    expect(apiClient.put).toHaveBeenCalledWith(configEndpoint, config)
  })

  it('sends an explicit empty array to clear the configured windows', async () => {
    const cleared = {
      ...config,
      manual_overrides: { ...config.manual_overrides, workdays: { input: 1, time_windows: [] } }
    }
    vi.mocked(apiClient.put).mockResolvedValueOnce({ data: cleared })

    expect(await updateCnyOfficialConfig(cleared)).toEqual(cleared)
    expect(apiClient.put).toHaveBeenCalledWith(configEndpoint, cleared)
  })
})

describe('current pricing status', () => {
  it('preserves the evaluation timestamp, selected rates, and per-model errors', async () => {
    const status: ModelPricingSyncStatus = {
      enabled: true,
      pricing_v2: {
        active_revision: 'rev-1',
        models: {},
        evaluated_at: '2026-12-28T03:00:00Z',
        current_prices: {
          workdays: {
            window_index: 0,
            rates: { input_cost_per_token: 0.0000015, cache_read_input_token_cost: null },
            valid_until: '2026-12-28T10:00:00Z'
          },
          unavailable: { window_index: -1, rates: {}, error: 'current price unavailable' }
        }
      }
    }
    vi.mocked(apiClient.get).mockResolvedValueOnce({ data: status, status: 200 })

    expect(await getStatus()).toEqual(status)
    expect(apiClient.get).toHaveBeenCalledWith('/admin/model-pricing-sync/status')
  })
})
