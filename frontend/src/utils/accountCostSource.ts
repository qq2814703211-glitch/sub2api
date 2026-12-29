import type { AccountUsageSummary } from '@/types'

const sourceKeys = {
  upstream_key: 'admin.accounts.stats.costSources.upstreamKey',
  upstream_key_estimated: 'admin.accounts.stats.costSources.upstreamKeyEstimated',
  request_snapshot: 'admin.accounts.stats.costSources.requestSnapshot',
  mixed: 'admin.accounts.stats.costSources.mixed'
}

export function getAccountCostSourceKey(source?: AccountUsageSummary['cost_source']) {
  return source ? sourceKeys[source] : undefined
}
