<script setup lang="ts">
import BaseDialog from '@/components/common/BaseDialog.vue'
import { useClipboard } from '@/composables/useClipboard'
import { useTeam } from './useTeam'
const { copyToClipboard } = useClipboard()
const { tr } = useTeam()
defineProps<{ value: string; title: string }>()
defineEmits<{ close: [] }>()
</script>
<template>
  <BaseDialog :show="true" :title="title" :close-on-escape="false" :show-close-button="false"
    ><div class="tc stack">
      <p>{{ tr('once') }}</p>
      <code class="panel select-all" data-testid="team-receipt">{{ value }}</code>
      <div class="line justify-end">
        <slot /><button class="btn btn-secondary" @click="copyToClipboard(value)">
          {{ tr('copy') }}</button
        ><button class="btn btn-primary" @click="$emit('close')">{{ tr('done') }}</button>
      </div>
    </div></BaseDialog
  >
</template>
