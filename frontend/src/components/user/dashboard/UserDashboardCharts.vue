<template>
  <section class="card min-w-0 p-4 sm:p-5" :aria-label="t('dashboard.tokenUsageTrend')">
    <div class="mb-4 flex flex-wrap items-center justify-between gap-2">
      <div>
        <h2 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('dashboard.tokenUsageTrend') }}</h2>
        <p v-if="trend.length" class="mt-1 text-xl font-semibold tabular-nums text-gray-900 dark:text-white">
          {{ total.toLocaleString() }} <span class="text-xs font-normal">{{ t('dashboard.tokens') }}</span>
        </p>
      </div>
      <div class="flex rounded-xl bg-gray-100 p-1 dark:bg-dark-800">
        <button v-for="mode in modes" :key="mode" type="button" :aria-pressed="selected === mode"
          class="rounded-lg px-3 py-2 text-sm font-medium text-gray-700 focus-visible:outline-primary-600 dark:text-gray-200 max-sm:min-h-11"
          :class="{ 'bg-white shadow-sm dark:bg-dark-600': selected === mode }" @click="selected = mode">
          {{ t(`dashboard.${mode}`) }}
        </button>
      </div>
    </div>
    <div v-if="trend.length" class="relative h-60 sm:h-64" :class="{ 'cursor-pointer': !simple }">
      <Line :data="data" :options="options" :aria-label="t('dashboard.tokenUsageTrend')" />
    </div>
    <p v-else class="py-12 text-center text-sm text-gray-600 dark:text-gray-300">{{ t('dashboard.noDataAvailable') }}</p>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { Line } from 'vue-chartjs'
import { Chart, CategoryScale, LinearScale, LineElement, PointElement, Tooltip, Legend, Filler, type ChartOptions } from 'chart.js'
import type { TrendDataPoint } from '@/types'
import { isDarkSurface } from '@/features/universe/theme'

Chart.register(CategoryScale, LinearScale, LineElement, PointElement, Tooltip, Legend, Filler)
const props = defineProps<{ trend: TrendDataPoint[]; simple: boolean }>()
const { t } = useI18n()
const router = useRouter()
const modes = ['trendTotal', 'breakdown'] as const
const selected = ref<typeof modes[number]>('trendTotal')
const total = computed(() => props.trend.reduce((sum, p) => sum + p.total_tokens, 0))

function series(label: string, color: string, value: (p: TrendDataPoint) => number) {
  return {
    label: t(`dashboard.${label}`), data: props.trend.map(value), borderColor: color,
    backgroundColor: `${color}22`, borderWidth: 2, pointRadius: props.trend.length > 40 ? 0 : 3,
    tension: 0.2, fill: selected.value === 'trendTotal', yAxisID: 'y'
  }
}

const data = computed(() => ({
  labels: props.trend.map(point => point.date),
  datasets: selected.value === 'trendTotal'
    ? [series('tokens', '#ff6708', p => p.total_tokens)]
    : [
        series('input', '#ff6708', p => p.input_tokens),
        series('output', '#10b981', p => p.output_tokens),
        series('cacheCreation', '#f59e0b', p => p.cache_creation_tokens),
        series('cacheRead', '#a78bfa', p => p.cache_read_tokens),
        { ...series('cacheHit', '#60a5fa', p => {
          const prompt = p.input_tokens + p.cache_read_tokens + p.cache_creation_tokens
          return prompt ? 100 * p.cache_read_tokens / prompt : 0
        }), borderDash: [5, 5], yAxisID: 'percent' }
      ]
}))

const options = computed<ChartOptions<'line'>>(() => {
  const color = isDarkSurface() ? '#e5e7eb' : '#374151'
  const breakdown = selected.value === 'breakdown'
  return {
    responsive: true, maintainAspectRatio: false, animation: false,
    interaction: { intersect: false, mode: 'index' },
    onClick: (_, points) => {
      if (props.simple || !points.length) return
      const day = props.trend[points[0].index].date.slice(0, 10)
      void router.push({ path: '/usage', query: { start_date: day, end_date: day, granularity: 'hour' } })
    },
    plugins: {
      legend: { display: breakdown, labels: { color, usePointStyle: true, boxWidth: 9, font: { size: 11 } } },
      tooltip: {
        backgroundColor: '#111827', callbacks: {
          label: ctx => `${ctx.dataset.label}: ${ctx.dataset.yAxisID === 'percent' ? Number(ctx.raw).toFixed(1) + '%' : ctx.formattedValue}`,
          footer: items => {
            const point = props.trend[items[0].dataIndex]
            return [`${t('dashboard.actual')}: $${point.actual_cost.toFixed(4)}`, `${t('dashboard.standard')}: $${point.cost.toFixed(4)}`]
          }
        }
      }
    },
    scales: {
      x: { ticks: { color, maxTicksLimit: 7, maxRotation: 30 }, grid: { display: false } },
      y: { beginAtZero: true, ticks: { color, maxTicksLimit: 6 }, grid: { color: '#94a3b833' } },
      percent: { display: breakdown, position: 'right', min: 0, max: 100,
        ticks: { color, maxTicksLimit: 5, callback: value => `${value}%` }, grid: { display: false } }
    }
  }
})
</script>
