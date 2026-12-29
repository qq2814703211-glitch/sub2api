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
      <span>{{ label('applied') }} {{ appliedRate == null ? label('noData') : appliedRate + '×' }}</span>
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
        <label>
          {{ label('channel') }}
          <select v-model="channel" data-channel class="input" :disabled="loading" required @change="resetGroup">
            <option :value="undefined" disabled>{{ label('choose') }}</option>
            <option v-for="[id, item] in channels" :key="id" :value="id">
              {{ item.name }} · #{{ id }}
            </option>
          </select>
        </label>
        <label>
          {{ label('pinned') }}
          <select
            v-model="group"
            class="input"
            data-group
            required
            :disabled="loading || !channel"
            @change="keyRef = ''"
          >
            <option :value="undefined" disabled>{{ label('choose') }}</option>
            <option v-for="g in options" :key="g.group_id" :value="g.group_id">
              {{ g.name }} · #{{ g.group_id }}
            </option>
          </select>
        </label>
      </div>
      <template v-if="target">
        <p>{{ label('applied') }} · {{ target.rate }}×</p>
        <label class="block">
          {{ label('remote') }}
          <select v-model="keyRef" data-key-ref class="input" :disabled="loading || keysLoading">
            <option value="">{{ label('noRemoteKey') }}</option>
            <option v-if="keyRef && !keys.has(keyRef)" :value="keyRef" disabled>
              {{ loading || keysLoading ? t('common.loading') : label('remote_key_missing') }}
            </option>
            <option v-for="[ref, item] in keys" :key="ref" :value="ref">
              {{ item.name }} · {{ item.masked_ref }} · #{{ item.id }}
            </option>
          </select>
        </label>
        <p v-if="keysLoading" role="status">{{ t('common.loading') }}</p>
        <p v-else-if="keyError" role="alert">{{ keyError }}</p>
      </template>
      <p v-if="loading" role="status">{{ t('common.loading') }}</p>
      <p v-else-if="error" role="alert">{{ error }}</p>
      <p v-else-if="!channels.size">{{ label('noPins') }}</p>
      <button class="btn btn-secondary btn-sm" type="button" :disabled="loading" @click="load">
        {{ label('reload') }}
      </button>
    </template>
  </section>
</template>
<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
import { monitor, type Pinned, type RemoteKey } from '@/api/admin/upstreamMonitor'
import type { MonitorBinding, MonitorBindingChange } from '@/types'
const props = defineProps<{ current?: MonitorBinding | null; rate?: number | null }>()
const { label, t, problem, time } = useMonitorText()
const appliedRate = computed(() => props.current?.rate_applied ?? props.rate)
const mode = ref<'keep' | 'link' | 'unlink'>('keep'),
  loading = ref(false),
  error = ref('')
type GroupOption = Pinned & { rate: number }
const channels = shallowRef(new Map<number, { name: string; groups: GroupOption[] }>())
const channel = ref<number>(),
  group = ref<number>(),
  keyRef = ref('')
const keys = shallowRef(new Map<string, RemoteKey>())
const keysLoading = ref(false)
const keyError = ref('')
const options = computed(() => channel.value == null ? [] : channels.value.get(channel.value)?.groups ?? [])
const target = computed(() => options.value.find((g) => g.group_id === group.value))
const keyChannel = computed(() => mode.value === 'link' && !loading.value && !error.value ? target.value?.channel_id : undefined)
watch(keyChannel, async (id, _, onCleanup) => {
  keys.value = new Map()
  keyError.value = ''
  keysLoading.value = false
  if (id == null) return
  let stale = false
  onCleanup(() => {
    stale = true
  })
  keysLoading.value = true
  try {
    const result = await monitor.keys(id)
    if (!stale) keys.value = new Map(result.filter((k) => k.status === 'active' && k.channel_id === id)
      .map((k) => ['local:' + k.id, k]))
  } catch (err) {
    if (!stale) keyError.value = problem(err)
  } finally {
    if (!stale) keysLoading.value = false
  }
})
// Same rounding and bounds as UpstreamMonitorBindingBaseRate. Never send this preview as a manual rate.
function preview(g: Pinned) {
  return Math.round(Number(g.effective_base_ratio) * 10000) / 10000
}
function resetGroup() {
  group.value = undefined
  keyRef.value = ''
}
async function load() {
  if (loading.value) return
  loading.value = true
  error.value = ''
  try {
    const byChannel = new Map<number, { name: string; groups: GroupOption[] }>()
    for (const pin of await monitor.pins()) {
      if (pin.status !== 'active') continue
      const rate = preview(pin)
      if (!(rate > 0 && rate <= 100)) continue
      let entry = byChannel.get(pin.channel_id)
      if (!entry) {
        entry = { name: pin.channel_name, groups: [] }
        byChannel.set(pin.channel_id, entry)
      }
      entry.groups.push({ ...pin, rate })
    }
    channels.value = byChannel
    if (channel.value != null && !byChannel.has(channel.value)) channel.value = undefined
    if (!target.value) resetGroup()
  } catch (e) {
    error.value = problem(e)
  } finally {
    loading.value = false
  }
}
watch(mode, (v) => {
  if (v === 'link') void load()
})
const change = computed<MonitorBindingChange | null | undefined>(() => {
  if (mode.value === 'unlink') return null
  if (mode.value !== 'link' || loading.value || error.value || !target.value) return undefined
  if (keyRef.value && !keys.value.has(keyRef.value)) return undefined
  return {
    group_id: target.value.group_id,
    revision: target.value.revision,
    ...(keyRef.value ? { remote_key_ref: keyRef.value } : {})
  }
})
defineExpose({ change, linking: computed(() => mode.value === 'link') })
</script>
