<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import type { Page } from '@/data/apiDocs'
import { docLink } from '@/utils/docsUrl'
const props = defineProps<{ pages: Page[]; current: Page }>()
const { t } = useI18n()
const groups = computed(() => Array.from(new Set(props.pages.map(p => p.group)), group => ({
  group, entries: props.pages.filter(p => p.group === group)
})))
const closed = ref(new Set<string>())
watch(() => props.current, page => closed.value.delete(page.group))
function toggle(group: string) {
  if (closed.value.has(group)) closed.value.delete(group)
  else closed.value.add(group)
}
</script>

<template>
  <nav :aria-label="t('docs.toc')" class="index">
    <div v-for="{group, entries} in groups" :key="group" class="docs-index-group">
      <button type="button" class="btn btn-ghost docs-index-toggle" :aria-expanded="!closed.has(group)" @click="toggle(group)">
        {{ group }} <Icon name="chevronDown" size="sm" />
      </button>
      <div v-show="!closed.has(group)">
        <RouterLink v-for="item in entries" :key="item.id" :to="docLink(item.id)"
          class="sidebar-link" :aria-current="current.id === item.id ? 'page' : undefined"
          :class="{ 'sidebar-link-active': current.id === item.id }">{{ item.title }}</RouterLink>
      </div>
    </div>
  </nav>
</template>
