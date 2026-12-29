<template>
  <article data-announcement-card class="min-w-0 rounded-md border border-gray-200 bg-white px-3 py-2 text-sm [overflow-wrap:anywhere] dark:border-dark-700 dark:bg-dark-800">
    <div :id="contentId">
      <component :is="heading" v-if="note.title" :id="titleId" ref="title" class="font-semibold text-gray-900 dark:text-gray-100" :class="{ 'line-clamp-2': !expanded }">
        {{ note.title }}
      </component>
      <div class="flex flex-wrap items-baseline gap-x-2 text-xs text-gray-600 dark:text-gray-300">
        <span v-if="note.channel_name || channelName || note.channel_id != null" class="font-medium">
          {{ note.channel_name || channelName || label('channelNumber', { id: note.channel_id ?? '' }) }}
        </span>
        <time v-if="date" :datetime="date" class="tabular-nums">{{ time(date) }}</time>
        <span v-else>{{ label('noData') }}</span>
      </div>
      <p v-if="note.content" ref="body" class="mt-1 whitespace-pre-wrap text-gray-700 dark:text-gray-200" :class="{ 'line-clamp-3': !expanded }">{{ note.content }}</p>
    </div>
    <button
      v-if="expanded || clipped"
      :id="buttonId"
      type="button"
      data-announcement-expand
      :aria-expanded="expanded"
      :aria-controls="contentId"
      :aria-labelledby="note.title ? buttonId + ' ' + titleId : undefined"
      class="mt-1 min-h-11 rounded text-xs font-semibold text-primary-700 hover:underline focus-visible:outline-primary-600 sm:min-h-7 dark:text-primary-300"
      @click="expanded = !expanded"
    >
      {{ t(expanded ? 'common.collapse' : 'common.expand') }}
    </button>
  </article>
</template>
<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import { useResizeObserver } from '@vueuse/core'
import type { Announcement } from '@/api/admin/upstreamMonitor'
import { useMonitorText } from './presentation'

const props = withDefaults(defineProps<{
  note: Announcement & { channel_id?: number; channel_name?: string }
  channelName?: string
  heading?: 'h3' | 'h4'
}>(), { heading: 'h3' })
const { label, t, time } = useMonitorText()
const date = computed(() => props.note.published_at || props.note.first_seen_at)
const contentId = useId()
const titleId = contentId + '-title'
const buttonId = contentId + '-toggle'
const title = ref<HTMLElement>()
const body = ref<HTMLElement>()
const expanded = ref(false)
const clipped = ref(false)

function measure() {
  if (expanded.value) return
  clipped.value = [title.value, body.value].some((node) => node && node.scrollHeight > node.clientHeight)
}
useResizeObserver([title, body], measure)
// Titles or bodies can change while their clamped boxes keep the same size.
watch([title, body, expanded, () => props.note.title, () => props.note.content], measure, { flush: 'post' })
</script>
