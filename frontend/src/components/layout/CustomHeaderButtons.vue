<template>
  <div v-if="entries.length" ref="group" class="flex shrink-0 items-center gap-1" @keydown.esc="dismissOnEscape">
    <template v-for="{ items, overflow } in groups" :key="String(overflow)">
      <button
        v-if="overflow"
        :ref="element => { overflowTrigger = element as HTMLButtonElement | null }"
        type="button"
        class="flex h-9 w-9 items-center justify-center rounded-lg text-gray-600 hover:bg-gray-100 dark:text-gray-300 dark:hover:bg-dark-800"
        :title="t('nav.moreHeaderActions')"
        :aria-label="t('nav.moreHeaderActions')"
        :aria-controls="overflowId"
        :aria-expanded="expanded"
        @click="expanded = !expanded"
      >
        <Icon name="more" size="md" aria-hidden="true" />
      </button>
      <ul
        v-show="!overflow || expanded"
        :id="overflow ? overflowId : undefined"
        :aria-label="t('nav.headerActions')"
        :class="overflow
          ? 'header-actions-menu absolute right-2 top-full z-50 mt-1 max-h-[min(24rem,60dvh)] w-72 max-w-[calc(100%-1rem)] overflow-y-auto rounded-lg border border-gray-200 bg-white p-1 shadow-pop dark:border-dark-700 dark:bg-dark-800 sm:right-4 md:right-6'
          : 'flex items-center gap-1'"
      >
        <li v-for="entry in items" :key="entry.button.id">
          <component
            :is="entry.href ? 'a' : 'button'"
            :type="entry.href ? undefined : 'button'"
            :href="entry.href"
            :target="entry.external ? '_blank' : undefined"
            :rel="entry.external ? 'noopener noreferrer' : undefined"
            :aria-haspopup="entry.href ? undefined : 'dialog'"
            :title="overflow ? undefined : entry.text"
            class="flex items-center gap-1.5 rounded-lg text-sm font-medium text-gray-700 hover:bg-gray-100 dark:text-gray-300 dark:hover:bg-dark-700"
            :class="overflow ? 'min-h-11 w-full px-3 py-2 text-left' : 'h-9 max-w-24 px-2 xl:max-w-28'"
            @click="activate(entry, overflow)"
          >
            <HeaderButtonIcon :icon="entry.button.icon" />
            <span :class="overflow ? 'min-w-0 [overflow-wrap:anywhere]' : 'min-w-0 truncate'">{{ entry.text }}</span>
          </component>
        </li>
      </ul>
    </template>
  </div>

  <BaseDialog
    :show="!!activeDialog"
    :title="activeDialog?.title || activeDialog?.text || ''"
    width="wide"
    close-on-click-outside
    @close="activeDialog = null"
  >
    <AnnouncementContent
      v-if="activeDialog"
      :content="activeDialog.content"
      :format="activeDialog.content_format"
    />
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import { onClickOutside, useMediaQuery } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import AnnouncementContent from '@/components/common/AnnouncementContent.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import HeaderButtonIcon from '@/components/common/HeaderButtonIcon.vue'
import Icon from '@/components/icons/Icon.vue'
import { sanitizeHeaderButtonUrl } from '@/utils/headerButtonUrl'
import type { CustomHeaderButton } from '@/types'

const props = defineProps<{ buttons: CustomHeaderButton[] }>()

const { t } = useI18n()
const showInline = useMediaQuery('(min-width: 1280px)')
const group = ref<HTMLElement>()
const overflowTrigger = ref<HTMLButtonElement | null>(null)
const overflowId = useId()
const expanded = ref(false)
const activeDialog = ref<CustomHeaderButton | null>(null)

interface HeaderEntry {
  button: CustomHeaderButton
  text: string
  href?: string
  external?: boolean
}

const entries = computed(() => props.buttons.flatMap<HeaderEntry>(button => {
  const text = button.text.trim()
  if (!text) return []

  if (button.action === 'dialog') return [{ button, text }]

  const href = sanitizeHeaderButtonUrl(button.url)
  return href ? [{ button, text, href, external: !href.startsWith('/') }] : []
}))

const groups = computed(() => {
  const inlineCount = showInline.value ? 2 : entries.value.length === 1 ? 1 : 0
  return [
    { items: entries.value.slice(0, inlineCount), overflow: false },
    { items: entries.value.slice(inlineCount), overflow: true },
  ].filter(({ items }) => items.length)
})

function dismissOnEscape(event: KeyboardEvent) {
  if (!expanded.value) return
  event.preventDefault()
  event.stopPropagation()
  overflowTrigger.value?.focus()
  expanded.value = false
}

function activate(entry: HeaderEntry, overflow: boolean) {
  if (overflow) {
    overflowTrigger.value?.focus()
    expanded.value = false
  }
  if (entry.button.action === 'dialog') activeDialog.value = entry.button
}

onClickOutside(group, () => { expanded.value = false })
watch(showInline, () => { expanded.value = false })
</script>
