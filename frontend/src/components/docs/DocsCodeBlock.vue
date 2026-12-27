<script setup lang="ts">
import { computed } from 'vue'
import DocsCopy from '@/components/docs/DocsCopy.vue'
import { useDocsSyncTabs } from '@/composables/useDocsSyncTabs'
import type { Examples } from '@/data/apiDocs'

const props = defineProps<{ examples: Examples }>()
const { language, select } = useDocsSyncTabs()
const names = computed(() => Object.keys(props.examples))
const current = computed(() => names.value.includes(language.value) ? language.value : names.value[0])
</script>

<template>
  <div class="snippet">
    <div class="row spread">
      <span v-if="names.length === 1">{{ current }}</span>
      <div v-else class="row docs-tabs">
        <button v-for="name in names" :key="name" :data-lang="name" :aria-pressed="name === current" @click="select(name)">{{ name }}</button>
      </div>
      <DocsCopy class="copy" :text="examples[current]" />
    </div>
    <pre tabindex="0"><code>{{ examples[current] }}</code></pre>
  </div>
</template>