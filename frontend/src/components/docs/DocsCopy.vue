<script setup lang="ts">
import { onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useClipboard } from '@/composables/useClipboard'
import Icon from '@/components/icons/Icon.vue'

const props = defineProps<{ text: string; label?: string; link?: boolean; small?: boolean }>()
const { t } = useI18n()
const { copyToClipboard } = useClipboard()
const copied = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
function reset() {
  clearTimeout(timer)
  copied.value = false
}
watch(() => props.text, reset)
onUnmounted(reset)

async function copy() {
  const text = props.text
  if (!text) return
  // Keep success feedback beside the source, not on top of the mobile header.
  if (window.isSecureContext && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
    } catch {
      if (!await copyToClipboard(text)) return
    }
  } else if (!await copyToClipboard(text)) return
  if (text !== props.text) return
  reset()
  copied.value = true
  timer = setTimeout(reset, 1800)
}
</script>

<template>
  <button type="button" class="btn btn-ghost" :class="{ 'btn-icon': link }" :data-copied="copied || undefined" aria-live="polite"
    :aria-label="copied ? t('docs.copied') : label || (!$slots.default ? t('docs.copy') : undefined)"
    :title="t(copied ? 'docs.copied' : 'docs.copy')" @click="copy">
    <slot />
    <Icon :name="copied ? 'check' : link ? 'link' : 'copy'" :size="small ? 'xs' : 'sm'" />
    <span v-if="!$slots.default && !link">{{ t(copied ? 'docs.copied' : 'docs.copy') }}</span>
  </button>
</template>
