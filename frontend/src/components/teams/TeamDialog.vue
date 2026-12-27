<script setup lang="ts">
import { onUnmounted, useId } from 'vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import { useTeam } from './useTeam'

const { tr } = useTeam()
const formId = useId()
// Preserve focus when a caller removes the dialog from the DOM.
const opener = document.activeElement
onUnmounted(() => {
  if (opener instanceof HTMLElement && opener.isConnected && document.activeElement === document.body) {
    opener.focus()
  }
})
defineProps<{ title: string; busy?: boolean; danger?: boolean; disabled?: boolean; submit?: string }>()
defineEmits<{ close: []; confirm: [] }>()
</script>

<template>
  <BaseDialog
    :show="true"
    :title="title"
    :show-close-button="!busy"
    :close-on-escape="!busy"
    @close="$emit('close')"
  >
    <form :id="formId" class="team-ui space-y-4" :aria-busy="busy" @submit.prevent="!disabled && !busy && $emit('confirm')">
      <slot />
    </form>
    <template #footer>
      <div class="team-ui flex flex-wrap justify-end gap-2">
        <button type="button" class="btn btn-secondary" :disabled="busy" @click="$emit('close')">
          {{ tr('cancel') }}
        </button>
        <button type="submit" :form="formId" class="btn" :class="danger ? 'btn-danger' : 'btn-primary'" :disabled="busy || disabled">
          <LoadingSpinner v-if="busy" size="sm" color="white" class="motion-reduce:animate-none" />{{ submit || tr('confirm') }}
        </button>
      </div>
    </template>
  </BaseDialog>
</template>
