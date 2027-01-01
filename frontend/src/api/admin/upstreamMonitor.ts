import { apiClient } from '../client'
export interface Money {
  value: string | null
  estimated?: boolean
  currency: string
  reason?: string
  timezone: string
  coverage_start?: string
  coverage_end?: string
}
export type RefreshStatus = 'disabled' | 'pending' | 'success' | 'partial' | 'failed'

export interface Summary {
  id: number
  name: string
  business_timezone: string
  display_name: string
  type: string
  site_url?: string
  monitor_enabled: boolean
  revision: number
  balance: Money
  today_spent: Money
  refresh_interval_seconds?: number
  next_refresh_at?: string | null
  auto_refresh_paused?: boolean
  last_checked_at?: string | null
  last_success_at?: string | null
  last_error?: string
  refresh_status?: RefreshStatus
  refresh_failure_kinds?: string[]
  balance_observed_at?: string | null
  groups?: ChannelGroup[]
}
// The CRUD handler returns Go field names; summary and analytics use JSON tags.
export interface Detail {
  ID: number
  Name: string
  DisplayName: string
  Type: string
  SiteURL: string
  Timezone: string
  Currency: string
  MonitorEnabled: boolean
  Revision: number
  RefreshIntervalSeconds: number | null
  EffectiveRefreshIntervalSeconds?: number
  NextRefreshAt?: string | null
  AutoRefreshPaused?: boolean
  RefreshStatus?: RefreshStatus
  BalanceObservedAt?: string | null
  LastSuccessAt: string | null
  LastCheckedAt: string | null
  LastError: string
  Notes: string
  SubscriptionEnabled: boolean
  OnlyCreatedKeyGroupsEnable: boolean
  IgnoreAnnouncements: boolean
  Tags: string[]
  BalanceThreshold: string | null
  RechargeMultiplier: string | null
  RechargeMultiplierMode: 'multiply' | 'divide'
}
type CredentialMode = 'password' | 'token'
export interface Credential {
  has_credential: boolean
  state: 'wrapped' | 'missing' | 'needs_reauth'
  credential_mode: CredentialMode | ''
}
export interface RemoteKey {
  id: number
  channel_id: number
  name: string
  masked_ref: string
  status: string
}
export interface BindingChannel {
  id: number
  name: string
}
export interface BindingKey extends RemoteKey {
  group_id?: number
  group_key?: string
}
export interface BindingGroup {
  group_id: number
  name: string
  status: string
  revision: number
  account_rate_multiplier: number | null
  effective_base_ratio?: string
  pinned: boolean
}
export interface BindingOptions {
  channel_id: number
  channel_revision: number
  keys: BindingKey[]
  groups: BindingGroup[]
  cached: boolean
  observed_at?: string
  reason?: string
}
export interface HistoryPage<T> {
  items: T[]
  total: number
  page: number
  pages: number
  upstream_state?: string
}
export interface Announcement {
  id: number
  title?: string
  content: string
  published_at?: string
  first_seen_at?: string
}
export interface RateChange {
  id: number
  model_name: string
  old_ratio: number | null
  new_ratio: number | null
  changed_at: string
}
export interface ActivityChannel {
  channel_id: number
  channel_name: string
}
interface QuotaWindow {
  limit_usd: number
  used_usd: number
  remaining_usd: number
  resets_at?: string
}
export interface Subscription {
  id: number
  group_name: string
  status: string
  expires_at?: string
  daily?: QuotaWindow
  weekly?: QuotaWindow
  monthly?: QuotaWindow
}
export interface ChannelEdit {
  name?: string
  site_url?: string
  username?: string
  monitor_enabled?: boolean
  notes?: string
  refresh_interval_seconds?: number | null
  credential_mode?: CredentialMode
  credential?: string
  tags?: string[]
  balance_threshold?: string | null
  recharge_multiplier?: string | null
  recharge_multiplier_mode?: Detail['RechargeMultiplierMode']
  subscription_enabled?: boolean
  ignore_announcements?: boolean
  only_created_key_groups_enabled?: boolean
}
export interface Pinned {
  group_id: number
  channel_id: number
  channel_name: string
  name: string
  status: string
  revision: number
  effective_base_ratio?: string
  account_rate_multiplier?: number | null
  pinned_at?: string
}
export interface ChannelGroup extends Omit<Pinned, 'channel_name' | 'account_rate_multiplier'> {
  stable_key: string
  pinned: boolean
  rate_source?: string
  rate_observed_at?: string
}
export interface Overview {
  series: { day: string; currency: string; amount: Money }[]
  selected_day: string
  today?: string
  selected_spend: { channel_id: number; channel_name: string; spent: Money }[]
  current_balances: {
    channel_id: number
    channel_name: string
    balance: Money
    balance_observed_at?: string | null
  }[]
  default_refresh_interval_seconds?: number
  as_of: string
  timezone: string
}
export type ProfitReason = 'missing_cost' | 'no_key' | 'shared_group' | 'unverified_cost' |
  'history_unavailable' | 'no_binding' | 'currency_mismatch' | 'timezone_mismatch' | 'unverified_rate'

export type ProfitCostSource = 'account' | 'account_key' | 'newapi_key' | 'api_key' | 'snapshot' | 'historical_rate' | 'mixed'

export interface ProfitMetric {
  site_spend: string | null
  upstream_cost: string | null
  profit: string | null
  reason?: ProfitReason
  partial?: boolean
  key_only?: boolean
  cost_estimated?: boolean
  cost_source?: ProfitCostSource
  missing_costs?: boolean
  inferred?: boolean
  account_inferred?: boolean
  shared?: boolean
  account_spend?: string | null
}

export interface BillingSeriesPoint {
  day: string
  snapshot_at?: string
  expires_at?: string
  total: ProfitMetric
  observed_channels: number
  total_channels: number
  key_only_channels: number
  unattributed_spend: string | null
  unresolved_spend?: string | null
  partial_costs?: boolean
}

export interface BillingDayOverview {
  channels: Record<string, ProfitMetric>
  groups: Record<string, ProfitMetric>
}

export interface BillingHistory {
  daily_overviews?: Record<string, BillingDayOverview>
  billing_series: BillingSeriesPoint[]
  timezone: string
  as_of: string
}

export interface ProfitOverview extends BillingSeriesPoint, BillingDayOverview {
  as_of: string
  timezone: string
  currency: string
}

export interface DailyProfit extends ProfitOverview {
  today: string
  bindings: Record<string, ProfitMetric>
  keys: Record<string, ProfitMetric>
}

export type BindingLocalNullReason = 'no_requests' | 'before_binding' | 'account_stats_unsettled' | 'query_failed' | 'no_data'

interface Association {
  binding_id: number
  account_id: number
  account_name: string
  group_name: string
  group_id: number
  remote_key_id: number | null
  remote_key_masked: string
  started_at: string
  local_null_reason?: string
}
export interface Bindings {
  account_history_omitted?: boolean
  active_account_count: number
  accounts_by_group: Record<number, number>
  selected_day: string
  currency: string
  timezone: string
  business_timezone: string
  upstream_summary?: {
    today: string | null
    selected: string | null
    total: string | null
    today_estimated?: boolean
    selected_estimated?: boolean
    total_estimated?: boolean
    today_currency?: string
    selected_currency?: string
    total_currency?: string
    today_reason?: string
    selected_reason?: string
    total_reason?: string
    shared_key_count: number
    key_count: number
    currency: string
    coverage_start?: string
    coverage_end?: string
  }
  rows: (Association & {
    account_total_cost?: string | null
    local_null_reason?: string
    today_local_null_reason?: BindingLocalNullReason
    selected_local_null_reason?: BindingLocalNullReason
    total_local_null_reason?: BindingLocalNullReason
    account_total_null_reason?: BindingLocalNullReason
    upstream_currency?: string
    upstream_today_currency?: string
    upstream_selected_currency?: string
    upstream_total_currency?: string
    today_local_cost: string | null
    selected_local_cost: string | null
    total_local_cost: string | null
    upstream_debit?: string | null
    upstream_null_reason?: string
    upstream_today_debit: string | null
    upstream_selected_debit: string | null
    upstream_total_debit: string | null
    upstream_today_estimated?: boolean
    upstream_selected_estimated?: boolean
    upstream_total_estimated?: boolean
    upstream_today_null_reason?: string
    upstream_selected_null_reason?: string
    upstream_total_null_reason?: string
    upstream_shared: boolean
    upstream_shared_account_count: number
    upstream_coverage_from?: string
    upstream_coverage_to?: string
    local_coverage_start: string
    local_coverage_end: string
  })[]
  history?: (Association & {
    local_cost: string | null
    local_null_reason?: string
    ended_at: string
  })[]
}
export interface Outcome {
  channel_id: number
  applied: boolean
  merged: boolean
  canceled: boolean
  last_error?: string
  persist_error?: string
  last_success_at?: string | null
  last_checked_at?: string | null
  next_refresh_at?: string | null
  refresh_status?: RefreshStatus
}
export interface Rule {
  id?: number
  revision?: number
  name: string
  mode: 'all' | 'groups'
  groups: string[]
  events: string[]
  thresholds: Record<string, unknown>
  enabled: boolean
  channel_ids: number[]
}
export interface Mail {
  collection_version?: string
  supported_events: string[]
  mail_type: 'upstream_monitor'
  shared_recipients_masked: string[]
  rules: (Rule & { recipients_masked: string[]; recipient_count: number })[]
  delivery_status: {
    undelivered: number
    pending: number
    dead: number
    sent: number
    last_error: string
  }
}
export interface MailUpdate {
  collection_version?: string
  shared_recipients?: string[]
  rules?: (Rule & { recipients?: string[] })[]
}
const root = '/admin/upstream-monitor',
  channels = root + '/channels',
  email = '/admin/settings/upstream-monitor-email'
export const timezone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
async function get<T>(path: string, params: Record<string, string> = {}) {
  return (await apiClient.get<T>(path, { params: { timezone: timezone(), ...params } })).data
}

async function getOnSiteCalendar<T>(path: string, params: Record<string, string>, signal?: AbortSignal) {
  return (await apiClient.get<T>(path, {
    params,
    signal,
    paramsSerializer: {
      // Omitting timezone lets the server apply its accounting calendar for every browser.
      serialize: query => new URLSearchParams(Object.entries(query).filter(([key, value]) => key !== 'timezone' && value !== '')).toString()
    }
  })).data
}

export const monitor = {
  overview: (from: string, to: string, day: string, signal?: AbortSignal) =>
    getOnSiteCalendar<Overview>(root + '/overview', { from, to, day }, signal),
  saveRefreshInterval: async (seconds: number) =>
    (await apiClient.put<{ default_refresh_interval_seconds: number }>(root + '/refresh-interval', {
      default_refresh_interval_seconds: seconds
    })).data,
  billingHistory: (from: string, to: string, signal?: AbortSignal) =>
    getOnSiteCalendar<BillingHistory>(root + '/billing-history', { from, to, include: 'overview' }, signal),
  dailyProfit: (day: string, signal?: AbortSignal) =>
    getOnSiteCalendar<DailyProfit>(root + '/daily-profit', day ? { day } : {}, signal),
  channels: async () => (await get<{ items: Summary[] }>(channels)).items ?? [],
  channelPage: (page: number, pageSize: number, search: string, status: string, sort: string, failureKind = '') =>
    get<{ items: Summary[]; total: number; pages: number }>(channels, {
      page: String(page), page_size: String(pageSize), search, status, sort,
      ...(failureKind ? { failure_kind: failureKind } : {})
    }),
  detail: (id: number) => get<Detail>(`${channels}/${id}`),
  bindings: (id: number, day: string, options?: { accountHistory?: boolean; timezone?: string }) =>
    get<Bindings>(`${channels}/${id}/bindings`, {
      ...(day ? { day } : {}),
      ...(options?.timezone ? { timezone: options.timezone } : {}),
      ...(options?.accountHistory !== undefined ? { account_history: String(options.accountHistory) } : {})
    }),
  groups: async (id: number) =>
    (await get<{ items: ChannelGroup[] }>(`${channels}/${id}/groups`)).items ?? [],
  keys: async (id: number) =>
    (await get<{ items: RemoteKey[] }>(`${channels}/${id}/remote-keys`)).items ?? [],
  bindingChannels: async () =>
    (await apiClient.get<{ items: BindingChannel[] }>(root + '/binding-channels')).data.items ?? [],
  bindingOptions: async (id: number) =>
    (await apiClient.post<BindingOptions>(channels + '/' + id + '/binding-options')).data,
  credential: (id: number) => get<Credential>(`${channels}/${id}/credential`),
  login: async (id: number) =>
    (await apiClient.post<{ ok: boolean; kind?: string }>(`${channels}/${id}/test-login`)).data,
  clearLogin: async (id: number) =>
    (
      await apiClient.post<{ cleared: boolean; credential_state: string }>(
        `${channels}/${id}/clear-login-info`
      )
    ).data,
  rateChanges: (page: number, pageSize: number) =>
    get<HistoryPage<RateChange & ActivityChannel>>(root + '/rate-changes', {
      page: String(page),
      page_size: String(pageSize)
    }),
  news: (page: number, pageSize: number) =>
    get<HistoryPage<Announcement & ActivityChannel>>(root + '/announcements', {
      page: String(page),
      page_size: String(pageSize)
    }),
  changes: (id: number, page: number) =>
    get<HistoryPage<RateChange>>(`${channels}/${id}/rate-changes`, { page: String(page), group_only: '1' }),
  announcements: (id: number, page: number, live = page === 1) =>
    get<HistoryPage<Announcement>>(`${channels}/${id}/announcements`, {
      page: String(page),
      live: live ? '1' : '0'
    }),
  subscriptions: (id: number) =>
    get<{ items: Subscription[] }>(`${channels}/${id}/subscription-usage`),
  pins: async () => (await get<{ items: Pinned[] }>(root + '/pinned-groups')).items ?? [],
  pin: (id: number, pinned: boolean, revision: number) =>
    apiClient.patch(`${root}/groups/${id}`, { pinned, revision }),
  create: (body: ChannelEdit & { type: string; currency: string; timezone: string }) =>
    apiClient.post<Detail>(channels, body),
  patch: (id: number, revision: number, body: ChannelEdit) =>
    apiClient.patch(`${channels}/${id}`, { ...body, revision }),
  remove: (id: number) => apiClient.delete(`${channels}/${id}`),
  refresh: async (id?: number) =>
    id
      ? [
          (await apiClient.post<Outcome>(`${channels}/${id}/refresh`, null, { timeout: 120000 }))
            .data
        ]
      : ((await apiClient.post<{ items: Outcome[] }>(root + '/refresh', null, { timeout: 180000 }))
          .data.items ?? []),
  mail: () => get<Mail>(email),
  saveMail: async (body: MailUpdate) => (await apiClient.put<Mail>(email, body)).data
}
