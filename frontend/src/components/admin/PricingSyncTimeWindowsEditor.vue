<template>
  <section class="mt-4 border-t border-gray-200 pt-3 dark:border-dark-700" :data-testid="`pricing-time-editor-${rowId}`">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div class="min-w-0">
        <h4 class="text-xs font-semibold text-gray-800 dark:text-gray-200">{{ text('title') }}</h4>
        <p class="mt-1 text-xs text-gray-600 dark:text-gray-400">{{ text(canAdd ? 'hint' : 'errMode') }}</p>
      </div>
      <div class="flex flex-wrap gap-1">
        <button
          v-if="showPreset && !modelValue.length"
          type="button"
          class="btn btn-secondary btn-sm"
          :data-testid="`pricing-time-preset-${rowId}`"
          @click="emit('update:modelValue', deepSeekPeakWindows())"
        >
          {{ text('deepSeekPreset') }}
        </button>
        <button
          type="button"
          class="btn btn-secondary btn-sm"
          :data-testid="`pricing-time-add-${rowId}`"
          :disabled="!canAdd || modelValue.length >= MAX_TIME_WINDOWS"
          @click="addWindow"
        >
          <Icon name="plus" size="xs" />
          {{ text('add') }}
        </button>
        <button
          v-if="modelValue.length > 1"
          type="button"
          class="btn btn-ghost btn-sm text-red-700 dark:text-red-400"
          :data-testid="`pricing-time-clear-${rowId}`"
          @click="emit('update:modelValue', [])"
        >
          {{ text('clear') }}
        </button>
      </div>
    </div>

    <template v-if="modelValue.length">
      <label class="mt-3 block w-full sm:max-w-xs">
        <span class="text-xs font-medium text-gray-700 dark:text-gray-300">{{ text('timezone') }}</span>
        <input
          :value="modelValue[0].timezone"
          type="text"
          autocomplete="off"
          spellcheck="false"
          class="input mt-1 w-full font-mono text-sm"
          :data-testid="`pricing-time-timezone-${rowId}`"
          :placeholder="DEFAULT_TIMEZONE"
          @input="setTimezone(($event.target as HTMLInputElement).value)"
        />
      </label>
      <p class="mt-1 text-xs text-gray-600 dark:text-gray-400">{{ text('clockHint') }}</p>

      <div class="mt-3 space-y-3">
        <fieldset
          v-for="(period, index) in modelValue"
          :key="index"
          class="min-w-0 rounded-lg border border-gray-200 px-3 pb-3 dark:border-dark-700"
          :data-testid="`pricing-time-window-${rowId}-${index}`"
        >
          <legend class="px-1 text-xs font-semibold text-gray-800 dark:text-gray-200">
            {{ text('windowNumber', { number: index + 1 }) }}
          </legend>
          <div class="mt-2 grid grid-cols-2 gap-2 sm:grid-cols-3">
            <label v-for="field in windowFields" :key="field.key" class="block min-w-0">
              <span class="text-xs font-medium text-gray-700 dark:text-gray-300">{{ text(field.key) }}</span>
              <input
                :value="period[field.key]"
                type="text"
                :inputmode="field.key === 'multiplier' ? 'decimal' : 'text'"
                autocomplete="off"
                :placeholder="field.placeholder"
                class="input mt-1 w-full font-mono text-sm"
                :data-testid="`pricing-time-${field.key}-${rowId}-${index}`"
                @input="updateWindow(index, { [field.key]: ($event.target as HTMLInputElement).value.replace(/：/g, ':') })"
              />
            </label>
          </div>
          <fieldset class="mt-3 min-w-0">
            <legend class="text-xs font-medium text-gray-700 dark:text-gray-300">{{ text('days') }}</legend>
            <div class="mt-1 flex flex-wrap items-center gap-1">
              <button
                type="button"
                class="btn btn-sm"
                :aria-pressed="period.weekdays === undefined"
                :class="period.weekdays === undefined ? 'btn-primary' : 'btn-secondary'"
                :data-testid="`pricing-time-everyday-${rowId}-${index}`"
                @click="updateWindow(index, { weekdays: undefined })"
              >
                {{ text('everyDay') }}
              </button>
              <button
                v-for="day in TIME_WINDOW_WEEKDAYS"
                :key="day"
                type="button"
                class="btn btn-sm"
                :class="period.weekdays?.includes(day) ? 'btn-primary' : 'btn-secondary'"
                :aria-pressed="Boolean(period.weekdays?.includes(day))"
                :data-testid="`pricing-time-day-${rowId}-${index}-${day}`"
                @click="toggleDay(index, day)"
              >
                {{ t(`admin.modelPricingSync.v2.day.${day}`) }}
              </button>
            </div>
          </fieldset>
          <div class="mt-2 flex flex-wrap items-center justify-between gap-2">
            <label class="inline-flex items-center gap-2 text-xs text-gray-700 dark:text-gray-300">
              <input
                :checked="period.exclude_cn_holidays === true"
                type="checkbox"
                class="rounded border-gray-300 text-primary-600 dark:border-dark-600 dark:bg-dark-800"
                :data-testid="`pricing-time-holidays-${rowId}-${index}`"
                @change="updateWindow(index, { exclude_cn_holidays: ($event.target as HTMLInputElement).checked || undefined })"
              />
              {{ t('admin.modelPricingSync.v2.excludeHolidays') }}
            </label>
            <button
              type="button"
              class="btn btn-ghost btn-sm text-red-700 dark:text-red-400"
              :data-testid="`pricing-time-remove-${rowId}-${index}`"
              @click="removeWindow(index)"
            >
              <Icon name="trash" size="xs" />
              {{ text('remove') }}
            </button>
          </div>
        </fieldset>
      </div>
    </template>
    <p v-if="error" class="input-error-text mt-2" role="alert" :data-testid="`pricing-time-error-${rowId}`">{{ error }}</p>
  </section>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import { DEFAULT_TIMEZONE, MAX_TIME_WINDOWS, TIME_WINDOW_WEEKDAYS, deepSeekPeakWindows, type ManualTimeWindowDraft } from './pricingSyncTimeWindows'

const props = defineProps<{
  modelValue: ManualTimeWindowDraft[]
  rowId: number
  canAdd: boolean
  showPreset: boolean
  error?: string
}>()
const emit = defineEmits<{ 'update:modelValue': [value: ManualTimeWindowDraft[]] }>()
const { t } = useI18n()
const text = (key: string, params?: Record<string, number>) => t(`admin.modelPricingSync.v2.timeWindows.${key}`, params ?? {})
const windowFields = [
  { key: 'start', placeholder: '09:00' },
  { key: 'end', placeholder: '18:00' },
  { key: 'multiplier', placeholder: '2' }
] as const

function setTimezone(timezone: string) {
  emit('update:modelValue', props.modelValue.map(window => ({ ...window, timezone })))
}

function addWindow() {
  if (!props.canAdd || props.modelValue.length >= MAX_TIME_WINDOWS) return
  const timezone = props.modelValue[0]?.timezone ?? DEFAULT_TIMEZONE
  emit('update:modelValue', [...props.modelValue, { timezone, start: '', end: '', multiplier: '1' }])
}

function updateWindow(index: number, changes: Partial<ManualTimeWindowDraft>) {
  emit('update:modelValue', props.modelValue.map((window, i) => i === index ? { ...window, ...changes } : window))
}

function removeWindow(index: number) {
  emit('update:modelValue', props.modelValue.filter((_, i) => i !== index))
}

function toggleDay(index: number, day: number) {
  const days = props.modelValue[index].weekdays ?? []
  const selected = days.includes(day) ? days.filter(value => value !== day) : [...days, day]
  updateWindow(index, { weekdays: TIME_WINDOW_WEEKDAYS.filter(value => selected.includes(value)) })
}
</script>
