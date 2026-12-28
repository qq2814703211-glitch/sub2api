<template>
  <span v-if="summary" v-text="rendered" />
  <div v-else class="markdown-body announcement-content" v-html="rendered" />
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { renderAnnouncementContent } from '@/utils/announcementContent'
import type { AnnouncementContentFormat } from '@/types'
import '@/styles/announcement-markdown.css'

const props = withDefaults(defineProps<{
  content: string
  format?: AnnouncementContentFormat
  summary?: boolean
  preview?: boolean
}>(), { format: 'markdown' })

const rendered = computed(() => renderAnnouncementContent(props.content, props.format, {
  summary: props.summary,
  preview: props.preview
}))
</script>
