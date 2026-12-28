<template>
  <HelpTooltip
    v-if="source"
    trigger="auto"
    inline
    :content="source"
    :data-profit-source="source"
  >
    <template #trigger>
      {{ formatted }}<sup
        v-if="estimated"
        class="ml-0.5 text-amber-800 dark:text-amber-300"
        aria-hidden="true"
        data-profit-estimate
      >*</sup>
    </template>
  </HelpTooltip>
  <template v-else>{{ formatted }}</template>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import HelpTooltip from '@/components/common/HelpTooltip.vue'
import { useMonitorText } from './presentation'

const props = defineProps<{
  value?: string | null
  currency: string
  estimated?: boolean
  description?: string
}>()
const { amount, label } = useMonitorText()
const formatted = computed(() => amount(props.value, props.currency))
const source = computed(() => {
  if (props.value == null) return ''
  if (props.description) return props.description
  return props.estimated ? label('profit.estimatedCost') : ''
})
</script>
