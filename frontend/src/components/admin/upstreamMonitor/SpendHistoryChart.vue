<template>
  <div class="mt-4">
    <p v-if="!plots.length" class="text-sm text-gray-600 dark:text-gray-300">
      {{ label('noSpendHistory') }}
    </p>
    <template v-else>
      <p class="text-xs text-gray-600 dark:text-gray-300">{{ label('spendChartKey') }}</p>
      <figure v-for="plot in plots" :key="plot.currency" class="mt-3">
        <figcaption class="flex flex-wrap justify-between gap-x-3 text-sm">
          <span class="font-semibold text-gray-900 dark:text-gray-100">
            {{ label('dailySpendIn', { currency: plot.currency || label('unknownSpendCurrency') }) }}
          </span>
          <span class="tabular-nums text-gray-700 dark:text-gray-300">
            <time :datetime="selectedDay">{{ selectedDay }}</time> ·
            <MonitorAmount
              :value="plot.values[selectedIndex]?.value"
              :currency="plot.currency"
              :estimated="plot.values[selectedIndex]?.estimated"
            />
          </span>
        </figcaption>
        <div class="mt-1 h-32 sm:h-36">
          <Bar :data="plot.data" :options="options" :plugins="[dayMarks]" aria-hidden="true" />
        </div>
      </figure>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useMutationObserver } from '@vueuse/core'
import { BarElement, CategoryScale, Chart as ChartJS, LinearScale, Tooltip, type ChartOptions, type Plugin } from 'chart.js'
import { Bar } from 'vue-chartjs'
import type { Money, Overview } from '@/api/admin/upstreamMonitor'
import { isDarkSurface } from '@/features/universe/theme'
import { useMonitorText } from './presentation'
import MonitorAmount from './MonitorAmount.vue'

ChartJS.register(BarElement, CategoryScale, LinearScale, Tooltip)

const props = defineProps<{ days: string[]; series: Overview['series']; selectedDay: string }>()
const emit = defineEmits<{ select: [day: string] }>()
const { amount, label } = useMonitorText()
const { locale } = useI18n()
const dark = ref(isDarkSurface())
useMutationObserver(
  () => typeof document === 'undefined' ? null : document.documentElement,
  () => { dark.value = isDarkSurface() },
  { attributes: true, attributeFilter: ['class', 'data-universe-theme'] }
)

const colors = computed(() => dark.value ? {
  bar: '#94a3b8', active: '#ff8447', selection: '#ff844720', text: '#cbd5e1', grid: '#475569'
} : {
  bar: '#64748b', active: '#9a3b00', selection: '#9a3b0015', text: '#475569', grid: '#cbd5e1'
})

const selectedIndex = computed(() => props.days.indexOf(props.selectedDay))
const multipleYears = computed(() => props.days[0]?.slice(0, 4) !== props.days.at(-1)?.slice(0, 4))
const axisNumber = computed(() => new Intl.NumberFormat(locale.value, { maximumSignificantDigits: 3 }))
const compactAxisNumber = computed(() => new Intl.NumberFormat(locale.value, {
  notation: 'scientific', maximumSignificantDigits: 2
}))
const plots = computed(() => {
  const byCurrency = new Map<string, Map<string, Money>>()
  for (const { currency, day, amount } of props.series) {
    if (amount.value == null) continue
    const values = byCurrency.get(currency) ?? new Map<string, Money>()
    values.set(day, amount)
    byCurrency.set(currency, values)
  }
  return [...byCurrency.keys()].sort().map((currency) => {
    const values = props.days.map((day) => byCurrency.get(currency)?.get(day) ?? null)
    return {
      currency,
      values,
      data: {
        labels: props.days,
        datasets: [{
          label: currency,
          data: values.map((point) => point?.value == null ? null : Number(point.value)),
          backgroundColor: values.map((_, index) => index === selectedIndex.value ? colors.value.active : colors.value.bar),
          maxBarThickness: 26
        }]
      }
    }
  })
})

const options = computed<ChartOptions<'bar'>>(() => ({
  maintainAspectRatio: false,
  animation: false,
  onClick(event, _elements, chart) {
    if (event.x === null) return
    const index = chart.scales.x?.getValueForPixel(event.x)
    const day = index === undefined ? undefined : props.days[index]
    if (day) emit('select', day)
  },
  onHover(event) {
    if (event.native?.target instanceof HTMLCanvasElement) event.native.target.style.cursor = 'pointer'
  },
  plugins: {
    legend: { display: false },
    tooltip: {
      displayColors: false,
      callbacks: {
        label: ({ dataset, dataIndex }) => {
          const point = plots.value.find(({ currency }) => currency === dataset.label)?.values[dataIndex]
          const value = amount(point?.value, dataset.label ?? '')
          return point?.estimated ? value + '*' : value
        }
      }
    }
  },
  scales: {
    x: {
      grid: { display: false },
      border: { color: colors.value.grid },
      ticks: {
        color: colors.value.text,
        maxRotation: 0,
        autoSkipPadding: 12,
        callback: (value) => props.days[Number(value)]?.slice(multipleYears.value ? 2 : 5)
      }
    },
    y: {
      beginAtZero: true,
      grace: '5%',
      // Reserve the same width in each currency plot so the date columns align.
      afterFit(scale) { scale.width = 58 },
      border: { display: false },
      grid: { color: colors.value.grid, tickLength: 4 },
      ticks: {
        color: colors.value.text,
        maxTicksLimit: 4,
        callback: (value) => {
          const num = Number(value)
          return ((Math.abs(num) >= 10000 || (num !== 0 && Math.abs(num) < 0.001))
            ? compactAxisNumber.value : axisNumber.value).format(num)
        }
      }
    }
  }
}))

const dayMarks: Plugin<'bar'> = {
  id: 'upstream-spend-days',
  beforeDatasetsDraw(chart) {
    if (selectedIndex.value < 0) return
    const { ctx, chartArea, scales: { x } } = chart
    const width = chartArea.width / props.days.length
    const center = x.getPixelForValue(selectedIndex.value)
    ctx.save()
    ctx.fillStyle = colors.value.selection
    ctx.fillRect(center - width / 2, chartArea.top, width, chartArea.height)
    ctx.restore()
  },
  afterDatasetsDraw(chart) {
    const { ctx, scales: { x, y } } = chart
    const zeroY = y.getPixelForValue(0)
    const marks = chart.data.datasets[0]?.data ?? []
    const radius = Math.min(3, chart.chartArea.width / props.days.length / 4)
    ctx.save()
    ctx.lineWidth = 1.5
    marks.forEach((value, index) => {
      if (value !== 0) return
      ctx.strokeStyle = index === selectedIndex.value ? colors.value.active : colors.value.bar
      ctx.beginPath()
      ctx.arc(x.getPixelForValue(index), zeroY, radius, 0, Math.PI * 2)
      ctx.stroke()
    })
    ctx.restore()
  }
}
</script>
