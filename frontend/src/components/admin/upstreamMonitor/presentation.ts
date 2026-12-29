import { useI18n } from 'vue-i18n'
import type { Money, ProfitMetric, RateChange, RefreshStatus, Summary } from '@/api/admin/upstreamMonitor'

export function hasGroupRateChange(change: RateChange) {
  return (change.old_ratio ?? null) !== (change.new_ratio ?? null)
}

const issueKinds: Record<string, string> = {
  login_failed: 'login_failed',
  two_factor_required: 'twoFactorRequired',
  captcha_required: 'captchaRequired',
  session_invalid: 'sessionInvalid',
  session_limit: 'sessionLimit',
  credential_missing: 'credentialMissing',
  credential_needs_reauth: 'credentialNeedsReauth',
  forbidden: 'upstreamForbidden',
  not_found: 'upstreamNotFound',
  rate_limited: 'upstreamRateLimited',
  timeout: 'upstreamTimeout',
  network: 'networkFailed',
  upstream_5xx: 'upstreamServerError',
  invalid_response: 'upstreamInvalidResponse',
  missing_field: 'upstreamMissingField',
  out_of_range: 'upstreamOutOfRange',
  unavailable: 'upstreamUnavailable',
  unknown: 'refreshFailed'
}
export const refreshFailureKinds = Object.keys(issueKinds)
const issueSections: Record<string, string> = {
  balance: 'current',
  costs: 'spend',
  today_cost: 'today',
  total_cost: 'totalSpend',
  refresh: 'refresh',
  rates: 'rates',
  announcements: 'announcement',
  subscriptions: 'subscriptions'
}

export const statusKeys = {
  disabled: 'paused',
  pending: 'firstCheckPending',
  success: 'refreshed',
  partial: 'partiallyRefreshed',
  failed: 'refreshFailed'
}

export function checkStatus(item: Summary): RefreshStatus {
  if (!item.monitor_enabled) return 'disabled'
  return item.refresh_status ?? (item.last_error ? 'failed' : item.last_checked_at ? 'success' : 'pending')
}

function parseRefreshIssue(failure: string) {
  const [, section = '', code = ''] = failure.trim().match(/^(?:(\w+):\s*)?(?:upstream\s+)?(\w+)\b/) ?? []
  const kind = code === 'network' && /deadline exceeded|timeout/i.test(failure) ? 'timeout' : code
  return { section, kind: Object.prototype.hasOwnProperty.call(issueKinds, kind) ? kind : 'unknown' }
}

export function channelFailureKinds(item: Summary): string[] {
  if (item.refresh_failure_kinds) return item.refresh_failure_kinds
  if (item.last_error?.trim()) {
    return item.last_error.split(';').filter((issue) => issue.trim()).map((issue) => parseRefreshIssue(issue).kind)
  }
  return checkStatus(item) === 'failed' ? ['unknown'] : []
}

export function useMonitorText() {
  const { t, locale } = useI18n()
  const label = (key: string, args: Record<string, string | number> = {}) =>
    t('admin.upstreamMonitor.' + key, args)
  const problem = (err: unknown) => {
    const e = err as { status?: number; message?: string }
    if (e?.status === 409) return label('conflict')
    if (e?.status === 0) return label('readNetworkFailed')
    return e?.message || label('failed')
  }
  function amount(value: string | null | undefined, currency: string) {
    if (value == null) return label('noData')
    const [whole, fraction = ''] = value.split('.')
    return `${currency} ${whole}.${fraction.padEnd(2, '0')}`.trim()
  }
  const money = (v: Money) => amount(v.value, v.currency)
  function time(iso?: string | null, timeZone?: string) {
    if (!iso) return label('noData')
    const date = new Date(iso)
    return Number.isNaN(date.getTime())
      ? label('noData')
      : date.toLocaleString(locale.value, { dateStyle: 'medium', timeStyle: 'medium', timeZone })
  }
  function interval(seconds?: number | null) {
    if (!seconds || seconds < 0) return label('defaultInterval')
    if (seconds % 3600 === 0) return label('intervalHours', { count: seconds / 3600 })
    if (seconds % 60 === 0) return label('intervalMinutes', { count: seconds / 60 })
    return label('intervalSeconds', { count: seconds })
  }
  // Display known classifications only. Connector text may contain connection details.
  function refreshIssue(message: string) {
    return message.split(';').map((failure) => {
      const { section, kind } = parseRefreshIssue(failure)
      const issue = label(issueKinds[kind] ?? 'refreshFailed')
      return Object.prototype.hasOwnProperty.call(issueSections, section)
        ? label('componentFailure', { component: label(issueSections[section]), issue })
        : issue
    }).join(label('issueSeparator'))
  }
  function costDescription(metric?: ProfitMetric | null) {
    const source = metric?.cost_source
    if (metric?.cost_estimated) {
      if (source === 'api_key') return label('profit.estimatedKeyProbe')
      if (source === 'mixed') return label('profit.mixedEstimatedCost')
      if (!source) return label('profit.estimatedCost')
    }
    return source ? label('profit.costSources.' + source) : ''
  }
  return { t, label, locale, money, amount, problem, time, interval, refreshIssue, costDescription }
}

export function currentBalance(items: { balance: Money }[]) {
  const known = items.map(({ balance }) => balance).filter(
    (balance): balance is Money & { value: string } => balance.value != null && !!balance.currency
  )
  const currencies = new Set(known.map((balance) => balance.currency))
  const currency = currencies.size === 1 ? known[0]?.currency : currencies.has('USD') ? 'USD' : ''
  const values = known.filter((balance) => balance.currency === currency).map(({ value }) => value)
  if (!values.length) return { value: null, currency, count: 0, mixed: currencies.size > 1 }

  // Keep all decimal places returned by the API when summing balances.
  const scale = Math.max(2, ...values.map((value) => value.split('.')[1]?.length ?? 0))
  const sum = values.reduce((acc, value) => {
    const [whole, fraction = ''] = value.split('.')
    return acc + BigInt(whole + fraction.padEnd(scale, '0'))
  }, 0n)
  const digits = (sum < 0n ? -sum : sum).toString().padStart(scale + 1, '0')
  return {
    value: `${sum < 0n ? '-' : ''}${digits.slice(0, -scale)}.${digits.slice(-scale)}`,
    currency,
    count: values.length,
    mixed: currencies.size > 1
  }
}
