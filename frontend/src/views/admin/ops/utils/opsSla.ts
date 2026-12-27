import type { OpsDashboardOverview } from '@/api/admin/ops'

type SlaSample = Pick<OpsDashboardOverview, 'sla' | 'request_count_sla'>

export function slaPercentage(sample?: SlaSample | null): number | null {
  if (!sample || sample.request_count_sla <= 0 || !Number.isFinite(sample.sla)) return null
  return sample.sla * 100
}

export function formatSla(sample?: SlaSample | null): string {
  const value = slaPercentage(sample)
  return value == null ? '—' : `${value.toFixed(3)}%`
}
