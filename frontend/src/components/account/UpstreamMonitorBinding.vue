<template>
  <section class="space-y-3 rounded-xl border border-gray-500/25 p-4 text-sm">
    <label class="block">
      {{ label('source') }}
      <select v-model="mode" class="input" data-binding-mode>
        <option value="keep">{{ label('keep') }}</option>
        <option value="link">{{ label('link') }}</option>
        <option v-if="current" value="unlink">{{ label('unlink') }}</option>
      </select>
    </label>
    <div v-if="current" class="flex flex-wrap gap-2 [overflow-wrap:anywhere]">
      <b>{{ current.group_name }}</b>
      <span>{{ current.channel_name?.trim() || label('channelNumber', { id: current.channel_id }) }}</span>
      <span v-if="current.remote_key_masked">{{ current.remote_key_masked }}</span>
      <span>{{ t('admin.accounts.billingRateMultiplier') }} · {{ appliedRate == null ? label('noData') : appliedRate + '×' }}</span>
      <span>{{ label('last') }} · {{ time(current.last_success_at) }}</span>
      <span v-if="mode === 'unlink'"
        >{{ label('restore') }} ·
        {{
          current.restore_rate_multiplier == null
            ? label('noData')
            : current.restore_rate_multiplier + '×'
        }}</span
      >
      <strong v-if="current.anomaly" role="alert">
        {{ label('anomaly') }} · {{ label(current.anomaly) }}
      </strong>
    </div>
    <template v-if="mode === 'link'">
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="min-w-0">
          {{ label('bindingAccount') }}
          <select
            v-model="channel"
            data-channel
            class="input"
            :disabled="loadingAccounts || !channels.length"
            required
          >
            <option :value="undefined" disabled>{{ label('choose') }}</option>
            <option v-for="item in channels" :key="item.id" :value="item.id">
              {{ item.name?.trim() || label('channelNumber', { id: item.id }) }} · #{{ item.id }}
            </option>
          </select>
        </label>
        <label class="min-w-0">
          {{ label('remote') }}
          <select
            v-model="keyRef"
            data-key-ref
            class="input"
            :disabled="loadingOptions || !keys.length"
            required
            @change="confirmedGroup = undefined"
          >
            <option value="" disabled>{{ label('choose') }}</option>
            <option v-for="key in keys" :key="key.id" :value="localKeyRef(key)">
              {{ key.name }} · {{ key.masked_ref }} · #{{ key.id }} / {{ keyGroupLabel(key) }}
            </option>
          </select>
        </label>
      </div>
      <template v-if="selectedKey">
        <label v-if="requiresGroupConfirmation" class="block">
          {{ label('bindingConfirmGroup') }}
          <select v-model="confirmedGroup" data-group class="input" :disabled="!eligibleGroups.length" required>
            <option :value="undefined" disabled>{{ label('choose') }}</option>
            <option v-for="g in eligibleGroups" :key="g.group_id" :value="g.group_id">
              {{ g.name }} · #{{ g.group_id }}
            </option>
          </select>
        </label>
        <p v-else-if="fixedGroup" data-binding-fixed-group>{{ label('group') }} · {{ fixedGroup.name }} · #{{ fixedGroup.group_id }}</p>
        <p v-else role="alert">
          {{ label('bindingGroupMissing') }}
          <span v-if="selectedKey.group_key">({{ selectedKey.group_key }})</span>
        </p>
        <p v-if="requiresGroupConfirmation && !eligibleGroups.length" role="status">{{ label('bindingNoGroups') }}</p>
        <p v-else-if="fixedGroup && targetRate == null" role="alert">{{ label('bindingGroupUnavailable') }}</p>
      </template>
      <div v-if="target && targetRate != null" class="space-y-1">
        <p data-binding-preview-rate>{{ t('admin.accounts.billingRateMultiplier') }} · {{ targetRate }}×</p>
        <p
          v-if="target.effective_base_ratio != null && Number(target.effective_base_ratio) !== targetRate"
          class="text-xs text-gray-600 dark:text-gray-300"
        >{{ label('upstreamGroupRate') }} · {{ target.effective_base_ratio }}×</p>
      </div>
      <p v-if="loadingAccounts || loadingOptions" role="status">{{ t('common.loading') }}</p>
      <p v-else-if="accountsError" role="alert">{{ label('bindingAccountsFailed') }}</p>
      <p v-else-if="optionsError" role="alert">{{ label('bindingOptionsFailed') }}</p>
      <p v-else-if="optionsOutdated" role="alert">{{ label('staleGroup') }}</p>
      <p v-else-if="!channels.length" role="status">{{ label('bindingNoChannels') }}</p>
      <p v-else-if="data && !keys.length" role="status">{{ label('bindingNoKeys') }}</p>
      <p v-if="data?.cached" role="status" data-binding-cache>
        {{ label('bindingCache') }}
        <span v-if="data.observed_at">{{ label('bindingCacheAt', { time: time(data.observed_at) }) }}</span>
      </p>
      <button
        v-if="channel != null || !channels.length"
        class="btn btn-secondary btn-sm"
        type="button"
        data-binding-reload
        :disabled="loadingAccounts || loadingOptions"
        @click="reload"
      >
        {{ label('reload') }}
      </button>
    </template>
  </section>
</template>
<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
import { monitor, type BindingChannel, type BindingGroup, type BindingKey, type BindingOptions } from '@/api/admin/upstreamMonitor'
import type { MonitorBinding, MonitorBindingChange } from '@/types'

const props = defineProps<{ current?: MonitorBinding | null; rate?: number | null }>()
const { label, t, time } = useMonitorText()
const appliedRate = computed(() => props.current?.rate_applied ?? props.rate)
const mode = ref<'keep' | 'link' | 'unlink'>('keep')
const linking = computed(() => mode.value === 'link')
const channels = shallowRef<BindingChannel[]>([])
const loadingAccounts = ref(false)
const accountsError = ref(false)
const accountsAttempt = ref(0)
const channel = ref<number>()
const activeChannel = computed(() => linking.value ? channel.value : undefined)
const data = shallowRef<BindingOptions>()
const loadingOptions = ref(false)
const optionsError = ref(false)
const optionsOutdated = ref(false)
const optionsAttempt = ref(0)
const keyRef = ref('')
const confirmedGroup = ref<number>()

const keys = computed(() => (data.value?.keys ?? []).filter(
  (key) => key.channel_id === activeChannel.value && key.status === 'active'
))
const groups = computed(() => new Map((data.value?.groups ?? []).map((g) => [g.group_id, g])))
const eligibleGroups = computed(() => Array.from(groups.value.values())
  .filter((g) => groupRate(g) != null)
  .sort((a, b) => Number(b.pinned) - Number(a.pinned)))
const selectedKey = computed(() => keys.value.find((key) => localKeyRef(key) === keyRef.value))
const fixedGroup = computed(() => groups.value.get(selectedKey.value?.group_id ?? 0))
const requiresGroupConfirmation = computed(() => selectedKey.value && canConfirmGroup(selectedKey.value))
const target = computed(() => requiresGroupConfirmation.value
  ? eligibleGroups.value.find((g) => g.group_id === confirmedGroup.value)
  : fixedGroup.value)
const targetRate = computed(() => groupRate(target.value))

const localKeyRef = (key: BindingKey) => 'local:' + key.id
function canConfirmGroup(key: BindingKey) {
  const groupKey = key.group_key?.trim()
  return !(key.group_id && key.group_id > 0) && (!groupKey || groupKey === 'name:auto')
}
function keyGroupLabel(key: BindingKey) {
  const group = groups.value.get(key.group_id ?? 0)
  if (group) return group.name + ' · #' + group.group_id
  if (canConfirmGroup(key)) return label('bindingGroupUnconfirmed')
  return label('group_missing') + ' · ' + (key.group_key || '#' + key.group_id)
}
function groupRate(group?: BindingGroup) {
  if (group?.status !== 'active') return null
  // Some older group records omit the converted rate. Null marks a failed conversion.
  const rate = group.account_rate_multiplier === undefined
    ? Math.round(Number(group.effective_base_ratio) * 10000) / 10000
    : group.account_rate_multiplier
  return rate != null && rate > 0 && rate <= 100 ? rate : null
}

watch([linking, accountsAttempt], async ([enabled], _, onCleanup) => {
  accountsError.value = false
  loadingAccounts.value = enabled
  if (!enabled) {
    channel.value = undefined
    channels.value = []
    return
  }
  let stale = false
  onCleanup(() => { stale = true })
  try {
    const result = await monitor.bindingChannels()
    if (!stale) channels.value = result
  } catch {
    if (!stale) accountsError.value = true
  } finally {
    if (!stale) loadingAccounts.value = false
  }
})

watch([activeChannel, optionsAttempt], async ([id], [previousId], onCleanup) => {
  data.value = undefined
  optionsError.value = false
  optionsOutdated.value = false
  loadingOptions.value = id != null
  confirmedGroup.value = undefined
  if (id !== previousId) keyRef.value = ''
  if (id == null) return
  let stale = false
  onCleanup(() => { stale = true })
  try {
    const result = await monitor.bindingOptions(id)
    if (stale) return
    if (result.channel_id !== id) {
      optionsError.value = true
      return
    }
    data.value = result
    if (!selectedKey.value) keyRef.value = ''
  } catch {
    if (!stale) optionsError.value = true
  } finally {
    if (!stale) loadingOptions.value = false
  }
})

function reload() {
  if (channel.value == null) accountsAttempt.value++
  else optionsAttempt.value++
}

const change = computed<MonitorBindingChange | null | undefined>(() => {
  if (mode.value === 'unlink') return null
  if (!linking.value || optionsOutdated.value || !data.value || !selectedKey.value || !target.value || targetRate.value == null) return undefined
  return {
    group_id: target.value.group_id,
    revision: target.value.revision,
    remote_key_ref: localKeyRef(selectedKey.value),
    channel_revision: data.value.channel_revision
  }
})
function requireReload(failedChange: unknown) {
  if (change.value === failedChange) optionsOutdated.value = true
}
defineExpose({ change, linking, requireReload })
</script>
