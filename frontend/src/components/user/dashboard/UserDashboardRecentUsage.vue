<template>
  <div class="px-4 pb-3">
    <p v-if="!data.length" class="py-5 text-center text-sm text-gray-600 dark:text-gray-300">{{ t('dashboard.noUsageRecords') }}</p>
    <RouterLink v-for="log in data" :key="log.id" :to="{ path: '/usage', query: { ...range, model: log.model } }"
      class="flex flex-wrap items-center justify-between gap-2 border-t border-gray-200 py-3 text-sm text-gray-900 hover:underline dark:border-dark-700 dark:text-gray-100">
      <div class="min-w-0">
        <p class="break-all font-medium">{{ log.model }}</p>
        <p class="text-xs text-gray-600 dark:text-gray-300">{{ formatDateTime(log.created_at) }}</p>
      </div>
      <div class="tabular-nums sm:text-right">
        <span class="font-semibold" :title="t('dashboard.actual')">${{ log.actual_cost.toFixed(4) }}</span>
        <span :title="t('dashboard.standard')"> / ${{ log.total_cost.toFixed(4) }}</span>
        <p class="text-xs text-gray-600 dark:text-gray-300">
          {{ (log.input_tokens + log.output_tokens + log.cache_creation_tokens + log.cache_read_tokens).toLocaleString() }} {{ t('dashboard.tokens') }}
        </p>
      </div>
    </RouterLink>
    <RouterLink :to="{ path: '/usage', query: range }" class="btn btn-secondary min-h-11">{{ t('dashboard.viewAllUsage') }}</RouterLink>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { formatDateTime } from '@/utils/format'
import type { UsageLog } from '@/types'

defineProps<{ data: UsageLog[]; range: { start_date: string; end_date: string; granularity: string } }>()
const { t } = useI18n()
</script>
