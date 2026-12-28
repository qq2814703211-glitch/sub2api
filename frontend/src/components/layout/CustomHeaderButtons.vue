<template>
  <div
    v-if="entries.length"
    ref="group"
    class="flex min-w-9 flex-1 items-center justify-end gap-1 [contain:inline-size]"
    @keydown.esc="dismissOnEscape"
  >
    <template v-for="{ items, overflow } in groups" :key="String(overflow)">
      <button
        v-if="overflow"
        :ref="element => { overflowTrigger = element as HTMLButtonElement | null }"
        type="button"
        :class="moreButtonClass"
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
          ? 'header-actions-menu absolute right-2 top-full z-50 mt-1 max-h-[min(24rem,60dvh)] w-72 max-w-[calc(100%-1rem)] overflow-y-auto overscroll-y-contain rounded-lg border border-gray-200 bg-white p-1 shadow-pop dark:border-dark-700 dark:bg-dark-800 sm:right-4 md:right-6'
          : 'flex shrink-0 items-center gap-1'"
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
            :data-header-button-id="entry.button.id"
            :class="[actionClass, overflow ? 'min-h-11 w-full px-3 py-2 text-left' : inlineButtonClass]"
            @click="activate(entry, overflow)"
          >
            <HeaderButtonIcon :icon="entry.button.icon" :icon-url="entry.button.icon_url" />
            <span :class="overflow ? 'min-w-0 [overflow-wrap:anywhere]' : 'min-w-0 truncate'">{{ entry.text }}</span>
          </component>
        </li>
      </ul>
    </template>

    <!-- Measure without changing the displayed row or taking up layout space. -->
    <div class="pointer-events-none invisible absolute left-0 top-0 h-0 w-0 overflow-hidden" aria-hidden="true">
      <div ref="measurements" class="flex w-max items-center gap-1">
        <span :class="moreButtonClass"></span>
        <span v-for="entry in entries" :key="entry.button.id" :class="[actionClass, inlineButtonClass]">
          <HeaderButtonIcon :icon="entry.button.icon" :icon-url="entry.button.icon_url" measure-only />
          <span class="min-w-0 truncate">{{ entry.text }}</span>
        </span>
      </div>
    </div>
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
import { computed, nextTick, ref, useId, watch } from 'vue'
import { onClickOutside } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import AnnouncementContent from '@/components/common/AnnouncementContent.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import HeaderButtonIcon from '@/components/common/HeaderButtonIcon.vue'
import Icon from '@/components/icons/Icon.vue'
import { sanitizeHeaderButtonUrl } from '@/utils/headerButtonUrl'
import type { CustomHeaderButton } from '@/types'

const props = defineProps<{ buttons: CustomHeaderButton[] }>()

const { t } = useI18n()
const actionClass = 'flex items-center gap-1.5 rounded-lg text-sm font-medium text-gray-700 hover:bg-gray-100 dark:text-gray-300 dark:hover:bg-dark-700'
const inlineButtonClass = 'h-9 min-w-9 max-w-28 px-2'
const moreButtonClass = 'flex h-9 w-9 shrink-0 items-center justify-center rounded-lg text-gray-600 hover:bg-gray-100 dark:text-gray-300 dark:hover:bg-dark-800'
const group = ref<HTMLElement>()
const measurements = ref<HTMLElement>()
const overflowTrigger = ref<HTMLButtonElement | null>(null)
const overflowId = useId()
const expanded = ref(false)
const inlineCount = ref(0)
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

const groups = computed(() => [
  { items: entries.value.slice(0, inlineCount.value), overflow: false },
  { items: entries.value.slice(inlineCount.value), overflow: true },
].filter(({ items }) => items.length))
const hasOverflow = computed(() => inlineCount.value < entries.value.length)

watch([group, measurements, entries], ([container, row], _, onCleanup) => {
  if (!container || !row) return
  const [more, ...items] = Array.from(row.children)

  const fitButtons = () => {
    const available = container.getBoundingClientRect().width
    const gap = parseFloat(getComputedStyle(row).columnGap) || 0
    const widths = items.map(item => item.getBoundingClientRect().width)
    const total = widths.reduce((sum, width) => sum + width, 0) + gap * Math.max(0, widths.length - 1)
    if (total <= available) {
      inlineCount.value = widths.length
      return
    }

    let used = more.getBoundingClientRect().width
    let count = 0
    for (const width of widths) {
      used += gap + width
      if (used > available) break
      count++
    }
    inlineCount.value = count
  }

  fitButtons()
  const observer = new ResizeObserver(fitButtons)
  for (const element of [container, row, ...row.children]) observer.observe(element, { box: 'border-box' })
  onCleanup(() => observer.disconnect())
}, { flush: 'post' })

watch([inlineCount, hasOverflow], async (_, [priorCount]) => {
  const active = document.activeElement as HTMLElement | null
  const id = active?.dataset.headerButtonId ?? (active === overflowTrigger.value ? entries.value[priorCount]?.button.id : undefined)
  if (!hasOverflow.value) expanded.value = false
  if (!id) return

  await nextTick()
  if (active?.isConnected || document.activeElement !== document.body) return
  const buttons = group.value?.querySelectorAll<HTMLElement>('[data-header-button-id]')
  const replacement = Array.from(buttons ?? []).find(button => button.dataset.headerButtonId === id)
  const focusTarget = expanded.value || !replacement?.closest('.header-actions-menu') ? replacement : overflowTrigger.value
  focusTarget?.focus({ preventScroll: true })
})

function dismissOnEscape(event: KeyboardEvent) {
  if (!expanded.value) return
  event.preventDefault()
  event.stopPropagation()
  overflowTrigger.value?.focus({ preventScroll: true })
  expanded.value = false
}

function activate(entry: HeaderEntry, overflow: boolean) {
  if (overflow) {
    overflowTrigger.value?.focus({ preventScroll: true })
    expanded.value = false
  }
  if (entry.button.action === 'dialog') activeDialog.value = entry.button
}

onClickOutside(group, () => { expanded.value = false })
</script>
