<template>
  <div class="flex min-w-0 flex-wrap items-center gap-2" role="group" :aria-label="t('dashboard.timeRange')">
    <DateRangePicker class="range min-w-0 max-sm:w-full" :start-date="startDate" :end-date="endDate"
      @change="apply" />
    <select v-model="granularity" class="input min-h-11 w-auto max-sm:flex-1" :aria-label="t('dashboard.granularity')">
      <option value="day">{{ t('dashboard.day') }}</option>
      <option value="hour">{{ t('dashboard.hour') }}</option>
    </select>
    <button type="button" class="btn btn-secondary ml-auto min-h-11" :disabled="refreshing" @click="$emit('refresh')">
      {{ refreshing ? t('common.loading') : t('common.refresh') }}
    </button>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import DateRangePicker from '@/components/common/DateRangePicker.vue'

const { t } = useI18n()
const startDate = defineModel<string>('startDate', { required: true })
const endDate = defineModel<string>('endDate', { required: true })
const granularity = defineModel<'day' | 'hour'>('granularity', { required: true })
defineProps<{ refreshing: boolean }>()
defineEmits<{ refresh: [] }>()

function apply(range: { startDate: string; endDate: string }) {
  if (!range.startDate || !range.endDate || range.startDate > range.endDate) return
  startDate.value = range.startDate
  endDate.value = range.endDate
}
</script>

<style scoped>
.range :deep(.date-picker-trigger) { min-height: 44px; }
.range :deep(.date-picker-dropdown) { min-width: 0; width: min(360px, 100vw - 2rem); }
@media (max-width: 639px) {
  .range :deep(.date-picker-trigger) { width: 100%; justify-content: space-between; }
  .range :deep(.date-picker-custom) { display: grid; }
  .range :deep(.date-picker-separator) { display: none; }
  .range :deep(.date-picker-dropdown) { max-height: 70dvh; overflow-y: auto; }
}
</style>
