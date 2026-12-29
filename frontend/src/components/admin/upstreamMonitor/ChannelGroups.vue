<template>
  <div data-channel-groups class="min-w-0 whitespace-normal">
    <template v-if="orderedGroups.length">
      <p class="mb-1 text-xs font-medium text-gray-600 dark:text-gray-300">
        {{ label('groupCount', { count: orderedGroups.length }) }}
      </p>
      <!-- Keep absolute screen-reader labels inside the scrolling group list. -->
      <div
        data-group-list
        class="relative"
        :class="{ 'max-h-64 overflow-y-auto pr-1 [scrollbar-gutter:stable] focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-600': scrollable }"
        :tabindex="scrollable ? 0 : undefined"
        :role="scrollable ? 'region' : undefined"
        :aria-label="scrollable ? label('groupRates') + ' · ' + channelName : undefined"
      >
        <ul class="divide-y divide-gray-200 dark:divide-dark-700" role="list">
          <li
            v-for="group in orderedGroups"
            :key="group.group_id"
            :data-group-id="group.group_id"
            class="grid grid-cols-[minmax(0,1fr)_fit-content(42%)] items-baseline gap-x-2 gap-y-1 py-1.5"
          >
            <div class="min-w-0">
              <p class="text-sm font-medium leading-snug text-gray-900 [overflow-wrap:anywhere] dark:text-gray-100">
                {{ group.name || group.stable_key }}
              </p>
              <p class="text-xs leading-snug" :class="groupStatusTone(group.status)">
                {{ groupStatus(group.status) }}<span v-if="group.pinned"> · {{ label('groupPinned') }}</span>
              </p>
            </div>
            <span
              v-if="group.effective_base_ratio != null"
              class="min-w-0 text-right text-sm font-semibold tabular-nums text-gray-900 [overflow-wrap:anywhere] dark:text-gray-100"
            >{{ group.effective_base_ratio }}×</span>
            <span v-else class="min-w-0 text-right text-xs text-gray-600 [overflow-wrap:anywhere] dark:text-gray-300">
              {{ label('rate_missing') }}
            </span>
            <ProfitMetrics
              class="col-span-2"
              :metric="profit?.[group.group_id]"
              :loading="profitLoading"
              :error="profitError"
            />
          </li>
        </ul>
      </div>
    </template>
    <p v-else class="text-xs text-gray-600 dark:text-gray-300">
      {{ label(groups == null ? 'noData' : 'groupsEmpty') }}
    </p>
    <button
      type="button"
      data-manage-groups
      aria-haspopup="dialog"
      :aria-label="label('manageGroups') + ' · ' + channelName"
      class="inline-flex min-h-11 max-w-full items-center gap-1 text-left text-xs font-semibold text-primary-700 [overflow-wrap:anywhere] hover:underline focus-visible:outline-primary-600 dark:text-primary-300 md:min-h-0 md:py-1.5"
      @click="emit('manage')"
    >
      {{ label('manageGroups') }}
      <Icon name="chevronRight" size="xs" class="shrink-0" aria-hidden="true" />
    </button>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { ChannelGroup, ProfitMetric } from '@/api/admin/upstreamMonitor'
import Icon from '@/components/icons/Icon.vue'
import ProfitMetrics from './ProfitMetrics.vue'
import { useMonitorText } from './presentation'

const props = defineProps<{
  groups?: ChannelGroup[]
  channelName: string
  profit?: Record<string, ProfitMetric>
  profitLoading?: boolean
  profitError?: boolean
}>()
const emit = defineEmits<{ manage: [] }>()
const { label } = useMonitorText()

const orderedGroups = computed(() => {
  const pinned: ChannelGroup[] = []
  const others: ChannelGroup[] = []
  for (const group of props.groups ?? []) {
    const destination = group.pinned ? pinned : others
    destination.push(group)
  }
  return pinned.concat(others)
})
const scrollable = computed(() => orderedGroups.value.length > 3)

function groupStatus(status: string) {
  switch (status) {
    case 'active': return label('activeGroup')
    case 'missing': return label('group_missing')
    case 'needs_review': return label('group_needs_review')
    default: return status || label('noData')
  }
}

function groupStatusTone(status: string) {
  switch (status) {
    case 'missing': return 'text-red-700 dark:text-red-300'
    case 'needs_review': return 'text-amber-800 dark:text-amber-300'
    default: return 'text-gray-600 dark:text-gray-300'
  }
}
</script>
