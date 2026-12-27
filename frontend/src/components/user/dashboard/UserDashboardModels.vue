<template>
  <section class="card min-w-0 p-4 sm:p-5" :aria-label="t('dashboard.modelDistribution')">
    <div class="mb-4 flex flex-wrap items-baseline justify-between gap-2">
      <h2 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('dashboard.modelDistribution') }}</h2>
      <span class="text-xs tabular-nums text-gray-600 dark:text-gray-300">{{ range.start_date }} – {{ range.end_date }}</span>
    </div>
    <div v-if="rows.length" class="flex min-w-0 flex-col items-center gap-5 sm:flex-row">
      <div v-if="total" class="relative h-40 w-40 shrink-0" :class="{ 'cursor-pointer': !simple }">
        <Doughnut :data="data" :options="options" :aria-label="t('dashboard.modelDistribution')" />
      </div>
      <div class="max-h-72 w-full min-w-0 overflow-auto focus-visible:outline-primary-600" tabindex="0" role="region"
        :aria-label="t('dashboard.modelDistribution')">
        <table class="w-full text-right text-xs tabular-nums text-gray-800 dark:text-gray-100">
          <thead class="text-gray-600 dark:text-gray-300">
            <tr>
              <th class="pb-2 text-left">{{ t('dashboard.model') }}</th>
              <th class="pb-2 pl-2">{{ t('dashboard.tokens') }}</th>
              <th class="pb-2 pl-2">{{ t('dashboard.share') }}</th>
              <th class="hidden pb-2 pl-3 lg:table-cell">{{ t('dashboard.requests') }}</th>
              <th class="hidden pb-2 pl-3 lg:table-cell">{{ t('dashboard.actual') }}</th>
              <th class="hidden pb-2 pl-3 lg:table-cell">{{ t('dashboard.standard') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in rows" :key="row.model" class="border-t border-gray-200 dark:border-dark-700">
              <th scope="row" class="py-1.5 text-left font-medium">
                <div class="flex min-h-9 items-center gap-2">
                  <span aria-hidden="true" class="h-2.5 w-2.5 shrink-0 rounded-full" :style="{ backgroundColor: row.color }" />
                  <span v-if="simple" class="break-all">{{ row.model }}</span>
                  <RouterLink v-else class="[overflow-wrap:anywhere] py-2 underline-offset-4 hover:underline focus-visible:outline-primary-600"
                    :to="row.target">{{ row.model }}</RouterLink>
                </div>
                <p class="flex flex-wrap gap-x-2 text-gray-600 dark:text-gray-300 lg:hidden">
                  <span>{{ t('dashboard.requests') }} {{ row.requests }}</span>
                  <span>{{ t('dashboard.actual') }} ${{ row.actual_cost.toFixed(4) }}</span>
                  <span>{{ t('dashboard.standard') }} ${{ row.cost.toFixed(4) }}</span>
                </p>
              </th>
              <td class="pl-2">{{ row.total_tokens.toLocaleString() }}</td>
              <td class="pl-2 font-semibold">{{ row.share }}</td>
              <td class="hidden pl-3 lg:table-cell">{{ row.requests.toLocaleString() }}</td>
              <td class="hidden pl-3 lg:table-cell">${{ row.actual_cost.toFixed(4) }}</td>
              <td class="hidden pl-3 lg:table-cell">${{ row.cost.toFixed(4) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
    <p v-else class="py-12 text-center text-sm text-gray-600 dark:text-gray-300">{{ t('dashboard.noDataAvailable') }}</p>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Doughnut } from 'vue-chartjs'
import { Chart, ArcElement, Tooltip, type ChartOptions } from 'chart.js'
import type { ModelStat } from '@/types'

Chart.register(ArcElement, Tooltip)
const props = defineProps<{
  models: ModelStat[]
  range: { start_date: string; end_date: string; granularity: string }
  simple: boolean
}>()
const router = useRouter()
const { t } = useI18n()
const total = computed(() => props.models.reduce((sum, m) => sum + m.total_tokens, 0))
const rows = computed(() => [...props.models].sort((a, b) => b.total_tokens - a.total_tokens).map((m, i) => ({
  ...m,
  color: `hsl(${(24 + i * 137.5) % 360}, 76%, 58%)`,
  share: total.value ? `${Number((100 * m.total_tokens / total.value).toFixed(1))}%` : '—',
  target: { path: '/usage', query: { ...props.range, model: m.model } }
})))
const data = computed(() => ({
  labels: rows.value.map(row => row.model),
  datasets: [{ data: rows.value.map(row => row.total_tokens), backgroundColor: rows.value.map(row => row.color), borderWidth: 0 }]
}))
const options: ChartOptions<'doughnut'> = {
  responsive: true, maintainAspectRatio: false, animation: false, cutout: '68%',
  onClick: (_, points) => {
    if (!props.simple && points.length) void router.push(rows.value[points[0].index].target)
  },
  plugins: {
    legend: { display: false },
    tooltip: {
      backgroundColor: '#111827', callbacks: {
        title: items => items[0].label.match(/.{1,14}/gu) ?? [],
        label: ctx => `${ctx.formattedValue} ${t('dashboard.tokens')} · ${rows.value[ctx.dataIndex].share}`
      }
    }
  }
}
</script>
