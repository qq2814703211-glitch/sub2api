<template>
  <HelpTooltip
    v-if="source"
    trigger="auto"
    inline
    :class="amountClass"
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
  <span v-else-if="amountClass" :class="amountClass">{{ formatted }}</span>
  <template v-else>{{ formatted }}</template>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import HelpTooltip from '@/components/common/HelpTooltip.vue'
import { useMonitorText } from './presentation'

const props = defineProps<{
  value?: string | null
  currency: string
  kind?: 'profit'
  estimated?: boolean
  description?: string
}>()
const { amount, label } = useMonitorText()
const formatted = computed(() => amount(props.value, props.currency))
const amountClass = computed(() => {
  // Check the decimal string directly to preserve the sign of very small losses.
  const value = props.value
  return props.kind === 'profit' && value?.startsWith('-') && /[1-9]/.test(value)
    ? 'text-red-700 dark:text-red-300'
    : undefined
})
const source = computed(() => {
  if (props.value == null) return ''
  if (props.description) return props.description
  return props.estimated ? label('profit.estimatedCost') : ''
})
</script>
