<template>
  <section class="card min-w-0" aria-labelledby="upmon-overview-title" :aria-busy="loading">
    <div class="flex flex-wrap items-start justify-between gap-x-8 gap-y-3 px-4 py-4 sm:px-5">
      <div data-balances class="min-w-0">
        <h2 id="upmon-overview-title" class="text-sm font-medium text-gray-600 dark:text-gray-300">
          {{ label('current') }}
        </h2>
        <p class="mt-1 break-words text-2xl font-semibold tabular-nums text-gray-900 dark:text-white">
          {{ (loading || !ready) && !info ? t('common.loading') : amount(balance.value, balance.currency) }}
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
      <button type="button" class="btn btn-secondary btn-sm" @click="load">{{ label('retry') }}</button>
    </p>
    <details open class="border-t border-gray-200 dark:border-dark-700">
      <summary class="min-h-11 cursor-pointer px-4 py-3 text-sm font-medium text-gray-800 focus-visible:outline-primary-600 dark:text-gray-200 sm:px-5">
        {{ label('spendHistory') }}
      </summary>
      <div v-if="info" class="min-w-0 px-4 pb-4 sm:px-5">
        <header class="monitor-dates relative flex flex-wrap items-center justify-between gap-3">
          <span class="text-sm text-gray-600 dark:text-gray-300">{{ label('timezone') }} {{ info.timezone }}</span>
          <DateRangePicker :start-date="from" :end-date="to" :calendar-day="calendarDay" @change="range" />
        </header>
        <SpendHistoryChart :days="days" :series="info.series" :selected-day="selectedDay" @select="emit('select', $event)" />
        <section data-spend class="mt-4 border-t border-gray-200 pt-3 dark:border-dark-700" :aria-busy="loading">
          <div class="mb-3 flex min-h-11 flex-wrap items-center justify-between gap-2">
            <h3 class="text-sm font-semibold" aria-live="polite">
              {{ label('spendOn', { date: selectedDay }) }}
            </h3>
            <label v-if="days.length" class="flex flex-wrap items-center gap-x-2 text-sm text-gray-700 dark:text-gray-300">
              {{ label('spendDay') }}
              <select class="input min-h-11 w-auto tabular-nums" :value="selectedDay" @change="emit('select', ($event.target as HTMLSelectElement).value)">
                <option v-for="date in selectableDays" :key="date" :value="date">{{ date }}</option>
              </select>
            </label>
          </div>
          <p v-if="!info.selected_spend.length" class="text-sm text-gray-600 dark:text-gray-300">{{ label('noData') }}</p>
          <dl v-else class="grid gap-x-6 gap-y-3 text-sm sm:grid-cols-2">
            <div
              v-for="i in info.selected_spend"
              :key="i.channel_id"
              class="flex flex-wrap justify-between gap-1"
            >
              <dt class="break-all">{{ i.channel_name }}</dt>
              <dd class="tabular-nums">
                <MonitorAmount
                  v-if="info.selected_day === selectedDay"
                  :value="i.spent.value"
                  :currency="i.spent.currency"
                  :estimated="i.spent.estimated"
                />
                <template v-else>{{ loading ? t('common.loading') : label('noData') }}</template>
              </dd>
            </div>
          </dl>
        </section>
      </div>
      <p v-else-if="loading || !ready" class="px-4 pb-4 text-sm text-gray-600 dark:text-gray-300 sm:px-5" role="status">
        {{ t('common.loading') }}
      </p>
    </details>
  </section>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { currentBalance, useMonitorText } from './presentation'
import { monitor, type Overview } from '@/api/admin/upstreamMonitor'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
import MonitorAmount from './MonitorAmount.vue'
import SpendHistoryChart from './SpendHistoryChart.vue'
const props = defineProps<{ version: number; day: string; today?: string; ready: boolean }>()
const { label, t, amount, problem, time, interval } = useMonitorText()
const emit = defineEmits<{ interval: [seconds: number]; select: [day: string]; calendar: [today: string] }>()
const info = ref<Overview>()
const customRange = ref<{ startDate: string; endDate: string }>()
const error = ref('')
const failedAt = ref('')
const loading = ref(false)
const calendarDay = computed(() => props.today || '')
const from = computed(() => customRange.value?.startDate || weekStart(calendarDay.value))
const to = computed(() => customRange.value?.endDate || calendarDay.value)
const selectedDay = computed(() => props.day || info.value?.selected_day || calendarDay.value)
const balance = computed(() => currentBalance(info.value?.current_balances ?? []))
const days = computed(() => [...new Set(info.value?.series.map(({ day }) => day))].sort())
const selectableDays = computed(() => [...new Set([...days.value, selectedDay.value])].filter(Boolean).sort())
let seq = 0
onBeforeUnmount(() => { seq++ })

function weekStart(day: string) {
  if (!day) return ''
  const date = new Date(day + 'T00:00:00Z')
  date.setUTCDate(date.getUTCDate() - 6)
  return date.toISOString().slice(0, 10)
}

async function load() {
  const n = ++seq
  const day = props.day || calendarDay.value
  loading.value = true
  error.value = ''
  try {
    const next = await monitor.overview(from.value, to.value, day)
    if (n === seq) {
      info.value = next
      if (!calendarDay.value && !day) emit('calendar', next.selected_day)
      if (next.default_refresh_interval_seconds) emit('interval', next.default_refresh_interval_seconds)
    }
  } catch (e) {
    if (n === seq) {
      error.value = problem(e)
      failedAt.value = new Date().toISOString()
    }
  } finally {
    if (n === seq) loading.value = false
  }
}
function range(r: { startDate: string; endDate: string }) {
  if (!r.startDate || !r.endDate || r.endDate < r.startDate || (calendarDay.value && r.endDate > calendarDay.value)) {
    error.value = label('range')
    failedAt.value = new Date().toISOString()
    return
  }
  customRange.value = r
  if (selectedDay.value < r.startDate || selectedDay.value > r.endDate) emit('select', r.endDate)
}
watch([() => props.ready, () => props.version, () => props.day, from, to], () => {
  if (props.ready) void load()
}, { immediate: true })
</script>
<style scoped>
.monitor-dates :deep(.relative) {
  position: static;
}
.monitor-dates :deep(.date-picker-dropdown) {
  left: auto;
  right: 0;
  min-width: 0;
  width: min(320px, 100%);
}
.monitor-dates :deep(.date-picker-field) {
  min-width: 0;
}
@media (max-width: 480px) {
  .monitor-dates :deep(.date-picker-custom) {
    display: grid;
  }
  .monitor-dates :deep(.date-picker-separator) {
    display: none;
  }
}
</style>
