<script setup lang="ts">
import { onUnmounted } from 'vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { useTeam } from './useTeam'
const { tr } = useTeam()
// This conditional dialog unmounts without toggling BaseDialog.show.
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
  <BaseDialog :show="true" :title="title" :show-close-button="!busy" @close="!busy && $emit('close')">
    <form class="tc stack" @submit.prevent="!disabled && !busy && $emit('confirm')">
      <slot />
      <div class="line justify-end">
        <button type="button" class="btn btn-secondary" :disabled="busy" @click="$emit('close')">
          {{ tr('cancel') }}
        </button>
        <button
          type="submit"
          class="btn"
          :class="danger ? 'btn-danger' : 'btn-primary'"
          :disabled="busy || disabled"
        >
          {{ submit || tr('confirm') }}
        </button>
      </div>
    </form></BaseDialog
  >
</template>
