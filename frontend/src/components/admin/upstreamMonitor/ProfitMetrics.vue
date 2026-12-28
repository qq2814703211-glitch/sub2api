<template>
  <div class="min-w-0 whitespace-normal" :aria-busy="loading">
    <dl :class="layout">
      <div
        v-for="field in fields"
        :key="field.key"
        class="flex min-w-0 flex-wrap items-baseline justify-between gap-x-2"
        :class="overview ? 'border-b border-gray-200 pb-2 last:border-0 last:pb-0 dark:border-dark-700 sm:block sm:border-b-0 sm:px-4 sm:pb-0 sm:first:pl-0' : undefined"
      >
        <dt class="text-xs text-gray-600 dark:text-gray-300">
          {{ label(field.label) }}
        </dt>
        <dd
          :data-profit-field="field.key"
          class="min-w-0 max-w-full font-semibold tabular-nums [overflow-wrap:anywhere]"
          :class="overview ? 'text-base sm:mt-1 sm:text-2xl' : 'text-xs'"
        >
          <span v-if="metric?.[field.key] != null">{{ amount(metric[field.key], 'USD') }}</span>
          <span v-else class="font-normal text-gray-600 dark:text-gray-300">
            <span aria-hidden="true">—</span>
            <span class="sr-only">{{ label(loading ? 'profit.loading' : error ? 'profit.failed' : 'noData') }}</span>
          </span>
        </dd>
      </div>
    </dl>
    <div v-if="metric && (metric.partial || metric.key_only || metric.reason || metric.inferred || (binding && metric.shared))" class="mt-1 space-y-0.5 text-xs text-gray-600 dark:text-gray-300">
      <p v-if="metric.partial || metric.key_only || metric.reason" class="flex flex-wrap gap-x-2">
        <span v-if="metric.partial" class="font-medium text-amber-800 dark:text-amber-300">{{ label('profit.partial') }}</span>
        <span v-if="metric.key_only" data-profit-key-only>{{ label('profit.keyOnly') }}</span>
        <span v-if="metric.reason" :data-profit-reason="metric.reason">{{ label('profit.reasons.' + metric.reason) }}</span>
      </p>
      <p v-if="metric.inferred">{{ label('profit.inferred') }}</p>
      <p v-if="binding && metric.shared">{{ label('profit.sharedKeyTotal') }}</p>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { ProfitMetric } from '@/api/admin/upstreamMonitor'
import { useMonitorText } from './presentation'

const props = defineProps<{
  metric?: ProfitMetric | null
  loading?: boolean
  error?: boolean
  overview?: boolean
  binding?: boolean
  inline?: boolean
}>()
const { label, amount } = useMonitorText()

const layout = computed(() => {
  if (props.overview) return 'grid gap-y-2 sm:grid-cols-3 sm:divide-x sm:divide-gray-200 dark:sm:divide-dark-700'
  if (!props.inline) return 'space-y-1'
  return props.binding && props.metric?.shared
    ? 'grid gap-x-3 gap-y-1 sm:grid-cols-2 lg:grid-cols-4'
    : 'grid gap-x-3 gap-y-1 sm:grid-cols-3'
})

const fields = computed(() => [
  { key: 'site_spend', label: props.overview ? 'profit.allowance' : 'profit.siteSpend' },
  ...(props.binding && props.metric?.shared ? [{ key: 'account_spend', label: 'profit.accountSpend' } as const] : []),
  { key: 'upstream_cost', label: 'profit.upstreamCost' },
  { key: 'profit', label: props.overview ? 'profit.totalProfit' : 'profit.difference' }
] as const)
</script>
