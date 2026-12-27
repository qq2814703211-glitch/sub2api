import type { MonitorHealth, MonitorMatrixBucket } from '@/api/channelMonitorV2'

export function hasMonitorV3Sample(health?: MonitorHealth): boolean {
  const overall = health?.overall
  return overall === 'healthy' || overall === 'warning' || overall === 'critical'
}

export function latestMonitorV3Sample(buckets: MonitorMatrixBucket[]): MonitorMatrixBucket | undefined {
  // Viewer responses keep health after redacting request counts.
  return buckets
    .filter(bucket => hasMonitorV3Sample(bucket.health) && Number.isFinite(Date.parse(bucket.bucket_start)))
    .sort((a, b) => Date.parse(b.bucket_start) - Date.parse(a.bucket_start))[0]
}
