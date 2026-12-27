<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { clients } from '@/data/agentSetupGuides'
import { apiDocs, type Page } from '@/data/apiDocs'
import { docLink, type DocsUrls } from '@/utils/docsUrl'
import Icon from '@/components/icons/Icon.vue'
import Input from '@/components/common/Input.vue'

const props = defineProps<{ pages: Page[]; urls: DocsUrls }>()
const { t, locale } = useI18n()
const router = useRouter()
const modal = ref<HTMLDialogElement>()
const input = ref<InstanceType<typeof Input>>()
const query = ref('')
const position = ref(0)
const keyHint = /Mac|iPhone|iPad/.test(navigator.platform) ? '⌘ K' : 'Ctrl K'
const rows = computed(() => {
  const alternate = apiDocs((zh, en) => locale.value === 'zh' ? en : zh, props.urls)
  const articles = props.pages.flatMap((page, p) => page.sections.map((part, s) => {
    const other = alternate[p].sections[s]
    const heading = [page.title, alternate[p].title, part.title, other.title].join(' ').toLowerCase()
    const body = [heading, page.aliases, page.id, part.text, other.text,
      JSON.stringify(part.fields), JSON.stringify(other.fields)].join(' ').toLowerCase()
    return { page, part, heading, body, to: docLink(page.id, part.id) }
  }))
  const setup = props.pages.find(page => page.id === 'agent-setup')
  if (!setup) return articles
  const zh = clients(a => a)
  const en = clients((_, b) => b)
  const guides = (locale.value === 'zh' ? zh : en).map((client, i) => {
    const heading = [zh[i].name, en[i].name, client.id].join(' ').toLowerCase()
    const body = [heading, zh[i].steps, en[i].steps, client.platforms, client.workflows.join(' ')].join(' ').toLowerCase()
    const part = { id: client.id, title: client.name, text: client.steps }
    return { page: setup, part, heading, body, to: docLink(setup.id, 'pick-your-agent', client.id) }
  })
  return [...guides, ...articles]
})
const matches = computed(() => {
  const words = query.value.trim().toLowerCase().split(/\s+/)
  if (!words[0]) return rows.value.filter(row => row.page.sections[0].id === row.part.id)
  return rows.value.filter(row => words.every(word => row.body.includes(word)))
    .map(row => ({ ...row, score: words.filter(word => row.heading.includes(word)).length }))
    .sort((a, b) => b.score - a.score)
})
watch(query, () => { position.value = 0 })
function move(step: number) {
  const total = matches.value.length
  if (!total) return
  position.value = (position.value + step + total) % total
  void nextTick(() => modal.value?.querySelector('.selected')?.scrollIntoView?.({ block: 'nearest', behavior: 'instant' }))
}
function handleSearchKey(event: KeyboardEvent) {
  if (!(event.target instanceof HTMLInputElement) || event.isComposing) return
  switch (event.key) {
    case 'Escape':
      event.preventDefault()
      modal.value?.close()
      break
    case 'ArrowUp':
    case 'ArrowDown':
      event.preventDefault()
      move(event.key === 'ArrowDown' ? 1 : -1)
      break
    case 'Enter': {
      const row = matches.value[position.value]
      if (!row) return
      event.preventDefault()
      modal.value?.close()
      void router.push(row.to)
      break
    }
  }
}
function open() {
  modal.value?.showModal()
  input.value?.focus()
  input.value?.select()
}
function shortcut(event: KeyboardEvent) {
  if (event.defaultPrevented || event.isComposing || document.querySelector('dialog[open]')) return
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k') {
    event.preventDefault()
    open()
  }
}
onMounted(() => window.addEventListener('keydown', shortcut))
onUnmounted(() => window.removeEventListener('keydown', shortcut))
</script>

<template>
  <button type="button" class="btn btn-secondary search-trigger" :aria-label="t('docs.search')" aria-haspopup="dialog"
    aria-keyshortcuts="Control+K Meta+K" @click="open">
    <Icon name="search" size="sm" /><span>{{ t('docs.search') }}</span><kbd aria-hidden="true">{{ keyHint }}</kbd>
  </button>
  <dialog ref="modal" class="docs-search" :aria-label="t('docs.search')" @click.self="modal?.close()">
    <div class="row docs-search-bar">
      <Input ref="input" v-model="query" type="search" :label="t('docs.search')" class="docs-search-field"
        autocomplete="off" @keydown="handleSearchKey">
        <template #prefix><Icon name="search" size="sm" /></template>
        <template #suffix>
          <button v-if="query" type="button" class="btn btn-ghost btn-icon" :aria-label="t('docs.clear')" @click="query = ''; input?.focus()">
            <Icon name="x" size="sm" />
          </button>
        </template>
      </Input>
      <button type="button" class="btn btn-ghost btn-icon docs-search-close" :aria-label="t('docs.close')" @click="modal?.close()">
        <Icon name="x" size="md" />
      </button>
    </div>
    <div class="results">
      <p v-if="!matches.length" class="docs-search-empty" role="status">{{ t('docs.empty') }}</p>
      <RouterLink v-for="(row, i) in matches" :key="row.page.id + row.part.id" :to="row.to"
        :aria-current="i === position ? 'true' : undefined" :class="{ selected: i === position }" @click="modal?.close()">
        <strong>{{ row.page.title }} · {{ row.part.title }}</strong>
        <span>{{ row.part.text }}</span>
      </RouterLink>
    </div>
  </dialog>
</template>
