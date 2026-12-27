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
      <button type="button" class="btn btn-secondary btn-sm" @click="load">{{ label('retry') }}</button>
    </p>
    <details open class="border-t border-gray-200 dark:border-dark-700">
      <summary class="min-h-11 cursor-pointer px-4 py-3 text-sm font-medium text-gray-800 focus-visible:outline-primary-600 dark:text-gray-200 sm:px-5">
        {{ label('spendHistory') }}
      </summary>
      <div v-if="info" class="min-w-0 px-4 pb-4 sm:px-5">
        <header class="monitor-dates relative flex flex-wrap items-center justify-between gap-3">
          <span class="text-sm text-gray-600 dark:text-gray-300">{{ label('timezone') }} {{ info.timezone }}</span>
          <DateRangePicker :start-date="from" :end-date="to" @change="range" />
        </header>
        <SpendHistoryChart :days="days" :series="info.series" :selected-day="info.selected_day" @select="select" />
        <section data-spend class="mt-4 border-t border-gray-200 pt-3 dark:border-dark-700" :aria-busy="loading">
          <div class="mb-3 flex min-h-11 flex-wrap items-center justify-between gap-2">
            <h3 class="text-sm font-semibold" aria-live="polite">
              {{ label('spendOn', { date: info.selected_day }) }}
            </h3>
            <label v-if="days.length" class="flex flex-wrap items-center gap-x-2 text-sm text-gray-700 dark:text-gray-300">
              {{ label('spendDay') }}
              <select class="input min-h-11 w-auto tabular-nums" :value="day" @change="select(($event.target as HTMLSelectElement).value)">
                <option v-for="date in days" :key="date" :value="date">{{ date }}</option>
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
              <dd class="tabular-nums">{{ money(i.spent) }}</dd>
            </div>
          </dl>
        </section>
      </div>
      <p v-else-if="loading" class="px-4 pb-4 text-sm text-gray-600 dark:text-gray-300 sm:px-5" role="status">
        {{ t('common.loading') }}
      </p>
    </details>
  </section>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { currentBalance, useMonitorText } from './presentation'
import { monitor, dayAt, type Overview } from '@/api/admin/upstreamMonitor'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
import SpendHistoryChart from './SpendHistoryChart.vue'
const props = defineProps<{ version: number }>()
const { label, t, amount, money, problem, time, interval } = useMonitorText()
const emit = defineEmits<{ interval: [seconds: number] }>()
const info = ref<Overview>(),
  from = ref(dayAt(-6)),
  to = ref(dayAt()),
  day = ref(to.value),
  error = ref(''),
  failedAt = ref(''),
  loading = ref(false)
const balance = computed(() => currentBalance(info.value?.current_balances ?? []))
const days = computed(() => [...new Set(info.value?.series.map(({ day }) => day))].sort())
let seq = 0
onBeforeUnmount(() => { seq++ })
async function load() {
  const n = ++seq
  loading.value = true
  error.value = ''
  try {
    const next = await monitor.overview(from.value, to.value, day.value)
    if (n === seq) {
      info.value = next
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
function select(d: string) {
  if (!d || (d === day.value && (loading.value || d === info.value?.selected_day))) return
  day.value = d
  void load()
}
function range(r: { startDate: string; endDate: string }) {
  if (!r.startDate || !r.endDate || r.endDate < r.startDate) {
    error.value = label('range')
    failedAt.value = new Date().toISOString()
    return
  }
  from.value = r.startDate
  to.value = r.endDate
  if (day.value < from.value || day.value > to.value) day.value = to.value
  void load()
}
watch(() => props.version, load, { immediate: true })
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
