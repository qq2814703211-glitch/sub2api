import { useI18n } from 'vue-i18n'
import type { Money } from '@/api/admin/upstreamMonitor'
export function useMonitorText() {
  const { t } = useI18n()
  const label = (key: string, args: Record<string, string | number> = {}) =>
    t('admin.upstreamMonitor.' + key, args)
  const problem = (err: unknown) => {
    const e = err as { status?: number; message?: string }
    return e?.status === 409 ? label('conflict') : e?.message || label('failed')
  }
  function amount(value: string | null | undefined, currency: string) {
    if (value == null) return label('noData')
    const [whole, fraction = ''] = value.split('.')
    return `${currency} ${whole}.${fraction.padEnd(2, '0')}`.trim()
  }
  const money = (v: Money) => amount(v.value, v.currency)
  const time = (iso?: string | null) => (iso ? new Date(iso).toLocaleString() : label('noData'))
  // Connector messages can include URLs and internal transport data.
  function refreshIssue(message: string) {
    if (/login.failed|invalid password/i.test(message)) return label('login_failed')
    if (/network|connection|timeout/i.test(message)) return label('networkFailed')
    return label('refreshFailed')
  }
  return { t, label, money, amount, problem, time, refreshIssue }
}
// Aggregate only observed balances, exactly in the precision of the returned decimals.
export function totals(items: { balance: Money }[]) {
  const byCurrency = new Map<string, string[]>()
  for (const {
    balance: { value, currency }
  } of items) {
    if (value !== null) {
      const group = byCurrency.get(currency) ?? []
      group.push(value)
      byCurrency.set(currency, group)
    }
  }
  return Array.from(byCurrency, ([currency, values]) => {
    const scale = Math.max(2, ...values.map((v) => v.split('.')[1]?.length ?? 0))
    const sum = values.reduce((acc, v) => {
      const [a, b = ''] = v.split('.')
      return acc + BigInt(a + b.padEnd(scale, '0'))
    }, 0n)
    const digits = (sum < 0n ? -sum : sum).toString().padStart(scale + 1, '0')
    return `${currency} ${sum < 0n ? '-' : ''}${digits.slice(0, -scale)}.${digits.slice(-scale)}`
  })
}
