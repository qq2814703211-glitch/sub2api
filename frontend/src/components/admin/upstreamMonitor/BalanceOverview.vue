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
    <details v-if="info" class="border-t border-gray-200 dark:border-dark-700" @toggle="revealDay">
      <summary class="min-h-11 cursor-pointer px-4 py-3 text-sm font-medium text-gray-800 focus-visible:outline-primary-600 dark:text-gray-200 sm:px-5">
        {{ label('spendHistory') }}
      </summary>
      <div class="min-w-0 px-4 pb-4 sm:px-5">
        <header class="monitor-dates relative flex flex-wrap items-center justify-between gap-3">
          <span class="text-sm text-gray-600 dark:text-gray-300">{{ info.timezone }}</span>
          <DateRangePicker :start-date="from" :end-date="to" @change="range" />
        </header>
        <div ref="plot" class="my-4 flex gap-1 overflow-x-auto py-1">
          <button
            v-for="[date, points] of days"
            :key="date"
            :data-day="date"
            :aria-label="date + ' ' + points.map((p) => money(p.amount)).join(', ')"
            :aria-pressed="date === info.selected_day"
            class="flex min-w-max grow shrink-0 flex-col items-center gap-2 rounded-md border p-2 text-xs tabular-nums focus-visible:outline-offset-[-3px]"
            :class="
              date === info.selected_day
                ? 'border-primary-500 bg-primary-500/10 font-semibold'
                : 'border-transparent hover:bg-gray-500/10'
            "
            @click="select(date)"
          >
            <span>{{ date.slice(5) }}</span>
            <span v-for="p in points" :key="p.currency" class="whitespace-nowrap">
              {{ money(p.amount) }}
            </span>
          </button>
        </div>
        <section data-spend>
          <h3 class="mb-3 text-sm font-semibold">
            {{ label('spendOn', { date: info.selected_day }) }}
          </h3>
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
    </details>
  </section>
</template>
<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { currentBalance, useMonitorText } from './presentation'
import { monitor, dayAt, type Overview } from '@/api/admin/upstreamMonitor'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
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
type Point = Overview['series'][number]
const days = computed(() => {
  const map = new Map<string, Point[]>()
  for (const p of info.value?.series ?? []) {
    const row = map.get(p.day) ?? []
    row.push(p)
    map.set(p.day, row)
  }
  return map
})
const plot = ref<HTMLElement>()
function revealDay() {
  const box = plot.value,
    active = box?.querySelector<HTMLElement>('[aria-pressed="true"]')
  if (!box || !active) return
  const bounds = box.getBoundingClientRect(),
    point = active.getBoundingClientRect()
  if (point.left < bounds.left || point.right > bounds.right)
    box.scrollLeft += point.left - bounds.left - (bounds.width - point.width) / 2
}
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
      await nextTick()
      revealDay()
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
  select(day.value < from.value || day.value > to.value ? to.value : day.value)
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
