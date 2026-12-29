<template>
  <div class="grid min-w-0 gap-3 lg:grid-cols-2">
    <section
      v-for="panel in panels"
      :key="panel.kind"
      :aria-labelledby="panel.id"
      :data-monitor-rates="panel.kind === 'rates' ? '' : undefined"
      :data-monitor-news="panel.kind === 'news' ? '' : undefined"
      class="card flex min-w-0 flex-col"
    >
      <header class="flex min-w-0 flex-wrap items-center justify-between gap-2 border-b border-gray-200 px-3 py-1.5 dark:border-dark-700 sm:px-4">
        <h2 :id="panel.id" class="flex items-center gap-2 text-sm font-semibold text-gray-900 dark:text-gray-100">
          <Icon :name="panel.icon" size="sm" class="shrink-0 text-gray-500 dark:text-gray-400" aria-hidden="true" />
          {{ label(panel.title) }}
        </h2>
        <button
          type="button"
          data-activity-reload
          :disabled="panel.state.loading"
          class="btn btn-ghost btn-sm min-h-11 sm:min-h-8"
          @click="panel.load(panel.state.page)"
        >
          <Icon name="refresh" size="xs" class="mr-1 shrink-0" aria-hidden="true" />
          {{ label('reload') }}
        </button>
      </header>
      <div class="flex grow flex-col">
        <p v-if="panel.state.loading" role="status" :class="panel.state.items.length ? 'sr-only' : 'p-3 text-sm text-gray-600 dark:text-gray-300'">
          {{ t('common.loading') }}
        </p>
        <div v-if="panel.state.error" class="flex min-w-0 flex-wrap items-center gap-2 px-3 py-2 text-sm text-red-700 [overflow-wrap:anywhere] dark:text-red-300 sm:px-4">
          <p role="alert">{{ panel.state.error }}</p>
          <button type="button" data-activity-retry class="btn btn-secondary btn-sm min-h-11 sm:min-h-8" @click="panel.load(panel.state.requestedPage)">
            {{ label('retry') }}
          </button>
        </div>
        <div
          v-if="panel.state.items.length"
          :key="panel.state.page"
          :aria-busy="panel.state.loading"
          :aria-labelledby="panel.id"
          tabindex="0"
          role="group"
          class="relative max-h-44 overflow-y-auto px-3 focus-visible:outline-primary-600 dark:focus-visible:outline-primary-300 sm:px-4"
        >
          <RateChangeList v-if="panel.kind === 'rates'" :changes="panel.state.items" />
          <ul v-else class="space-y-2 py-2">
            <li v-for="note in panel.state.items" :key="note.channel_id + ':' + note.id">
              <AnnouncementCard :note="note" />
            </li>
          </ul>
        </div>
        <p v-else-if="!panel.state.loading && !panel.state.error" class="p-3 text-sm text-gray-600 dark:text-gray-300 sm:px-4">
          {{ label(panel.empty) }}
        </p>
      </div>
      <footer v-if="panel.state.pages > 1" class="flex flex-wrap items-center justify-end gap-x-2 border-t border-gray-200 px-3 py-1 dark:border-dark-700 sm:px-4">
        <button
          type="button"
          data-activity-previous
          class="btn btn-ghost btn-sm min-h-11 sm:min-h-8"
          :disabled="panel.state.loading || panel.state.page <= 1"
          @click="panel.load(panel.state.page - 1)"
        >
          {{ label('previous') }}
        </button>
        <span aria-live="polite" class="px-1 text-xs tabular-nums text-gray-600 dark:text-gray-300">
          {{ panel.state.page }} / {{ panel.state.pages }}
        </span>
        <button
          type="button"
          data-activity-next
          class="btn btn-ghost btn-sm min-h-11 sm:min-h-8"
          :disabled="panel.state.loading || panel.state.page >= panel.state.pages"
          @click="panel.load(panel.state.page + 1)"
        >
          {{ label('next') }}
        </button>
      </footer>
    </section>
  </div>
</template>
<script setup lang="ts">
import { onBeforeUnmount, shallowReactive, useId, watch } from 'vue'
import { monitor } from '@/api/admin/upstreamMonitor'
import Icon from '@/components/icons/Icon.vue'
import AnnouncementCard from './AnnouncementCard.vue'
import RateChangeList from './RateChangeList.vue'
import { hasGroupRateChange, useMonitorText } from './presentation'

const props = defineProps<{ version: number }>()
const { label, t, problem } = useMonitorText()
const pageSize = 6

function useActivityPage<T>(
  fetch: (page: number, size: number) => Promise<{ items: T[]; page: number; pages: number; total?: number }>,
  include?: (item: T) => boolean
) {
  const state = shallowReactive({
    items: [] as T[],
    page: 1,
    pages: 1,
    requestedPage: 1,
    loading: false,
    error: ''
  })
  let sequence = 0
  onBeforeUnmount(() => { sequence++ })

  async function load(page: number): Promise<void> {
    const request = ++sequence
    state.loading = true
    state.error = ''
    state.requestedPage = page
    try {
      const data = await fetch(page, pageSize)
      if (request !== sequence) return
      const pages = Math.max(1, data.pages)
      if (page > pages && data.total !== 0) return load(1)
      const items = data.items ?? []
      state.items = include ? items.filter(include) : items
      state.page = data.total === 0 ? 1 : data.page
      state.pages = pages
      state.requestedPage = state.page
    } catch (error) {
      if (request === sequence) state.error = problem(error)
    } finally {
      if (request === sequence) state.loading = false
    }
  }

  watch(() => props.version, () => load(state.requestedPage), { immediate: true })
  return { state, load }
}

const panels = [
  {
    kind: 'rates', id: useId(), icon: 'arrowsUpDown', title: 'rate_changed', empty: 'activityRatesEmpty',
    ...useActivityPage(monitor.rateChanges, hasGroupRateChange)
  },
  {
    kind: 'news', id: useId(), icon: 'document', title: 'announcement', empty: 'activityNewsEmpty',
    ...useActivityPage(monitor.news)
  }
] as const
</script>
