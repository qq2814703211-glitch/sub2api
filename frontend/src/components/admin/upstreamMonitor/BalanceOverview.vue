<template>
  <div class="grid min-w-0 gap-4 xl:grid-cols-[minmax(0,2fr)_minmax(16rem,1fr)]">
    <section class="card min-w-0 p-5" :aria-busy="loading">
      <header class="monitor-dates relative flex flex-wrap items-center justify-between gap-3">
        <h2 class="font-semibold">{{ label('overview') }}</h2>
        <DateRangePicker :start-date="from" :end-date="to" @change="range" />
      </header>
      <p v-if="error" role="alert">
        {{ error }}
        <button class="btn btn-secondary btn-sm" @click="load">{{ label('retry') }}</button>
      </p>
      <p v-if="loading" role="status">{{ t('common.loading') }}</p>
      <template v-if="info">
        <div ref="plot" class="my-4 flex gap-2 overflow-x-auto py-1">
          <button
            v-for="[date, points] of days"
            :key="date"
            :data-day="date"
            :aria-label="date + ' ' + points.map((p) => money(p.amount)).join(', ')"
            :aria-pressed="date === info.selected_day"
            class="flex min-w-max grow shrink-0 flex-col items-center gap-2 rounded-xl border p-2 text-xs tabular-nums focus-visible:outline-offset-[-3px]"
            :class="
              date === info.selected_day
                ? 'border-primary-500 bg-primary-500/10 font-semibold'
                : 'border-transparent hover:bg-gray-500/10'
            "
            @click="select(date)"
          >
            <span class="flex h-20 items-end gap-1" aria-hidden="true">
              <span
                v-for="p in points"
                :key="p.currency"
                class="w-3 rounded-t"
                :class="
                  p.amount.value == null
                    ? 'bg-gray-400'
                    : date === info.selected_day
                      ? 'bg-primary-500'
                      : 'bg-primary-400/60'
                "
                :style="{ height: height(p) }"
              />
            </span>
            <span>{{ date.slice(5) }}</span>
            <span v-for="p in points" :key="p.currency" class="whitespace-nowrap">
              {{ money(p.amount) }}
            </span>
          </button>
        </div>
        <section data-spend>
          <h3 class="mb-3 text-sm font-semibold">
            {{ info.selected_day }} · {{ label('spend') }}
            <span class="font-normal">{{ info.timezone }}</span>
          </h3>
          <dl class="grid gap-x-6 gap-y-3 text-sm sm:grid-cols-2">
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
      </template>
    </section>
    <CurrentBalances v-if="info" :items="info.current_balances" />
  </div>
</template>
<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { useMonitorText } from './presentation'
import { monitor, dayAt, type Overview } from '@/api/admin/upstreamMonitor'
import CurrentBalances from './CurrentBalances.vue'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
const props = defineProps<{ version: number }>()
const { label, t, money, problem } = useMonitorText()
const info = ref<Overview>(),
  from = ref(dayAt(-6)),
  to = ref(dayAt()),
  day = ref(to.value),
  error = ref(''),
  loading = ref(false)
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
const peaks = computed(() => {
  const map = new Map<string, number>()
  for (const p of info.value?.series ?? [])
    map.set(p.currency, Math.max(map.get(p.currency) ?? 0, Number(p.amount.value)))
  return map
})
function height(p: Point) {
  return p.amount.value === null
    ? '1px'
    : Math.max(3, (Number(p.amount.value) / (peaks.value.get(p.currency) || 1)) * 100) + '%'
}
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
async function load() {
  const n = ++seq
  loading.value = true
  error.value = ''
  try {
    const next = await monitor.overview(from.value, to.value, day.value)
    if (n === seq) {
      info.value = next
      await nextTick()
      revealDay()
    }
  } catch (e) {
    if (n === seq) error.value = problem(e)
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
    return
  }
  from.value = r.startDate
  to.value = r.endDate
  info.value = undefined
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
