<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import type { RouteLocationRaw } from 'vue-router'

defineProps<{
  items: ReadonlyArray<{ id: string; title: string }>
  active: string
  anchor: (id: string) => RouteLocationRaw
  labeled?: boolean
}>()
const { t } = useI18n()
</script>

<template>
  <nav class="section-nav" :aria-label="t('docs.sections')">
    <p v-if="labeled" class="section-nav-label">{{ t('docs.sections') }}</p>
    <RouterLink v-for="part in items" :key="part.id" :to="anchor(part.id)"
      :aria-current="active === part.id ? 'location' : undefined">
      {{ part.title }}
    </RouterLink>
  </nav>
</template>
