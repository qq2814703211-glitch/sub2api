<template>
  <div class="min-w-0 whitespace-normal" :aria-busy="loading">
    <dl :class="layout">
      <div
        v-for="field in fields"
        :key="field.key"
        class="min-w-0"
        :class="[
          !billing && 'flex flex-wrap items-baseline justify-between gap-x-2',
          overview && 'border-b border-gray-200 pb-2 last:border-0 last:pb-0 dark:border-dark-700 sm:block sm:border-b-0 sm:px-4 sm:pb-0 sm:first:pl-0'
        ]"
      >
        <dt class="text-xs text-gray-600 dark:text-gray-300" :class="billing && 'md:sr-only'">
          {{ label(field.label) }}
        </dt>
        <dd
          :data-profit-field="field.key"
          class="min-w-0 max-w-full font-semibold tabular-nums [overflow-wrap:anywhere]"
          :class="overview ? 'text-base sm:mt-1 sm:text-2xl' : 'text-xs'"
        >
          <MonitorAmount
            v-if="metric?.[field.key] != null"
            :value="metric[field.key]"
            currency="USD"
            :kind="field.key === 'profit' ? 'profit' : undefined"
            :estimated="field.estimated"
            :description="field.description"
          />
          <span v-else class="font-normal text-gray-600 dark:text-gray-300">
            <span aria-hidden="true">—</span>
            <span class="sr-only">{{ label(loading ? 'profit.loading' : error ? 'profit.failed' : 'noData') }}</span>
          </span>
        </dd>
      </div>
    </dl>
    <p v-if="metric && ((!binding && metric.key_only) || metric.reason || (!overview && metric.missing_costs))" class="mt-1 flex flex-wrap gap-x-2 text-xs text-gray-600 dark:text-gray-300">
      <span v-if="!overview && metric.missing_costs" data-profit-missing-keys>{{ label('profit.missingKeys') }}</span>
      <span v-else-if="!binding && metric.key_only" data-profit-key-only>{{ label('profit.keyOnly') }}</span>
      <span v-if="metric.reason" :data-profit-reason="metric.reason">{{ label('profit.reasons.' + metric.reason) }}</span>
    </p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { ProfitMetric } from '@/api/admin/upstreamMonitor'
import MonitorAmount from './MonitorAmount.vue'
import { useMonitorText } from './presentation'

const props = defineProps<{
  metric?: ProfitMetric | null
  loading?: boolean
  error?: boolean
  overview?: boolean
  billing?: boolean
  binding?: boolean
  hideCost?: boolean
  inline?: boolean
}>()
const { label, costDescription } = useMonitorText()

const layout = computed(() => {
  if (props.billing) return 'grid grid-cols-3 gap-x-2 sm:gap-x-4'
  if (props.overview) return 'grid gap-y-2 sm:grid-cols-3 sm:divide-x sm:divide-gray-200 dark:sm:divide-dark-700'
  if (!props.inline) return 'space-y-1'
  return props.hideCost
    ? 'grid gap-x-3 gap-y-1 sm:grid-cols-2'
    : 'grid gap-x-3 gap-y-1 sm:grid-cols-3'
})

const fields = computed(() => {
  const metric = props.metric
  const inferred = metric?.inferred ? label('profit.inferred') : ''
  const cost = costDescription(metric)
  const totalLabel = metric?.missing_costs ? 'profit.knownProfit' : 'profit.totalProfit'
  const spendLabel = props.billing ? 'billViewSales' : props.overview ? 'profit.allowance' : props.binding ? 'profit.accountSpend' : 'profit.siteSpend'

  return [
    {
      key: 'site_spend', label: spendLabel,
      estimated: metric?.inferred, description: inferred
    },
    ...(props.hideCost ? [] : [{
      key: 'upstream_cost', label: props.binding ? 'bindingKeyCost' : 'profit.upstreamCost',
      estimated: metric?.cost_estimated, description: cost
    } as const]),
    {
      key: 'profit', label: props.overview || props.billing ? totalLabel : 'profit.difference',
      estimated: metric?.inferred || metric?.cost_estimated, description: [cost, inferred].filter(Boolean).join(' ')
    }
  ] as const
})
</script>
