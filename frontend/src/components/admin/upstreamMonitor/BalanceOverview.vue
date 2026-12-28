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
        <div>
          <dt class="text-xs text-gray-600 dark:text-gray-300">{{ label('defaultRefresh') }}</dt>
          <dd class="mt-1 font-medium">{{ interval(info.default_refresh_interval_seconds) }}</dd>
        </div>
        <div v-if="info.as_of">
          <dt class="text-xs text-gray-600 dark:text-gray-300">{{ label('overviewReadAt') }}</dt>
          <dd class="mt-1 tabular-nums"><time :datetime="info.as_of">{{ time(info.as_of) }}</time></dd>
        </div>
      </dl>
    </div>
    <p v-if="error" role="alert" class="mx-4 mb-4 flex flex-wrap items-center gap-2 text-sm text-red-700 dark:text-red-300 sm:mx-5">
      <span>{{ label('overviewError', { issue: error, time: time(failedAt) }) }}</span>
      <button type="button" class="btn btn-secondary btn-sm" @click="loadOverview">{{ label('retry') }}</button>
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
          <div v-if="historyFailures.length" class="mt-3 flex flex-wrap items-center gap-2 text-sm text-red-700 dark:text-red-300">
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
import { monitor, type BillingSeriesPoint, type DailyProfit, type Overview, type Summary } from '@/api/admin/upstreamMonitor'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
import MonitorAmount from './MonitorAmount.vue'
import ProfitMetrics from './ProfitMetrics.vue'
import SpendHistoryChart from './SpendHistoryChart.vue'

type DateRange = { startDate: string; endDate: string }
// A successful range read makes the day selectable even when its point is absent.
type BillingSnapshot = { point: BillingSeriesPoint | null; asOf: string; historyLoaded: boolean }

const props = defineProps<{
  version: number
  manualVersion: number
  day: string
  requestedDay: string
  today?: string
  channels: Summary[]
  dayReport: DailyProfit | null
  dayLoading: boolean
  dayError: boolean
}>()
const { label, t, amount, problem, time, interval } = useMonitorText()
const emit = defineEmits<{ interval: [seconds: number]; select: [day: string]; calendar: [today: string] }>()
const info = ref<Overview>()
const customRange = ref<DateRange>()
const maxRangeDays = 366
const historyBlockDays = 7
const dayMilliseconds = 86_400_000
const rangeError = ref('')
const error = ref('')
const failedAt = ref('')
const loading = ref(true)
const historyLoading = ref(false)
const historyTimezone = ref('')
const historyFailures = ref<DateRange[]>([])
const history = shallowRef(new Map<string, BillingSnapshot>())
const calendarDay = computed(() => props.today || '')
const from = computed(() => customRange.value?.startDate || addDays(calendarDay.value, 1 - historyBlockDays))
const to = computed(() => customRange.value?.endDate || calendarDay.value)
const selectedDay = computed(() => props.day || info.value?.selected_day || calendarDay.value)
const balance = computed(() => currentBalance(info.value?.current_balances ?? []))
const calendarTimezone = computed(() => historyTimezone.value || props.dayReport?.timezone || info.value?.timezone)
const totalDays = computed(() => countDays(from.value, to.value))
const days = computed(() => [...history.value].filter(([day, snapshot]) =>
  snapshot.historyLoaded && day >= from.value && day <= to.value).map(([day]) => day).sort())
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
  history.value.get(point.day)?.historyLoaded && point.day >= from.value && point.day <= to.value &&
  (point.total.site_spend != null || point.total.upstream_cost != null)))
const billingChannels = computed(() => {
  const names = new Map((info.value?.current_balances ?? []).map(({ channel_id, channel_name }) => [String(channel_id), channel_name]))
  for (const { id, name, display_name } of props.channels) names.set(String(id), display_name || name)
  for (const id of Object.keys(report.value?.channels ?? {})) {
    if (!names.has(id)) names.set(id, label('channelNumber', { id }))
  }
  const rawSpends = new Map((info.value?.selected_day === selectedDay.value ? info.value.selected_spend : [])
    .map(({ channel_id, spent }) => [String(channel_id), spent]))
  return Array.from(names, ([id, name]) => {
    const raw = rawSpends.get(id)
    const cost = report.value?.channels[id]?.upstream_cost
    return { id, name, raw: cost == null && raw?.value != null ? raw : undefined }
  })
})
let overviewRequest: AbortController | undefined
let historyRequest: AbortController | undefined
onBeforeUnmount(() => {
  overviewRequest?.abort()
  historyRequest?.abort()
})

function addDays(day: string, delta: number) {
  if (!day) return ''
  return new Date(Date.parse(day) + delta * dayMilliseconds).toISOString().slice(0, 10)
}

function countDays(start: string, end: string) {
  return (Date.parse(end) - Date.parse(start)) / dayMilliseconds + 1
}

function saveBillingSnapshot(next: Map<string, BillingSnapshot>, day: string, point: BillingSeriesPoint | null, timestamp: string, historyLoaded: boolean) {
  // Both endpoints send UTC timestamps with up to nine fractional digits.
  const asOf = timestamp.replace(/(?:\.(\d+))?Z$/, (_, fraction: string = '') => `.${fraction.padEnd(9, '0')}Z`)
  const previous = next.get(day)
  const latest = previous && (previous.asOf > asOf || (previous.asOf === asOf && historyLoaded)) ? previous : { point, asOf }
  next.set(day, { ...latest, historyLoaded: historyLoaded || previous?.historyLoaded === true })
}

async function loadOverview() {
  overviewRequest?.abort()
  const request = new AbortController()
  overviewRequest = request
  const day = props.requestedDay
  loading.value = true
  error.value = ''
  try {
    const next = await monitor.overview('', '', day, request.signal)
    if (request.signal.aborted) return
    info.value = next
    const today = next.today || (!day ? next.selected_day : '')
    if (today) emit('calendar', today)
    if (next.default_refresh_interval_seconds) emit('interval', next.default_refresh_interval_seconds)
  } catch (e) {
    if (!request.signal.aborted) {
      error.value = problem(e)
      failedAt.value = new Date().toISOString()
    }
  } finally {
    if (!request.signal.aborted) loading.value = false
  }
}

function rangeBlocks(start: string, end: string) {
  const blocks: DateRange[] = []
  for (let last = end; last >= start;) {
    const blockStart = addDays(last, 1 - historyBlockDays)
    const first = blockStart < start ? start : blockStart
    blocks.push({ startDate: first, endDate: last })
    last = addDays(first, -1)
  }
  return blocks
}

async function loadHistory(blocks: DateRange[], failures: DateRange[] = []) {
  historyRequest?.abort()
  const request = new AbortController()
  historyRequest = request
  historyLoading.value = true
  historyFailures.value = failures
  for (const block of blocks) {
    try {
      const result = await monitor.billingHistory(block.startDate, block.endDate, request.signal)
      if (request.signal.aborted) return
      historyTimezone.value = result.timezone
      const points = new Map(result.billing_series.map(point => [point.day, point]))
      const next = new Map(history.value)
      for (let day = block.startDate; day <= block.endDate; day = addDays(day, 1)) {
        saveBillingSnapshot(next, day, points.get(day) ?? null, result.as_of, true)
      }
      history.value = next
    } catch {
      if (request.signal.aborted) return
      historyFailures.value = [...historyFailures.value, block]
    }
  }
  historyLoading.value = false
}

function retryHistory() {
  void loadHistory(historyFailures.value)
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
watch([() => props.version, () => props.requestedDay], () => void loadOverview(), { immediate: true })
watch([from, to, () => props.version, () => props.manualVersion], ([start, end, , manual], [previousStart, previousEnd, , previousManual]) => {
  if (!start || !end) return
  const changedRange = start !== previousStart || end !== previousEnd
  if (changedRange) {
    history.value = new Map([...history.value].filter(([date]) => date >= start && date <= end))
  }
  if (changedRange || manual !== previousManual) {
    void loadHistory(rangeBlocks(start, end))
    return
  }
  if (historyLoading.value) return
  const yesterday = addDays(calendarDay.value, -1)
  if (end < yesterday) return
  const first = start > yesterday ? start : yesterday
  const priorFailures = historyFailures.value.flatMap(block => block.startDate < first ? [{
    startDate: block.startDate,
    endDate: block.endDate < first ? block.endDate : addDays(first, -1)
  }] : [])
  void loadHistory(rangeBlocks(first, end), priorFailures)
}, { immediate: true })
watch([report, from, to], ([current, start, end]) => {
  if (!current || current.day < start || current.day > end) return
  const next = new Map(history.value)
  saveBillingSnapshot(next, current.day, current, current.as_of, false)
  history.value = next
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
