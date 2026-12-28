<template>
  <div class="mt-4" data-bill-chart>
    <p v-if="!hasData" class="text-sm text-gray-600 dark:text-gray-300">
      {{ label('billChartEmpty') }}
    </p>
    <figure v-else>
      <figcaption class="text-sm font-semibold text-gray-900 dark:text-gray-100">
        {{ label('billChartTitle') }}
      </figcaption>
      <ul class="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs text-gray-700 dark:text-gray-300">
        <li v-for="item in legend" :key="item" class="flex items-center gap-1.5">
          <span class="h-2.5 w-2.5 shrink-0 rounded-sm" :style="{ backgroundColor: colors[item] }" aria-hidden="true" />
          {{ label(segmentLabels[item]) }}
        </li>
        <li v-if="hasCostOnly" class="flex items-center gap-1.5">
          <span class="mx-0.5 h-2 w-2 shrink-0 rotate-45" :style="{ backgroundColor: colors.cost }" aria-hidden="true" />
          {{ label('billChartCostOnly') }}
        </li>
      </ul>
      <div
        class="mt-2 h-44 rounded-sm focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-600 sm:h-52"
        data-bill-chart-plot
        tabindex="0"
        role="group"
        :aria-label="label('billChartTitle')"
        :aria-describedby="hintId"
        @keydown="moveSelection"
        @mouseleave="hoveredDay = ''"
      >
        <Bar ref="bar" class="cursor-pointer" :data="data" :options="options" :plugins="[dayMarks]" aria-hidden="true" />
      </div>
      <p :id="hintId" class="mt-1 text-xs text-gray-600 dark:text-gray-300">{{ label('billChartHint') }}</p>
      <span class="sr-only" aria-live="polite">{{ label('billChartSelected', { day: selectedDay }) }}</span>
      <div class="mt-3 border-t border-gray-200 pt-3 dark:border-dark-700" data-bill-chart-detail>
        <time :datetime="activeDay" class="text-sm font-semibold tabular-nums text-gray-900 dark:text-gray-100">
          {{ activeDay }}
        </time>
        <dl class="mt-2 grid grid-cols-2 gap-x-3 gap-y-2 sm:grid-cols-3" :class="fields.length === 6 ? 'xl:grid-cols-6' : 'xl:grid-cols-5'">
          <div v-for="field in fields" :key="field.key" class="min-w-0">
            <dt class="text-xs text-gray-600 dark:text-gray-300">{{ label(field.label) }}</dt>
            <dd
              class="mt-0.5 text-sm font-medium tabular-nums [overflow-wrap:anywhere]"
              :data-bill-chart-field="field.key"
            >
              <MonitorAmount
                :value="field.value"
                currency="USD"
                :kind="field.key === 'profit' || field.key === 'deficit' ? 'profit' : undefined"
                :estimated="field.estimated"
                :description="field.description"
              />
            </dd>
          </div>
        </dl>
        <p v-if="coverage.length" class="mt-2 flex flex-wrap gap-x-2 gap-y-1 text-xs text-gray-600 dark:text-gray-300">
          <span v-for="note in coverage" :key="note">{{ note }}</span>
        </p>
      </div>
    </figure>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useMutationObserver } from '@vueuse/core'
import { BarElement, CategoryScale, Chart as ChartJS, LinearScale, type ChartData, type ChartOptions, type Plugin } from 'chart.js'
import { Bar } from 'vue-chartjs'
import type { BillingSeriesPoint, ProfitMetric } from '@/api/admin/upstreamMonitor'
import { isDarkSurface } from '@/features/universe/theme'
import { useMonitorText } from './presentation'
import MonitorAmount from './MonitorAmount.vue'

ChartJS.register(BarElement, CategoryScale, LinearScale)

const props = defineProps<{ days: string[]; billingSeries: BillingSeriesPoint[]; selectedDay: string }>()
const emit = defineEmits<{ select: [day: string] }>()
const { label } = useMonitorText()
const { locale } = useI18n()
const hintId = useId()
const hoveredDay = ref('')
const bar = ref<{ chart?: ChartJS } | null>(null)
const dark = ref(isDarkSurface())
useMutationObserver(
  () => typeof document === 'undefined' ? null : document.documentElement,
  () => { dark.value = isDarkSurface() },
  { attributes: true, attributeFilter: ['class', 'data-universe-theme'] }
)

const colors = computed(() => dark.value ? {
  cost: '#e9a16c', profit: '#4dbb99', unattributed: '#8a9ab2', deficit: '#f17b86', unresolved: '#65758c',
  zero: '#94a3b8', active: '#ff8447', selection: '#ff844720', text: '#cbd5e1', grid: '#475569', baseline: '#94a3b8'
} : {
  cost: '#9a4f21', profit: '#147d64', unattributed: '#718096', deficit: '#b33445', unresolved: '#b4becb',
  zero: '#64748b', active: '#9a3b00', selection: '#9a3b0015', text: '#475569', grid: '#e2e8f0', baseline: '#94a3b8'
})

const segmentLabels = {
  cost: 'billChartCostSegment',
  profit: 'billChartProfitSegment',
  unattributed: 'billChartUnattributed',
  deficit: 'billChartDeficit',
  unresolved: 'billChartUnresolvedSegment'
} as const
const segments = ['cost', 'profit', 'unresolved', 'unattributed', 'deficit'] as const

function hasPartialCosts(point: BillingSeriesPoint) {
  return point.partial_costs ?? (point.observed_channels < point.total_channels || point.key_only_channels > 0 ||
    point.total.missing_costs || point.total.key_only || point.total.cost_source === 'snapshot' ||
    (point.total.partial && point.unattributed_spend !== null && Number(point.unattributed_spend) === 0))
}

function billingAmounts(point: BillingSeriesPoint) {
  const { site_spend: siteSpend, upstream_cost: upstreamCost } = point.total
  const { unattributed_spend: unattributed, unresolved_spend: unresolvedSpend } = point
  // Keep the ledger's decimal precision through all differences. Only the canvas uses numbers.
  const scale = Math.max(2, ...[siteSpend, upstreamCost, unattributed, unresolvedSpend].map((value) => value?.split('.')[1]?.length ?? 0))
  function units(value: string | null | undefined) {
    if (value == null) return null
    const [whole, fraction = ''] = value.split('.')
    return BigInt(whole + fraction.padEnd(scale, '0'))
  }
  function decimal(value: bigint | null) {
    if (value === null) return null
    const digits = (value < 0n ? -value : value).toString().padStart(scale + 1, '0')
    const fraction = digits.slice(-scale).replace(/0+$/, '').padEnd(2, '0')
    return (value < 0n ? '-' : '') + digits.slice(0, -scale) + '.' + fraction
  }
  const sale = units(siteSpend)
  const cost = units(upstreamCost)
  const unknown = units(unattributed)
  const attributed = sale === null || unknown === null || unknown < 0n || sale < unknown ? null : sale - unknown
  // Older responses lack the split. When attribution is known but cost coverage
  // is incomplete, leave those sales pending until the split is available.
  const pending = units(unresolvedSpend) ?? (unresolvedSpend === undefined && !hasPartialCosts(point) ? 0n : null)
  const covered = attributed === null || pending === null || pending < 0n || attributed < pending ? null : attributed - pending
  const difference = covered === null || cost === null ? null : covered - cost
  const deficit = difference === null ? null : difference < 0n ? difference : 0n
  const chartValue = (value: bigint | null) => value === null ? null : Number(decimal(value))

  return {
    profit: decimal(sale === null || cost === null ? null : sale - cost),
    unresolved: unresolvedSpend && pending !== null && pending > 0n ? unresolvedSpend : null,
    deficit: decimal(deficit),
    saleZero: sale === 0n,
    costOnly: sale === null && cost !== null,
    chart: {
      cost: chartValue(difference === null ? null : difference < 0n ? covered : cost),
      profit: chartValue(difference === null ? null : difference > 0n ? difference : 0n),
      unresolved: chartValue(difference === null ? attributed ?? sale : pending === 0n ? null : pending),
      unattributed: chartValue(attributed === null ? null : unknown),
      deficit: chartValue(deficit)
    }
  }
}

const entries = computed(() => new Map(props.billingSeries.map((point) => [point.day, { point, amounts: billingAmounts(point) }])))
const chartDays = computed(() => props.days.map((day) => entries.value.get(day)))
const hasData = computed(() => chartDays.value.some((entry) => entry &&
  (entry.point.total.site_spend !== null || entry.point.total.upstream_cost !== null)))
const hasCostOnly = computed(() => chartDays.value.some((entry) => entry?.amounts.costOnly))
const legend = computed(() => segments.filter((segment) => segment !== 'unresolved' ||
  chartDays.value.some((entry) => (entry?.amounts.chart.unresolved ?? 0) > 0)))
const selectedIndex = computed(() => props.days.indexOf(props.selectedDay))
const activeDay = computed(() => hoveredDay.value && props.days.includes(hoveredDay.value)
  ? hoveredDay.value : props.selectedDay || props.days[props.days.length - 1])
const activeEntry = computed(() => entries.value.get(activeDay.value))
const multipleYears = computed(() => props.days[0]?.slice(0, 4) !== props.days[props.days.length - 1]?.slice(0, 4))
const axisNumber = computed(() => new Intl.NumberFormat(locale.value, { maximumSignificantDigits: 3 }))
const compactAxisNumber = computed(() => new Intl.NumberFormat(locale.value, {
  notation: 'scientific', maximumSignificantDigits: 2
}))
watch(selectedIndex, () => bar.value?.chart?.draw(), { flush: 'post' })

function costDescription(metric: ProfitMetric | undefined) {
  const source = metric?.cost_source
  if (metric?.cost_estimated) {
    if (source === 'api_key') return label('profit.estimatedKeyProbe')
    if (source === 'mixed') return label('profit.mixedEstimatedCost')
    if (!source) return label('profit.estimatedCost')
  }
  return source ? label('profit.costSources.' + source) : ''
}

const fields = computed(() => {
  const metric = activeEntry.value?.point.total
  const amounts = activeEntry.value?.amounts
  const description = costDescription(metric)
  const inferred = metric?.inferred ? label('profit.inferred') : ''

  return [
    { key: 'sale', label: 'billChartSale', value: metric?.site_spend },
    {
      key: 'cost', label: 'billChartCost',
      value: metric?.upstream_cost, estimated: metric?.cost_estimated, description
    },
    {
      key: 'profit', label: 'billChartProfit',
      value: amounts?.profit, estimated: metric?.cost_estimated, description
    },
    { key: 'unattributed', label: 'billChartUnattributed', value: activeEntry.value?.point.unattributed_spend },
    ...(amounts?.unresolved ? [{
      key: 'unresolved', label: 'billChartUnresolvedSegment', value: amounts.unresolved,
      estimated: metric?.inferred, description: inferred
    }] : []),
    {
      key: 'deficit', label: 'billChartDeficit', value: amounts?.deficit,
      estimated: metric?.cost_estimated || metric?.inferred,
      description: [description, inferred].filter(Boolean).join(' ')
    }
  ]
})
const coverage = computed(() => {
  const entry = activeEntry.value
  if (!entry) return []
  const { point, amounts } = entry
  const notes = [label('profit.coverage', { observed: point.observed_channels, total: point.total_channels })]
  if (point.key_only_channels) notes.push(label('profit.keyOnlyCoverage', { count: point.key_only_channels }))
  if (hasPartialCosts(point) && point.total.upstream_cost !== null) {
    notes.push(label(amounts.profit === null ? 'billChartPartialCostsWithoutProfit' : 'billChartPartialCosts'))
  }
  if (amounts.costOnly) notes.push(label('billChartCostOnly'))
  else if (point.total.reason) notes.push(label('profit.reasons.' + point.total.reason))
  if (point.total.cost_estimated || point.total.inferred) notes.push(label('profit.estimateNote'))
  return notes
})

const data = computed<ChartData<'bar', (number | null)[], string>>(() => ({
  labels: props.days,
  datasets: segments.map((segment) => ({
    label: segment,
    data: chartDays.value.map((entry) => entry?.amounts.chart[segment] ?? null),
    backgroundColor: colors.value[segment],
    hoverBackgroundColor: colors.value[segment],
    maxBarThickness: 28
  }))
}))

function moveSelection(event: KeyboardEvent) {
  if (event.target !== event.currentTarget) return
  const last = props.days.length - 1
  const current = selectedIndex.value
  let index: number
  switch (event.key) {
    case 'ArrowLeft': index = current < 0 ? last : Math.max(0, current - 1); break
    case 'ArrowRight': index = Math.min(current + 1, last); break
    case 'Home': index = 0; break
    case 'End': index = last; break
    default: return
  }
  event.preventDefault()
  hoveredDay.value = ''
  if (props.days[index] && index !== current) emit('select', props.days[index])
}

const options = computed<ChartOptions<'bar'>>(() => ({
  maintainAspectRatio: false,
  animation: false,
  onClick(event, _elements, chart) {
    if (event.x === null) return
    const index = chart.scales.x.getValueForPixel(event.x)
    const day = index === undefined ? undefined : props.days[index]
    if (day) {
      hoveredDay.value = ''
      emit('select', day)
    }
  },
  plugins: { legend: { display: false }, tooltip: { enabled: false } },
  scales: {
    x: {
      stacked: true,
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
      stacked: true,
      beginAtZero: true,
      grace: '5%',
      border: { display: false },
      grid: { color: colors.value.grid, tickLength: 4 },
      ticks: {
        color: colors.value.text,
        maxTicksLimit: 5,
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
  id: 'upstream-billing-days',
  afterEvent(chart, { event, replay, inChartArea }) {
    if (replay || (event.type !== 'mousemove' && event.type !== 'mouseout')) return
    const index = inChartArea && event.x !== null ? chart.scales.x.getValueForPixel(event.x) : undefined
    hoveredDay.value = index === undefined ? '' : props.days[index] ?? ''
  },
  beforeDatasetsDraw(chart) {
    const { ctx, chartArea, scales: { x, y } } = chart
    ctx.save()
    if (selectedIndex.value >= 0) {
      const width = chartArea.width / props.days.length
      const center = x.getPixelForValue(selectedIndex.value)
      ctx.fillStyle = colors.value.selection
      ctx.fillRect(center - width / 2, chartArea.top, width, chartArea.height)
    }
    // Keep the zero line visible even when tick spacing omits its label.
    const zeroY = y.getPixelForValue(0)
    ctx.strokeStyle = colors.value.baseline
    ctx.lineWidth = 1
    ctx.beginPath()
    ctx.moveTo(chartArea.left, zeroY)
    ctx.lineTo(chartArea.right, zeroY)
    ctx.stroke()
    ctx.restore()
  },
  afterDatasetsDraw(chart) {
    const { ctx, chartArea, scales: { x, y } } = chart
    const zeroY = y.getPixelForValue(0)
    const radius = Math.min(3, chartArea.width / props.days.length / 4)
    const diamond = radius * 1.5
    const markerY = chartArea.top + diamond + 3
    ctx.save()
    ctx.lineWidth = 1.5
    chartDays.value.forEach((entry, index) => {
      const amounts = entry?.amounts
      if (!amounts?.saleZero && !amounts?.costOnly) return
      const center = x.getPixelForValue(index)
      if (amounts.costOnly) {
        ctx.fillStyle = colors.value.cost
        ctx.beginPath()
        ctx.moveTo(center, markerY - diamond)
        ctx.lineTo(center + diamond, markerY)
        ctx.lineTo(center, markerY + diamond)
        ctx.lineTo(center - diamond, markerY)
        ctx.closePath()
        ctx.fill()
      } else {
        ctx.strokeStyle = index === selectedIndex.value ? colors.value.active : colors.value.zero
        ctx.beginPath()
        ctx.arc(center, zeroY, radius, 0, Math.PI * 2)
        ctx.stroke()
      }
    })
    ctx.restore()
  }
}
</script>
