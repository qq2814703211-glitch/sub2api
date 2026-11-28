<template>
  <fieldset class="mt-4 space-y-3 border-t border-gray-200 pt-4 dark:border-dark-400">
    <legend class="input-label">{{ t('deepseekTools.pricingTitle') }}</legend>
    <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('deepseekTools.pricingHint') }}</p>
    <div class="grid grid-cols-1 gap-3 md:grid-cols-3">
      <label v-for="tool in deepseekTools" :key="tool.id" class="input-label">
        {{ t(`deepseekTools.price.${tool.id}`) }}
        <input v-model.number="form[tool.field]" :name="tool.field" type="number" min="0" step="any" class="input mt-1" />
      </label>
    </div>
    <label class="flex items-center gap-2 text-sm">
      <input v-model="form.tool_rate_independent" type="checkbox" name="tool_rate_independent" />
      {{ t('deepseekTools.independent') }}
    </label>
    <label v-if="form.tool_rate_independent" class="input-label">
      {{ t('deepseekTools.multiplier') }}
      <input v-model.number="form.tool_rate_multiplier" name="tool_rate_multiplier" type="number" min="0" step="any" class="input mt-1" />
    </label>
  </fieldset>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { deepseekTools, type DeepseekPricingForm } from '@/utils/deepseekTools'
const form = defineModel<DeepseekPricingForm>({ required: true })
const { t } = useI18n()
</script>
