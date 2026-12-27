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
    <div v-if="current" class="flex flex-wrap gap-2 break-all">
      <b>{{ current.group_name }}</b>
      <span>{{ label('channel') }} #{{ current.channel_id }}</span>
      <span>{{ current.remote_key_masked }}</span>
      <span>{{ label('applied') }} {{ rate == null ? label('noData') : rate + '×' }}</span>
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
          <select v-model="channel" data-channel class="input" required @change="resetGroup">
            <option :value="undefined" disabled>{{ label('choose') }}</option>
            <option v-for="[id, name] in channels" :key="id" :value="id">
              {{ name }} · #{{ id }}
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
            :disabled="!channel"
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
        <p>{{ label('applied') }} · {{ preview(target) }}×</p>
        <label class="block">
          {{ label('remote') }}
          <select v-model="keyRef" data-key-ref class="input" :disabled="keysLoading">
            <option value="">{{ label('noRemoteKey') }}</option>
            <option v-for="item in keys" :key="item.id" :value="'local:' + item.id">
              {{ item.name }} · {{ item.masked_ref }} · #{{ item.id }}
            </option>
          </select>
          <span v-if="keyError" role="alert">{{ keyError }}</span>
        </label>
      </template>
      <p v-if="loading">{{ t('common.loading') }}</p>
      <p v-else-if="error" role="alert">{{ error }}</p>
      <p v-else-if="!channels.size">{{ label('noPins') }}</p>
      <button class="btn btn-secondary btn-sm" type="button" :disabled="loading" @click="load">
        {{ label('reload') }}
      </button>
    </template>
  </section>
</template>
<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
import { monitor, type Pinned, type RemoteKey } from '@/api/admin/upstreamMonitor'
import type { MonitorBinding, MonitorBindingChange } from '@/types'
defineProps<{ current?: MonitorBinding | null; rate?: number | null }>()
const { label, t, problem, time } = useMonitorText()
const mode = ref<'keep' | 'link' | 'unlink'>('keep'),
  pins = ref<Pinned[]>([]),
  loading = ref(false),
  error = ref('')
const channel = ref<number>(),
  group = ref<number>(),
  keyRef = ref('')
const keys = ref<RemoteKey[]>([])
const keysLoading = ref(false)
const keyError = ref('')
watch([channel, mode], async ([id, action], _, onCleanup) => {
  keys.value = []
  keyError.value = ''
  keyRef.value = ''
  keysLoading.value = false
  if (action !== 'link' || !id) return
  let stale = false
  onCleanup(() => {
    stale = true
  })
  keysLoading.value = true
  try {
    const result = await monitor.keys(id)
    if (!stale) keys.value = result.filter((k) => k.status === 'active' && k.channel_id === id)
  } catch (err) {
    if (!stale) keyError.value = problem(err)
  } finally {
    if (!stale) keysLoading.value = false
  }
})
const channels = computed(() => new Map(pins.value.map((g) => [g.channel_id, g.channel_name])))
const options = computed(() => pins.value.filter((g) => g.channel_id === channel.value))
const target = computed(() => options.value.find((g) => g.group_id === group.value))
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
  pins.value = []
  try {
    pins.value = (await monitor.pins()).filter(
      (g) => g.status === 'active' && preview(g) > 0 && preview(g) <= 100
    )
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
  if (mode.value !== 'link' || !target.value) return undefined
  if (keyRef.value && !keys.value.some((k) => keyRef.value === 'local:' + k.id)) return undefined
  return {
    group_id: target.value.group_id,
    revision: target.value.revision,
    ...(keyRef.value ? { remote_key_ref: keyRef.value } : {})
  }
})
defineExpose({ change, linking: computed(() => mode.value === 'link') })
</script>
