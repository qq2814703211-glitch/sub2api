import { apiClient } from './client'
import { repeatedArrayParamsSerializer } from './channelMonitorV2'
import type { MonitorFilter, MonitorMatrixGroupBy, MonitorMatrixResponse, MonitorSnapshot } from './channelMonitorV2'

/**
 * Channel Monitor V3 API.
 *
 * V3 is a standalone product, not a V1/V2 mode (ADR 0008): its board and its
 * settings live on their own endpoints and are gated only by
 * `channel_monitor_v3_config.enabled`. Which settings page is displayed is
 * selected solely by the system setting `channel_monitor_mode`; nothing here
 * reads `channel_monitor_enabled` or `channel_monitor_mode`.
 */

export interface ChannelMonitorV3ProbeConfig {
  /** The single model this group is probed with. */
  primary_model: string
  interval_seconds: number
  /** Read-only derived platform returned by the server; never submitted. */
  platform?: string
}

/** Cache-window units accepted by the backend. */
export type ChannelMonitorV3WindowUnit = 'minute' | 'day'

export interface ChannelMonitorV3GroupConfig {
  group_id: number
  enabled: boolean
  /**
   * Backend-compatible probe switch. The UI has no separate toggle: it follows
   * the group's monitoring switch and is submitted as `true` for monitored groups.
   */
  probe_enabled?: boolean
  /** Read-only server flag: whether the system-owned probe key exists. */
  api_key_set?: boolean
  /** Only the user-editable probe parameters; identity and key are server-owned. */
  probe?: ChannelMonitorV3ProbeConfig
}

export interface ChannelMonitorV3Config {
  version: number
  /** V3 master switch. It controls V3 only. */
  enabled: boolean
  groups: ChannelMonitorV3GroupConfig[]
  /**
   * Look-back window for the real-traffic cache average (ADR 0009).
   * `cache_average_window_value` + `cache_average_window_unit` is authoritative;
   * the legacy days field is kept for old clients and mirrors whole days.
   */
  cache_average_window_days: number
  cache_average_window_value?: number
  cache_average_window_unit?: ChannelMonitorV3WindowUnit
  updated_at?: string
  updated_by?: number
}

export interface ChannelMonitorV3ConfigPayload {
  version: number
  enabled: boolean
  groups: ChannelMonitorV3GroupConfig[]
  cache_average_window_days: number
  cache_average_window_value?: number
  cache_average_window_unit?: ChannelMonitorV3WindowUnit
}

export interface ChannelMonitorV3MonitorableGroup {
  id: number
  name: string
  platform: string
  status: string
}

export async function getV3Config() {
  const { data } = await apiClient.get<ChannelMonitorV3Config>('/admin/channel-monitor-v3/config')
  return data
}

export async function updateV3Config(config: ChannelMonitorV3ConfigPayload) {
  const { data } = await apiClient.put<ChannelMonitorV3Config>('/admin/channel-monitor-v3/config', config)
  return data
}

/** Candidate groups. Carries no allow-list / pricing gate: V3 only needs a checkbox. */
export async function listV3Groups() {
  const { data } = await apiClient.get<ChannelMonitorV3MonitorableGroup[]>('/admin/channel-monitor-v3/groups')
  return data
}

export async function probeV3Now() {
  const { data } = await apiClient.post<{ ok: boolean }>('/admin/channel-monitor-v3/probe')
  return data
}

/** Board availability. The only thing that decides this is V3's own switch. */
export async function getV3Status() {
  const { data } = await apiClient.get<{ enabled: boolean }>('/channel-monitor-v3/status')
  return data
}

const v3RequestConfig = (
  filter: MonitorFilter,
  signal?: AbortSignal,
  extraParams: Record<string, unknown> = {},
) => ({
  params: {
    range: filter.range,
    platform: filter.platforms,
    group_id: filter.groupIds,
    model: filter.models,
    ...extraParams,
  },
  paramsSerializer: { serialize: repeatedArrayParamsSerializer },
  signal,
})

export async function getV3Snapshot(filter: MonitorFilter, admin = false, signal?: AbortSignal) {
  const base = admin ? '/admin/channel-monitor-v3' : '/channel-monitor-v3'
  const { data } = await apiClient.get<MonitorSnapshot>(`${base}/snapshot`, v3RequestConfig(filter, signal))
  return data
}

export async function getV3Matrix(
  filter: MonitorFilter,
  groupBy: MonitorMatrixGroupBy,
  admin = false,
  signal?: AbortSignal,
) {
  const base = admin ? '/admin/channel-monitor-v3' : '/channel-monitor-v3'
  const { data } = await apiClient.get<MonitorMatrixResponse>(
    `${base}/matrix`,
    v3RequestConfig(filter, signal, { group_by: groupBy }),
  )
  return data
}
