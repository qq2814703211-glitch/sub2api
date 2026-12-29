<template>
  <ul class="divide-y divide-gray-200 dark:divide-dark-700">
    <li
      v-for="change in changes"
      :key="(change.channel_id ?? '') + ':' + change.id"
      data-rate-change
      class="flex min-w-0 flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2 text-sm [overflow-wrap:anywhere]"
    >
      <div class="min-w-0">
        <div class="flex flex-wrap items-baseline gap-x-2">
          <span class="font-semibold text-gray-900 dark:text-gray-100">
            <span class="sr-only">{{ label('group') }} </span>{{ change.model_name || label('noData') }}
          </span>
          <span v-if="change.channel_name || channelName || change.channel_id != null" class="text-xs text-gray-600 dark:text-gray-300">
            {{ change.channel_name || channelName || label('channelNumber', { id: change.channel_id ?? '' }) }}
          </span>
        </div>
        <time v-if="change.changed_at" :datetime="change.changed_at" class="block text-xs tabular-nums text-gray-600 dark:text-gray-300">
          {{ time(change.changed_at) }}
        </time>
        <span v-else class="block text-xs text-gray-600 dark:text-gray-300">{{ label('noData') }}</span>
      </div>
      <div class="flex min-w-0 flex-wrap items-center gap-x-2 rounded-md bg-gray-100 px-2 py-1 font-medium tabular-nums dark:bg-dark-700">
        <span class="text-gray-700 dark:text-gray-300">{{ change.old_ratio ?? label('noData') }}</span>
        <span>→</span>
        <span class="font-semibold text-gray-900 dark:text-gray-100">{{ change.new_ratio ?? label('noData') }}</span>
      </div>
    </li>
  </ul>
</template>
<script setup lang="ts">
import type { RateChange } from '@/api/admin/upstreamMonitor'
import { useMonitorText } from './presentation'

defineProps<{
  changes: (RateChange & { channel_id?: number; channel_name?: string })[]
  channelName?: string
}>()
const { label, time } = useMonitorText()
</script>
