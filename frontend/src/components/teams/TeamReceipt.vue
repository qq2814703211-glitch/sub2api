<script setup lang="ts">
import BaseDialog from '@/components/common/BaseDialog.vue'
import { useClipboard } from '@/composables/useClipboard'
import { useTeam } from './useTeam'

const { copyToClipboard } = useClipboard()
const { tr } = useTeam()
defineProps<{ value: string; title: string; hint: string }>()
defineEmits<{ close: [] }>()
</script>

<template>
  <BaseDialog :show="true" :title="title" :close-on-escape="false" :show-close-button="false">
    <p class="mb-3 text-sm text-gray-600 dark:text-gray-400">{{ hint }}</p>
    <code class="team-surface block select-all rounded-lg bg-gray-100 p-3 text-sm dark:bg-dark-800" data-testid="team-receipt">{{ value }}</code>
    <template #footer>
      <div class="team-ui flex flex-wrap justify-end gap-2">
        <slot />
        <button type="button" class="btn btn-secondary" @click="copyToClipboard(value)">{{ tr('copy') }}</button>
        <button type="button" class="btn btn-primary" @click="$emit('close')">{{ tr('done') }}</button>
      </div>
    </template>
  </BaseDialog>
</template>
