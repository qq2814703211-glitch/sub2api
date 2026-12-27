<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import type { Page } from '@/data/apiDocs'
defineProps<{ page: Page }>()
const { t } = useI18n()
</script>

<template>
  <nav class="crumbs" :aria-label="t('docs.title')">
    <RouterLink to="/docs">{{ t('docs.title') }}</RouterLink>
    <span aria-hidden="true">/</span>
    <span>{{ page.group }}</span>
  </nav>
</template>
