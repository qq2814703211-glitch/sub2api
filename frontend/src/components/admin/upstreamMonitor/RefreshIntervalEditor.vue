<template>
  <div class="min-w-0 max-w-full">
    <dt class="text-xs text-gray-600 dark:text-gray-300">{{ label('defaultRefresh') }}</dt>
    <dd class="mt-1">
      <div class="flex flex-wrap items-center gap-x-2">
        <span class="break-words font-medium tabular-nums">{{ interval(seconds) }}</span>
        <button
          v-if="!editing"
          ref="editButton"
          type="button"
          class="btn btn-secondary btn-sm min-h-11 sm:min-h-8"
          :aria-label="label('editDefaultRefresh')"
          @click="open"
        >
          {{ label('changeDefaultRefresh') }}
        </button>
      </div>
      <form
        v-if="editing"
        class="mt-2 max-w-full sm:w-72"
        :aria-busy="saving"
        @submit.prevent="save"
        @keydown.esc.stop.prevent="close"
      >
        <p :id="helpId" class="mb-2 text-xs text-gray-600 dark:text-gray-300">
          {{ label('defaultRefreshHelp') }}
        </p>
        <div class="grid grid-cols-[minmax(0,1fr)_auto] gap-2">
          <label class="min-w-0">
            <span class="input-label">{{ label('defaultRefreshValue') }}</span>
            <input
              ref="valueInput"
              v-model.trim="value"
              type="text"
              inputmode="numeric"
              class="input min-h-11 tabular-nums sm:min-h-9"
              :class="{ 'input-error': invalid }"
              :aria-invalid="invalid || undefined"
              :aria-describedby="invalid ? helpId + ' ' + errorId : helpId"
              :disabled="saving"
              @input="invalid = false"
            />
          </label>
          <label>
            <span class="input-label">{{ label('defaultRefreshUnit') }}</span>
            <select v-model="unit" class="input min-h-11 sm:min-h-9" :disabled="saving" @change="invalid = false">
              <option value="minutes">{{ label('defaultRefreshMinutes') }}</option>
              <option value="seconds">{{ label('defaultRefreshSeconds') }}</option>
            </select>
          </label>
        </div>
        <p v-if="invalid" :id="errorId" role="alert" class="mt-2 text-xs text-red-700 dark:text-red-300">
          {{ label('defaultRefreshInvalid', { max: maxAmount }) }}
        </p>
        <p v-if="failed" role="alert" class="mt-2 text-xs text-red-700 dark:text-red-300">
          {{ label('defaultRefreshSaveFailed') }}
        </p>
        <div class="mt-2 flex flex-wrap gap-2">
          <button type="submit" class="btn btn-primary btn-sm min-h-11 sm:min-h-8" :disabled="saving">
            {{ t(saving ? 'common.saving' : 'common.save') }}
          </button>
          <button type="button" class="btn btn-secondary btn-sm min-h-11 sm:min-h-8" :disabled="saving" @click="close">
            {{ t('common.cancel') }}
          </button>
        </div>
      </form>
      <p role="status" class="text-xs text-gray-600 dark:text-gray-300" :class="{ 'mt-1': saved }">
        {{ saved ? label('defaultRefreshSaved') : '' }}
      </p>
    </dd>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, useId } from 'vue'
import { monitor } from '@/api/admin/upstreamMonitor'
import { useMonitorText } from './presentation'

const props = defineProps<{ seconds: number }>()
const emit = defineEmits<{ saved: [newSeconds: number] }>()
const { interval, label, t } = useMonitorText()

const id = useId()
const helpId = id + '-help'
const errorId = id + '-error'
const maxSeconds = 2_147_483_647
const valueInput = ref<HTMLInputElement>()
const editButton = ref<HTMLButtonElement>()
const editing = ref(false)
const saving = ref(false)
const invalid = ref(false)
const failed = ref(false)
const saved = ref(false)
const value = ref('')
const unit = ref<'minutes' | 'seconds'>('minutes')
const multiplier = computed(() => unit.value === 'minutes' ? 60 : 1)
const maxAmount = computed(() => Math.floor(maxSeconds / multiplier.value))

async function open() {
  unit.value = props.seconds % 60 === 0 ? 'minutes' : 'seconds'
  value.value = String(props.seconds / multiplier.value)
  invalid.value = false
  failed.value = false
  saved.value = false
  editing.value = true
  await nextTick()
  valueInput.value?.focus()
  valueInput.value?.select()
}

async function close() {
  if (saving.value) return
  editing.value = false
  await nextTick()
  editButton.value?.focus()
}

async function save() {
  if (saving.value) return
  failed.value = false
  const amount = Number(value.value)
  if (!/^[0-9]+$/.test(value.value) || amount < 1 || amount > maxAmount.value) {
    invalid.value = true
    valueInput.value?.focus()
    return
  }
  invalid.value = false
  saving.value = true
  try {
    const result = await monitor.saveRefreshInterval(amount * multiplier.value)
    emit('saved', result.default_refresh_interval_seconds)
    saved.value = true
  } catch {
    failed.value = true
  } finally {
    saving.value = false
  }
  if (saved.value) {
    await close()
  } else {
    await nextTick()
    valueInput.value?.focus()
  }
}
</script>
