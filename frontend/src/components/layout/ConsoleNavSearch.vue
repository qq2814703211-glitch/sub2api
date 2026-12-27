<template>
  <button type="button" class="console-search-trigger" :title="t('nav.searchMenu')" :aria-label="t('nav.searchMenu')"
    aria-haspopup="dialog" aria-keyshortcuts="Control+k Meta+k" @click="open">
    <Icon name="search" size="sm" />
    <template v-if="!collapsed">
      <span class="truncate">{{ t('nav.searchMenu') }}</span>
      <kbd class="ml-auto text-xs">{{ shortcut }}</kbd>
    </template>
  </button>
  <Teleport to="body">
    <dialog ref="dialog" class="console-palette dark" :aria-label="t('nav.searchMenu')" @click.self="close" @cancel.prevent="close" @keydown.esc.stop.prevent="close">
      <div v-if="visible">
        <div class="flex items-center gap-3 border-b border-gray-700 px-4 py-3">
          <Icon name="search" size="md" />
          <input ref="field" v-model="query" role="combobox" aria-expanded="true" aria-controls="menu-matches"
            :aria-activedescendant="matches.length ? `menu-match-${index}` : undefined"
            :placeholder="t('nav.searchMenu')" :aria-label="t('nav.searchMenu')" autocomplete="off"
            class="min-w-0 flex-1 bg-transparent text-base" @keydown="navigate" />
          <button type="button" :aria-label="t('common.close')" class="rounded-lg p-1" @click="close"><Icon name="x" size="md" /></button>
        </div>
        <div id="menu-matches" role="listbox" :aria-label="t('nav.searchMenu')">
          <button v-for="(entry, i) in matches" :id="`menu-match-${i}`" :key="entry.path" type="button"
            role="option" tabindex="-1" :aria-selected="i === index" @mousemove="index = i" @click="select(entry.path)">
            <span class="min-w-0 break-words">{{ entry.label }}</span>
            <span class="ml-auto shrink-0 text-xs">{{ entry.group }}</span>
          </button>
          <p v-if="!matches.length" role="status" class="p-6 text-center">{{ t('nav.noMatchingMenus') }}</p>
        </div>
      </div>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'

const props = defineProps<{ collapsed: boolean; entries: { path: string; label: string; group: string }[] }>()
const emit = defineEmits<{ select: [path: string] }>()
const { t } = useI18n()
const router = useRouter()
const shortcut = /Mac|iPhone|iPad/.test(navigator.platform) ? '⌘ K' : 'Ctrl K'
const dialog = ref<HTMLDialogElement>()
const field = ref<HTMLInputElement>()
const visible = ref(false)
const query = ref('')
const index = ref(0)
let returnTo: HTMLElement | null = null
const matches = computed(() => {
  const term = query.value.trim().toLowerCase()
  return props.entries.filter(e => `${e.label} ${e.path} ${e.group}`.toLowerCase().includes(term))
})
watch(matches, () => { index.value = 0; document.getElementById('menu-matches')?.scrollTo?.(0, 0) })
async function open() {
  if (visible.value) return
  returnTo = document.activeElement as HTMLElement
  visible.value = true
  query.value = ''
  index.value = 0
  await nextTick()
  dialog.value?.showModal?.()
  field.value?.focus()
}
function close() {
  dialog.value?.close?.()
  visible.value = false
  returnTo?.focus({ preventScroll: true })
}
function select(path: string) {
  close()
  emit('select', path)
  void router.push(path)
}
function navigate(e: KeyboardEvent) {
  if (e.isComposing || !matches.value.length) return
  if (e.key === 'Enter') {
    e.preventDefault()
    select(matches.value[index.value].path)
  } else if (e.key === 'ArrowUp' || e.key === 'ArrowDown') {
    e.preventDefault()
    const count = matches.value.length
    index.value = (index.value + (e.key === 'ArrowDown' ? 1 : -1) + count) % count
    document.getElementById(`menu-match-${index.value}`)?.scrollIntoView?.({ block: 'nearest' })
  }
}
function shortcutKey(e: KeyboardEvent) {
  if (e.defaultPrevented || e.isComposing || e.altKey || e.shiftKey || !(e.ctrlKey || e.metaKey) || e.key.toLowerCase() !== 'k') return
  if (e.target instanceof Element && e.target.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"]), [role="textbox"]')) return
  if (document.querySelector('.modal-overlay, dialog[open], .driver-popover')) return
  e.preventDefault()
  void open()
}
onMounted(() => document.addEventListener('keydown', shortcutKey))
onBeforeUnmount(() => document.removeEventListener('keydown', shortcutKey))
</script>

<style scoped>
.console-search-trigger {
  display: flex; flex: none; align-items: center; gap: 6px; margin: 8px 16px 16px; padding: 6px 10px;
  height: 36px; border: 1px solid var(--universe-border, #cbd5e1); border-radius: 18px; font-size: 14px;
  color: var(--universe-muted, #475569); background: var(--universe-surface, white);
}
.rail-compact .console-search-trigger { margin-inline: auto; justify-content: center; width: 36px; padding: 0; }
.console-search-trigger:hover { color: var(--universe-foreground, #111827); border-color: currentColor; }
.console-palette {
  margin: min(14dvh, 8rem) auto auto; width: min(34rem, 94vw); padding: 0; border-radius: 16px;
  border: 1px solid #45484e; color: #f1f2f4; background: #17191c; box-shadow: 0 16px 64px #0006;
}
.console-palette::backdrop { background: #0009; }
#menu-matches { max-height: min(24rem, 58dvh); overflow-y: auto; overscroll-behavior: contain; padding: 6px; }
[role='option'] { display: flex; align-items: center; gap: 12px; width: 100%; text-align: left; padding: 10px 12px; border-radius: 10px; font-size: 14px; }
[role='option'][aria-selected='true'] { color: #ffb580; background: #39281e; }
</style>
