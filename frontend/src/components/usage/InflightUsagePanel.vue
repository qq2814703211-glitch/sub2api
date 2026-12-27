<template>
  <section class="card min-w-0 p-4 text-sm text-gray-800 dark:text-gray-100">
    <button data-test="toggle-traffic" class="flex min-h-11 w-full items-center justify-between font-semibold"
      :aria-expanded="open" @click="open = !open">
      {{ t('usagePanel.traffic') }}<span aria-hidden="true">{{ open ? '−' : '+' }}</span>
    </button>
    <div v-if="open" class="mt-3 space-y-4">
      <div class="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <form class="flex min-w-0 gap-2" data-test="traffic-search-form" @submit.prevent="search">
          <input data-test="traffic-search" v-model="term" class="input min-w-0" :aria-label="t('usagePanel.searchKey')" :placeholder="t('usagePanel.searchKey')" />
          <button class="btn btn-secondary shrink-0">{{ t('usagePanel.search') }}</button>
        </form>
        <select v-model="keyId" class="input min-w-0" data-test="traffic-key" :aria-label="t('usage.apiKeyFilter')">
          <option :value="undefined">{{ t('usage.allApiKeys') }}</option>
          <option v-for="key in keys" :key="key.id" :value="key.id">
            {{ key.name }}{{ key.deleted ? ` (${t('usagePanel.deleted')})` : '' }}
          </option>
        </select>
        <select v-model="hours" class="input" :aria-label="t('usagePanel.window')">
          <option v-for="n in [1, 6, 24, 72, 168]" :key="n" :value="n">{{ t('usagePanel.hours', { n }) }}</option>
        </select>
        <form data-test="traffic-filter" class="flex min-w-0 gap-2" @submit.prevent="applyModel">
          <input v-model="draft" class="input min-w-0" type="search" data-test="traffic-model"
            :aria-label="t('usage.model')" :placeholder="t('usage.model')" />
          <button data-test="traffic-refresh" class="btn btn-secondary shrink-0" :disabled="pending">
            {{ t(draft.trim() === model ? 'common.refresh' : 'usagePanel.search') }}
          </button>
        </form>
      </div>
      <p v-if="keysFailed" role="alert">{{ t('usagePanel.keyFailed') }}</p>
      <div class="flex flex-wrap items-center gap-2">
        <button v-for="s in states" :key="s" class="btn" :class="s === bucket ? 'btn-primary' : 'btn-secondary'"
          :data-test="`traffic-${s}`" :aria-pressed="s === bucket" :disabled="s === 'errors' && !report?.errors?.visible"
          @click="bucket = s">
          <template v-if="s === 'errors' && report?.errors?.visible === false">{{ t('usagePanel.hiddenErrors') }}</template>
          <template v-else>{{ t(`usagePanel.${s}`) }} · {{ report?.summary?.[s] ?? t('usagePanel.unknown') }}{{ s === 'inflight' && report?.inflight?.truncated ? '+' : '' }}</template>
        </button>
      </div>
      <p v-if="failed" role="alert">{{ t('usagePanel.trafficFailed') }}</p>
      <p v-else-if="!report" role="status">{{ t('common.loading') }}</p>
      <template v-else>
        <template v-if="bucket === 'inflight'">
          <p v-if="report.inflight.truncated">{{ t('usagePanel.more', { limit: report.inflight.limit }) }}</p>
          <div v-for="r in report.inflight.items" :key="r.request_id" data-test="live-request" class="request-row">
            <div><strong>{{ r.model }}</strong> · {{ t(r.stream ? 'usage.stream' : 'usage.sync') }}<br />{{ r.api_key_name }}</div>
            <div>{{ t('usagePanel.started') }} · {{ formatDateTime(r.started_at) }}<br />{{ t('usagePanel.elapsed') }} · {{ r.elapsed_ms }} ms</div>
            <code class="select-all">{{ r.request_id }}</code>
          </div>
        </template>
        <template v-else-if="bucket === 'settled'">
          <div v-for="r in report.settled.items" :key="r.id" class="request-row" data-test="settled-request">
            <span>{{ formatDateTime(r.started_at) }}</span><span>{{ r.duration_ms }} ms · ${{ r.actual_cost.toFixed(8) }}</span>
            <code class="select-all">{{ r.request_id }}</code>
          </div>
        </template>
        <template v-else-if="report.errors.visible">
          <div v-for="r in report.errors.items" :key="r.id" class="request-row">
            <span>{{ formatDateTime(r.created_at) }}</span><span>{{ r.model }} · {{ r.status_code }}</span><span>{{ r.message }}</span>
          </div>
        </template>
        <p v-if="(bucket !== 'errors' || report.errors.visible) && report[bucket].items?.length === 0">{{ t('usagePanel.emptyBucket') }}</p>
        <div v-if="pages > 1" class="flex flex-wrap items-center justify-end gap-2">
          <button class="btn btn-secondary" :disabled="page <= 1" @click="page--">{{ t('pagination.previous') }}</button>
          {{ page }} / {{ pages }}
          <button class="btn btn-secondary" :disabled="page >= pages" @click="page++">{{ t('pagination.next') }}</button>
        </div>
      </template>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { usageAPI } from '@/api'
import type { TrafficKey, TrafficReport } from '@/api/usage'
import { formatDateTime } from '@/utils/format'

const { t } = useI18n()
const states = ['inflight', 'settled', 'errors'] as const
const bucket = ref<typeof states[number]>('inflight')
const hours = ref(24)
const open = ref(false)
const page = ref(1)
const keyId = ref<number>()
const term = ref('')
const draft = ref('')
const model = ref('')
function applyModel() {
  if (model.value === draft.value.trim()) void load()
  else model.value = draft.value.trim()
}
const keys = ref<TrafficKey[]>([])
const report = ref<TrafficReport>()
const pending = ref(false)
const failed = ref(false)
const keysFailed = ref(false)
const pages = computed(() => bucket.value === 'inflight' ? 1 : report.value?.[bucket.value].pages ?? 1)
let poll: ReturnType<typeof setTimeout> | undefined
let request: AbortController | undefined
let lookup: AbortController | undefined
function pause() {
  clearTimeout(poll)
  request?.abort()
  lookup?.abort()
  pending.value = false
}
async function search() {
  lookup?.abort()
  lookup = new AbortController()
  const { signal } = lookup
  keysFailed.value = false
  try {
    const { items } = await usageAPI.trafficKeys(term.value.trim(), signal)
    if (signal.aborted) return
    const current = keys.value.find(k => k.id === keyId.value)
    keys.value = current && !items.some(k => k.id === current.id) ? [current, ...items] : items
  } catch {
    if (!signal.aborted) keysFailed.value = true
  }
}
async function load() {
  if (!open.value || document.hidden) return
  clearTimeout(poll)
  request?.abort()
  request = new AbortController()
  const { signal } = request
  pending.value = true
  failed.value = false
  try {
    const result = await usageAPI.traffic({
      state: bucket.value === 'inflight' ? 'all' : bucket.value === 'errors' ? 'error' : 'settled',
      model: model.value || undefined, hours: hours.value, api_key_id: keyId.value, page: page.value, page_size: 10,
    }, signal)
    if (signal.aborted) return
    report.value = result
    if (bucket.value === 'errors' && !result.errors.visible) bucket.value = 'inflight'
    else if (page.value > pages.value) page.value = Math.max(1, pages.value)
  } catch {
    if (!signal.aborted) {
      failed.value = true
      report.value = undefined
    }
  } finally {
    if (!signal.aborted) {
      pending.value = false
      poll = setTimeout(load, failed.value ? 30000 : 10000)
    }
  }
}
function resume() {
  pause()
  if (!open.value || document.hidden) return
  void search()
  void load()
}
watch(open, () => { report.value = undefined; resume() })
watch([model, keyId, hours, bucket], () => { page.value = 1 }, { flush: 'sync' })
watch([model, keyId, hours, bucket, page], () => { report.value = undefined; void load() })
onMounted(() => document.addEventListener('visibilitychange', resume))
onUnmounted(() => {
  pause()
  document.removeEventListener('visibilitychange', resume)
})
</script>

<style scoped>
.request-row {
  @apply grid items-center gap-2 border-t border-gray-200 py-3 dark:border-dark-700 md:grid-cols-3;
  overflow-wrap: anywhere;
}
</style>