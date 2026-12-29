<template>
  <section class="card min-w-0" aria-labelledby="upmon-overview-title" :aria-busy="loading">
    <div class="flex flex-wrap items-start justify-between gap-x-8 gap-y-3 px-4 py-4 sm:px-5">
      <div data-balances class="min-w-0">
        <h2 id="upmon-overview-title" class="text-sm font-medium text-gray-600 dark:text-gray-300">
          {{ label('current') }}
        </h2>
        <p class="mt-1 break-words text-2xl font-semibold tabular-nums text-gray-900 dark:text-white">
          {{ loading && !info ? t('common.loading') : amount(balance.value, balance.currency) }}
        </p>
        <p v-if="balance.count && info" class="mt-1 text-xs text-gray-600 dark:text-gray-300">
          {{ label('balanceCoverage', { count: balance.count, total: info.current_balances.length }) }}
        </p>
        <p v-else-if="balance.mixed" class="mt-1 text-xs text-gray-600 dark:text-gray-300">
          {{ label('currency_mismatch') }}
        </p>
      </div>
      <dl v-if="info" class="flex flex-wrap gap-x-6 gap-y-2 text-sm">
        <RefreshIntervalEditor :seconds="info.default_refresh_interval_seconds || defaultRefreshSeconds" @saved="saveInterval" />
        <div v-if="info.as_of">
          <dt class="text-xs text-gray-600 dark:text-gray-300">{{ label('overviewReadAt') }}</dt>
          <dd class="mt-1 tabular-nums"><time :datetime="info.as_of">{{ time(info.as_of) }}</time></dd>
        </div>
      </dl>
    </div>
    <p v-if="error" role="alert" class="mx-4 mb-4 flex flex-wrap items-center gap-2 text-sm text-red-700 dark:text-red-300 sm:mx-5">
      <span>{{ label('overviewError', { issue: error, time: time(failedAt) }) }}</span>
      <button type="button" class="btn btn-secondary btn-sm" @click="loadOverview()">{{ label('retry') }}</button>
    </p>
    <slot name="profit" />
    <details open data-billing-history class="border-t border-gray-200 dark:border-dark-700">
      <summary class="min-h-11 cursor-pointer px-4 py-3 text-sm font-medium text-gray-800 focus-visible:outline-primary-600 dark:text-gray-200 sm:px-5">
        {{ label('spendHistory') }}
      </summary>
      <div v-if="selectedDay" class="min-w-0 px-4 pb-4 sm:px-5">
        <header class="flex flex-wrap items-center justify-between gap-3">
          <span v-if="calendarTimezone" class="text-sm text-gray-600 dark:text-gray-300">{{ label('timezone') }} {{ calendarTimezone }}</span>
          <DateRangePicker class="billing-range max-md:w-full max-md:text-right" :start-date="from" :end-date="to" :calendar-day="calendarDay" @change="range" />
        </header>
        <p v-if="rangeError" role="alert" class="mt-2 text-sm text-red-700 dark:text-red-300">{{ label(rangeError, { days: maxRangeDays }) }}</p>
        <div :aria-busy="historyLoading">
          <p v-if="historyLoading" data-billing-progress class="mt-3 text-sm text-gray-600 dark:text-gray-300" role="status">
            {{ loadedCount === totalDays ? label('billViewUpdating') : label('billViewProgress', { loaded: loadedCount, total: totalDays }) }}
          </p>
          <div v-if="historyFailures.size" class="mt-3 flex flex-wrap items-center gap-2 text-sm text-red-700 dark:text-red-300">
            <p role="alert">{{ label(loadedCount ? 'billViewPartial' : 'billViewFailed') }}</p>
            <button type="button" data-billing-retry class="btn btn-secondary btn-sm min-h-11 sm:min-h-8" :disabled="historyLoading" @click="retryHistory">{{ label('retry') }}</button>
          </div>
          <SpendHistoryChart v-if="showHistory" :days="days" :billing-series="billingSeries" :selected-day="selectedDay" @select="emit('select', $event)" />
        </div>
        <section data-spend class="mt-4 border-t border-gray-200 pt-3 dark:border-dark-700" :aria-busy="dayLoading" aria-labelledby="upmon-billing-day">
          <div class="mb-3 flex min-h-11 flex-wrap items-center justify-between gap-2">
            <h3 id="upmon-billing-day" class="text-sm font-semibold" aria-live="polite">
              {{ label('spendOn', { date: selectedDay }) }}
            </h3>
            <label class="flex min-w-0 flex-wrap items-center gap-x-2 text-sm text-gray-700 dark:text-gray-300">
              {{ label('spendDay') }}
              <select class="input min-h-11 w-auto max-w-full tabular-nums" :value="selectedDay" @change="emit('select', ($event.target as HTMLSelectElement).value)">
                <option v-for="date in selectableDays" :key="date" :value="date">{{ date }}</option>
              </select>
            </label>
          </div>
          <p v-if="!report" class="mb-2 text-xs text-gray-600 dark:text-gray-300" role="status">
            {{ dayError ? label('profit.failed') : dayLoading ? label('profit.loading') : label('noData') }}
          </p>
          <template v-if="billingChannels.length">
            <div aria-hidden="true" class="hidden gap-x-4 border-b border-gray-200 pb-2 text-xs font-medium text-gray-600 dark:border-dark-700 dark:text-gray-300 md:grid md:grid-cols-[minmax(8rem,1fr)_minmax(0,3fr)]">
              <span>{{ label('channel') }}</span>
              <div class="grid grid-cols-3 gap-x-4">
                <span>{{ label('billViewSales') }}</span>
                <span>{{ label('profit.upstreamCost') }}</span>
                <span>{{ label('profit.totalProfit') }}</span>
              </div>
            </div>
            <ul class="divide-y divide-gray-200 dark:divide-dark-700">
              <li v-for="channel in billingChannels" :key="channel.id" :data-billing-channel="channel.id" class="grid min-w-0 gap-x-4 gap-y-2 py-2.5 md:grid-cols-[minmax(8rem,1fr)_minmax(0,3fr)]">
                <span class="min-w-0 text-sm font-medium text-gray-900 [overflow-wrap:anywhere] dark:text-gray-100">{{ channel.name }}</span>
                <div class="min-w-0">
                  <ProfitMetrics billing :metric="report?.channels[channel.id]" :loading="dayLoading" :error="dayError" />
                  <p v-if="channel.raw" data-billing-raw class="mt-1 text-xs text-gray-600 [overflow-wrap:anywhere] dark:text-gray-300">
                    {{ label('billViewRawSpend') }}
                    <MonitorAmount :value="channel.raw.value" :currency="channel.raw.currency" :estimated="channel.raw.estimated" />
                    <span v-if="channel.raw.timezone"> ({{ channel.raw.timezone }})</span>
                  </p>
                </div>
              </li>
            </ul>
          </template>
          <p v-else-if="report" class="text-sm text-gray-600 dark:text-gray-300">{{ label('noData') }}</p>
        </section>
      </div>
      <p v-else-if="loading || dayLoading" class="px-4 pb-4 text-sm text-gray-600 dark:text-gray-300 sm:px-5" role="status">
        {{ t('common.loading') }}
      </p>
    </details>
  </section>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { currentBalance, useMonitorText } from './presentation'
import { monitor, type BillingDayOverview, type BillingSeriesPoint, type Overview, type ProfitOverview, type Summary } from '@/api/admin/upstreamMonitor'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
import MonitorAmount from './MonitorAmount.vue'
import ProfitMetrics from './ProfitMetrics.vue'
import SpendHistoryChart from './SpendHistoryChart.vue'
import RefreshIntervalEditor from './RefreshIntervalEditor.vue'
import { addDays, compareSnapshotTimes, countDays, createDayCache, defaultRefreshSeconds } from './monitorReads'

type DateRange = { startDate: string; endDate: string }
type SelectedSpend = Pick<Overview, 'selected_day' | 'selected_spend' | 'as_of'> & { version: number }
// A successful range read makes the day selectable even when its point is absent.
type BillingSnapshot = { point: BillingSeriesPoint | null; asOf: string; historyEpoch?: number }

const props = defineProps<{
  version: number
  manualVersion: number
  structureVersion: number
  day: string
  requestedDay: string
  today?: string
  channels: Summary[]
  dayReport: ProfitOverview | null
  dayLoading: boolean
  dayError: boolean
}>()
const { label, t, amount, problem, time } = useMonitorText()
const emit = defineEmits<{
  interval: [seconds: number]
  intervalSaved: [seconds: number]
  select: [day: string]
  calendar: [today: string, timezone: string, asOf: string]
  historySnapshot: [point: BillingSeriesPoint, timezone: string, asOf: string, overview?: BillingDayOverview]
}>()
const info = shallowRef<Overview>()
const selectedSpend = shallowRef<SelectedSpend>()
const overviewCache = createDayCache<SelectedSpend>()
const customRange = ref<DateRange>()
const maxRangeDays = 366
const historyBlockDays = 7
const rangeError = ref('')
const error = ref('')
const failedAt = ref('')
const loading = ref(true)
const historyLoading = ref(false)
const historyTimezone = ref('')
const historyFailures = ref(new Set<string>())
const history = shallowRef(new Map<string, BillingSnapshot>())
const calendarDay = computed(() => props.today || '')
const from = computed(() => customRange.value?.startDate || addDays(calendarDay.value, 1 - historyBlockDays))
const to = computed(() => customRange.value?.endDate || calendarDay.value)
const selectedDay = computed(() => props.day || info.value?.selected_day || calendarDay.value)
const balance = computed(() => currentBalance(info.value?.current_balances ?? []))
const calendarTimezone = computed(() => historyTimezone.value || props.dayReport?.timezone || info.value?.timezone)
const totalDays = computed(() => countDays(from.value, to.value))
const days = computed(() => [...history.value].filter(([day, snapshot]) =>
  snapshot.historyEpoch !== undefined && day >= from.value && day <= to.value).map(([day]) => day).sort())
const loadedCount = computed(() => days.value.length)
const selectableDays = computed(() => [...new Set([...days.value, selectedDay.value])].filter(Boolean).sort())
const report = computed(() => props.dayReport?.day === selectedDay.value ? props.dayReport : null)
const billingSeries = computed(() => {
  return selectableDays.value.flatMap(day => {
    const snapshot = history.value.get(day)
    if (snapshot) return snapshot.point ?? []
    return report.value?.day === day ? report.value : []
  })
})
const showHistory = computed(() => loadedCount.value === totalDays.value || billingSeries.value.some(point =>
  history.value.get(point.day)?.historyEpoch !== undefined && point.day >= from.value && point.day <= to.value &&
  (point.total.site_spend != null || point.total.upstream_cost != null)))
const billingChannels = computed(() => {
  const names = new Map((info.value?.current_balances ?? []).map(({ channel_id, channel_name }) => [String(channel_id), channel_name]))
  for (const { id, name, display_name } of props.channels) names.set(String(id), display_name || name)
  for (const id of Object.keys(report.value?.channels ?? {})) {
    if (!names.has(id)) names.set(id, label('channelNumber', { id }))
  }
  const rawSpends = new Map((selectedSpend.value?.selected_day === selectedDay.value ? selectedSpend.value.selected_spend : [])
    .map(({ channel_id, spent }) => [String(channel_id), spent]))
  return Array.from(names, ([id, name]) => {
    const raw = rawSpends.get(id)
    const cost = report.value?.channels[id]?.upstream_cost
    return { id, name, raw: cost == null && raw?.value != null ? raw : undefined }
  })
})
let overviewRead = 0
let infoRead = 0
let intervalVersion = 0
let historyEpoch = 0
const refreshDays = new Set<string>()
let historyRequest: { controller: AbortController; block: DateRange } | undefined
onBeforeUnmount(() => {
  overviewRead++
  overviewCache.clear()
  historyRequest?.controller.abort()
})

function saveBillingSnapshot(next: Map<string, BillingSnapshot>, day: string, point: BillingSeriesPoint | null, asOf: string, fromHistory: boolean) {
  const previous = next.get(day)
  const comparison = previous ? compareSnapshotTimes(previous.asOf, asOf) : -1
  const superseded = previous?.historyEpoch !== undefined && previous.historyEpoch !== historyEpoch
  const latest = previous && !superseded && (comparison > 0 || (comparison === 0 && fromHistory)) ? previous : { point, asOf }
  next.delete(day)
  next.set(day, { ...latest, historyEpoch: fromHistory ? historyEpoch : previous?.historyEpoch })
}

function setHistory(next: Map<string, BillingSnapshot>) {
  // Keep recent ranges while preserving every day in the current range.
  for (const day of next.keys()) {
    if (next.size <= maxRangeDays * 2) break
    if (!inRange(day) && day !== selectedDay.value) next.delete(day)
  }
  history.value = next
}

async function loadOverview(retryStale = true) {
  const read = ++overviewRead
  const day = props.requestedDay
  const version = props.version
  const cached = overviewCache.get(day)
  error.value = ''
  if (cached && (day || cached.selected_day === calendarDay.value)) {
    selectedSpend.value = cached
    loading.value = false
    return
  }
  loading.value = true
  try {
    const next = await overviewCache.read(day, async signal => {
      const savedVersion = intervalVersion
      const data = await monitor.overview('', '', day, signal)
      if (!signal.aborted && (day || data.selected_day >= calendarDay.value)) updateOverview(data, savedVersion, day, read)
      return { selected_day: data.selected_day, selected_spend: data.selected_spend, as_of: data.as_of, version }
    })
    if (!next || read !== overviewRead) return
    if (day || next.selected_day >= calendarDay.value) selectedSpend.value = next
    else {
      overviewCache.invalidate(day)
      if (retryStale) void loadOverview(false)
      else {
        error.value = problem(undefined)
        failedAt.value = new Date().toISOString()
      }
    }
  } catch (e) {
    if (read === overviewRead) {
      error.value = problem(e)
      failedAt.value = new Date().toISOString()
    }
  } finally {
    if (read === overviewRead) loading.value = false
  }
}

function updateOverview(next: Overview, loadedIntervalVersion: number, requested: string, read: number) {
  const comparison = info.value ? compareSnapshotTimes(next.as_of, info.value.as_of) : 1
  if (comparison < 0 || (comparison === 0 && read < infoRead)) return
  infoRead = read
  const seconds = (loadedIntervalVersion === intervalVersion && next.default_refresh_interval_seconds) ||
    info.value?.default_refresh_interval_seconds || defaultRefreshSeconds
  info.value = { ...next, default_refresh_interval_seconds: seconds }
  const today = next.today || (!requested ? next.selected_day : '')
  if (today) emit('calendar', today, next.timezone, next.as_of)
  emit('interval', seconds)
}

function saveInterval(seconds: number) {
  intervalVersion++
  if (info.value) info.value = { ...info.value, default_refresh_interval_seconds: seconds }
  emit('intervalSaved', seconds)
}

function inRange(day: string) {
  return day >= from.value && day <= to.value
}

function nextHistoryBlock() {
  const needsRead = (day: string) => !historyFailures.value.has(day) &&
    (refreshDays.has(day) || history.value.get(day)?.historyEpoch !== historyEpoch)
  for (let end = to.value; end && end >= from.value; end = addDays(end, -1)) {
    if (!needsRead(end)) continue
    let first = end
    while (first > from.value && countDays(first, end) < historyBlockDays && needsRead(addDays(first, -1))) {
      first = addDays(first, -1)
    }
    return { startDate: first, endDate: end }
  }
}

function stopHistory() {
  historyRequest?.controller.abort()
  historyRequest = undefined
}

async function loadHistory() {
  if (historyRequest) return
  const block = nextHistoryBlock()
  historyLoading.value = !!block
  if (!block) return
  const controller = new AbortController()
  historyRequest = { block, controller }
  const { startDate, endDate } = block
  try {
    const result = await monitor.billingHistory(startDate, endDate, controller.signal)
    if (controller.signal.aborted) return
    historyTimezone.value = result.timezone
    const points = new Map(result.billing_series.map(point => [point.day, point]))
    const next = new Map(history.value)
    for (let day = startDate; day <= endDate; day = addDays(day, 1)) {
      const point = points.get(day) ?? null
      saveBillingSnapshot(next, day, point, point?.snapshot_at || result.as_of, true)
      refreshDays.delete(day)
      if (point?.snapshot_at) {
        const requested = day === calendarDay.value ? '' : day
        const cached = overviewCache.get(requested)
        // Overview already refreshes alongside the chart for the active day in this cycle.
        if (cached?.selected_day === day && cached.version !== props.version &&
            compareSnapshotTimes(point.snapshot_at, cached.as_of) > 0) {
          overviewCache.invalidate(requested, false)
          if (props.requestedDay === requested) void loadOverview()
        }
      }
      if (point) emit('historySnapshot', point, result.timezone, result.as_of, result.daily_overviews?.[day])
    }
    setHistory(next)
  } catch {
    if (controller.signal.aborted) return
    for (let day = startDate; day <= endDate; day = addDays(day, 1)) {
      if (inRange(day)) historyFailures.value.add(day)
    }
  } finally {
    if (!controller.signal.aborted) {
      historyRequest = undefined
      void loadHistory()
    }
  }
}

function retryHistory() {
  historyFailures.value.clear()
  void loadHistory()
}

function range(r: DateRange) {
  if (!r.startDate || !r.endDate || r.endDate < r.startDate || (calendarDay.value && r.endDate > calendarDay.value)) {
    rangeError.value = 'range'
    return
  }
  if (countDays(r.startDate, r.endDate) > maxRangeDays) {
    rangeError.value = 'billViewRangeLimit'
    return
  }
  rangeError.value = ''
  customRange.value = r
  if (selectedDay.value < r.startDate || selectedDay.value > r.endDate) emit('select', r.endDate)
}
const needsOriginalSpend = computed(() => {
  const current = report.value
  if (!current) return true
  // Even an unbound channel may have a debit in a different accounting timezone.
  const zones = new Map(info.value?.selected_spend.map(row => [String(row.channel_id), row.spent.timezone]))
  for (const ch of props.channels) if (ch.business_timezone) zones.set(String(ch.id), ch.business_timezone)
  return billingChannels.value.some(({ id }) => {
    const metric = current.channels[id]
    if (metric?.upstream_cost != null) return false
    return metric?.reason !== 'no_binding' || zones.get(id) !== current.timezone
  })
})
watch([() => props.version, () => props.manualVersion, () => props.requestedDay, calendarDay, needsOriginalSpend], ([version, manual, day, today, needsRaw], [previousVersion, previousManual, previousDay, previousToday, neededRaw]) => {
  const rollover = !!previousToday && today !== previousToday
  if (previousManual !== undefined && manual !== previousManual) overviewCache.clear()
  else if (previousVersion !== undefined && version !== previousVersion) {
    overviewCache.invalidate('', rollover)
    if (day) overviewCache.invalidate(day, false)
  } else if (rollover) {
    if (overviewCache.get('')?.selected_day !== today) overviewCache.invalidate('', false)
    overviewCache.invalidate(previousToday, false)
  }
  const refresh = previousVersion === undefined || version !== previousVersion || manual !== previousManual || (rollover && !day)
  const rawBecameNecessary = !neededRaw && needsRaw && report.value && selectedSpend.value?.selected_day !== selectedDay.value
  if (refresh || rawBecameNecessary || (day !== previousDay && (!info.value || needsRaw))) {
    void loadOverview()
  } else if (day !== previousDay) {
    overviewRead++
    selectedSpend.value = undefined
    loading.value = false
    error.value = ''
  }
}, { immediate: true })
watch([from, to, calendarDay, () => props.version, () => props.manualVersion, () => props.structureVersion], ([start, end, today, version, manual, structure], [previousStart, previousEnd, previousToday, previousVersion, previousManual, previousStructure]) => {
  if (!start || !end) return
  const manualRefresh = previousManual !== undefined && manual !== previousManual
  const structureChanged = previousStructure !== undefined && structure !== previousStructure
  const rollover = previousToday && today !== previousToday
  if (manualRefresh || structureChanged || (historyRequest && (historyRequest.block.startDate > end || historyRequest.block.endDate < start))) {
    stopHistory()
  }
  if (structureChanged) historyEpoch++
  if (start !== previousStart || end !== previousEnd) {
    historyFailures.value = new Set([...historyFailures.value].filter(inRange))
    for (const day of refreshDays) if (!inRange(day)) refreshDays.delete(day)
  }
  if (manualRefresh || rollover || (previousVersion !== undefined && version !== previousVersion)) {
    for (const day of [today, addDays(today, -1), selectedDay.value]) {
      if (day && inRange(day)) {
        refreshDays.add(day)
        historyFailures.value.delete(day)
      }
    }
  }
  if (structureChanged) historyFailures.value.clear()
  void loadHistory()
}, { immediate: true })
watch(report, current => {
  if (!current) return
  const timestamp = current.snapshot_at || current.as_of
  const previous = history.value.get(current.day)
  if (previous && (previous.historyEpoch === undefined || previous.historyEpoch === historyEpoch)) {
    const comparison = compareSnapshotTimes(previous.asOf, timestamp)
    if (comparison > 0 || (comparison === 0 && previous.point?.total === current.total)) return
  }
  const next = new Map(history.value)
  saveBillingSnapshot(next, current.day, {
    day: current.day,
    snapshot_at: current.snapshot_at,
    expires_at: current.expires_at,
    total: current.total,
    observed_channels: current.observed_channels,
    total_channels: current.total_channels,
    key_only_channels: current.key_only_channels,
    unattributed_spend: current.unattributed_spend,
    unresolved_spend: current.unresolved_spend,
    partial_costs: current.partial_costs
  }, timestamp, false)
  setHistory(next)
}, { immediate: true })
</script>

<style scoped>
@media (max-width: 767px) {
  .billing-range :deep(.date-picker-dropdown) {
    width: min(22rem, 100%);
    text-align: left;
  }
}
</style>
