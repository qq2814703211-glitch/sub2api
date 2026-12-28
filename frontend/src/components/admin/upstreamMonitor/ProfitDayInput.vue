<template>
  <div class="flex min-w-0 flex-wrap items-end gap-2">
    <label class="flex min-w-0 flex-col gap-1 text-xs font-medium text-gray-700 dark:text-gray-300">
      {{ label('profit.date') }}
      <input
        data-profit-date
        :value="day"
        :max="today || undefined"
        :disabled="disabled"
        type="date"
        class="input min-h-11 w-auto min-w-0 max-w-full tabular-nums sm:min-h-9"
        @change="change"
      />
    </label>
    <button
      type="button"
      data-profit-today
      class="btn btn-secondary btn-sm min-h-11 sm:min-h-9"
      :disabled="disabled"
      @click="emit('change', '')"
    >
      {{ label('profit.today') }}
    </button>
  </div>
</template>

<script setup lang="ts">
import { useMonitorText } from './presentation'

const props = defineProps<{ day: string; today?: string; disabled?: boolean }>()
const emit = defineEmits<{ change: [day: string] }>()
const { label } = useMonitorText()

function change(event: Event) {
  const input = event.target as HTMLInputElement
  if (!input.validity.valid) {
    input.value = props.day
    return
  }
  if (!input.value) input.value = props.day
  emit('change', input.value)
}
</script>
