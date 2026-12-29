<template>
  <section class="space-y-3 border-t border-gray-200 pt-3 dark:border-dark-700" :aria-label="label('connectionSettings')">
    <div class="flex flex-wrap items-center gap-2">
      <button
        type="button"
        class="btn btn-secondary btn-sm"
        data-test-login
        :disabled="busy"
        @click="probe"
      >
        {{ label('testLogin') }}
      </button>
      <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="confirmClear = true">
        {{ label('clearLogin') }}
      </button>
      <span v-if="status" role="status" class="text-gray-700 dark:text-gray-200">{{ status }}</span>
    </div>
    <div class="flex flex-wrap gap-2" role="group" :aria-label="label('channelActivity')">
      <button
        type="button"
        data-changes
        class="btn btn-secondary btn-sm"
        :aria-pressed="section === 'changes'"
        @click="load('changes')"
      >
        {{ label('rate_changed') }}
      </button>
      <button
        type="button"
        data-announcements
        class="btn btn-secondary btn-sm"
        :aria-pressed="section === 'news'"
        @click="load('news')"
      >
        {{ label('announcement') }}
      </button>
      <button
        v-if="detail.Type === 'sub2api' && detail.SubscriptionEnabled"
        type="button"
        class="btn btn-secondary btn-sm"
        :aria-pressed="section === 'usage'"
        @click="load('usage')"
      >
        {{ label('subscriptions') }}
      </button>
    </div>
    <template v-if="section">
      <p v-if="loading" role="status">{{ t('common.loading') }}</p>
      <div v-if="error" class="flex flex-wrap items-center gap-2">
        <p role="alert">{{ error }}</p>
        <button type="button" class="btn btn-secondary btn-sm" @click="load(section, requestedPage, requestedLive)">
          {{ label('retry') }}
        </button>
      </div>
      <div v-if="result" :aria-busy="loading">
        <p v-if="result.kind === 'news' && result.cached" role="status">{{ label('cached') }}</p>
        <p v-if="!result.items.length">
          {{ label(result.kind === 'changes' ? 'activityRatesEmpty' : result.kind === 'news' ? 'activityNewsEmpty' : 'none') }}
        </p>
        <RateChangeList v-else-if="result.kind === 'changes'" :changes="result.items" :channel-name="channelName" />
        <ul v-else-if="result.kind === 'news'" class="space-y-2">
          <li v-for="note in result.items" :key="note.id">
            <AnnouncementCard :note="note" :channel-name="channelName" heading="h4" />
          </li>
        </ul>
        <template v-else>
          <div v-for="item in result.items" :key="item.id">
            <h4 class="font-semibold">
              {{ item.group_name }} · {{ item.status }} · {{ label('expires') }}
              <time v-if="item.expires_at" :datetime="item.expires_at">{{ time(item.expires_at) }}</time>
              <span v-else>{{ label('noData') }}</span>
            </h4>
            <p v-for="{ key, value } in windows(item)" :key="key" class="tabular-nums">
              {{ label(key) }} · USD {{ value.used_usd }} / {{ value.limit_usd }} ·
              {{ label('remaining') }} {{ value.remaining_usd }}
              <span v-if="value.resets_at"> · {{ label('resets') }} <time :datetime="value.resets_at">{{ time(value.resets_at) }}</time></span>
            </p>
          </div>
        </template>
        <div v-if="result.pages > 1" class="flex flex-wrap items-center gap-3">
          <button type="button" class="btn btn-ghost btn-sm" data-channel-activity-previous :disabled="loading || result.page <= 1" @click="load(section, result.page - 1, false)">
            {{ label('previous') }}
          </button>
          <span aria-live="polite">{{ result.page }} / {{ result.pages }}</span>
          <button type="button" class="btn btn-ghost btn-sm" data-channel-activity-next :disabled="loading || result.page >= result.pages" @click="load(section, result.page + 1, false)">
            {{ label('next') }}
          </button>
        </div>
      </div>
    </template>
    <ConfirmDialog
      :show="confirmClear"
      :title="label('clearLogin')"
      :message="label('confirmLoginClear')"
      :confirm-text="label('clearLogin')"
      :loading="busy"
      @confirm="clear"
      @cancel="busy || (confirmClear = false)"
    />
  </section>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import {
  monitor,
  type Announcement,
  type Detail,
  type RateChange,
  type Subscription
} from '@/api/admin/upstreamMonitor'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import AnnouncementCard from './AnnouncementCard.vue'
import RateChangeList from './RateChangeList.vue'
import { hasGroupRateChange, useMonitorText } from './presentation'

const { t, label, time, problem, refreshIssue } = useMonitorText()
const props = defineProps<{ detail: Detail }>()
const emit = defineEmits<{ changed: [] }>()
const channelName = computed(() => props.detail.DisplayName || props.detail.Name)
const status = ref('')
const confirmClear = ref(false)
const busy = ref(false)
const loading = ref(false)
const error = ref('')
type Section = 'changes' | 'news' | 'usage'
type Result = { page: number; pages: number; total: number } & (
  | { kind: 'changes'; items: RateChange[] }
  | { kind: 'news'; items: Announcement[]; cached: boolean }
  | { kind: 'usage'; items: Subscription[] }
)
const section = ref<Section>()
const result = shallowRef<Result>()
const requestedPage = ref(1)
let requestedLive = true
let sequence = 0
let active = true
onBeforeUnmount(() => {
  active = false
  sequence++
})

async function probe() {
  if (busy.value) return
  busy.value = true
  status.value = ''
  try {
    const result = await monitor.login(props.detail.ID)
    status.value = result.ok ? label('loginOk') : refreshIssue(result.kind || '')
  } catch (e) {
    status.value = problem(e)
  } finally {
    busy.value = false
  }
}
async function clear() {
  if (busy.value) return
  busy.value = true
  status.value = ''
  try {
    await monitor.clearLogin(props.detail.ID)
    if (!active) return
    status.value = label('loginCleared')
    confirmClear.value = false
    emit('changed')
  } catch (e) {
    status.value = problem(e)
    confirmClear.value = false
  } finally {
    busy.value = false
  }
}
// Keep the upstream monitor's day/week/month order and omit absent limits.
function windows(item: Subscription) {
  return (['daily', 'weekly', 'monthly'] as const).flatMap((key) => {
    const value = item[key]
    return value && value.limit_usd > 0 ? [{ key, value }] : []
  })
}

watch(() => props.detail.SubscriptionEnabled, (enabled) => {
  if (!enabled && section.value === 'usage') {
    sequence++
    section.value = undefined
    result.value = undefined
    loading.value = false
    error.value = ''
  }
})

async function fetchActivity(kind: Section, page: number, live?: boolean): Promise<Result> {
  const id = props.detail.ID
  if (kind === 'usage') {
    const data = await monitor.subscriptions(id)
    const items = data.items ?? []
    return { kind, items, page: 1, pages: 1, total: items.length }
  }
  if (kind === 'changes') {
    const data = await monitor.changes(id, page)
    return { ...data, kind, items: (data.items ?? []).filter(hasGroupRateChange) }
  }
  const data = await monitor.announcements(id, page, live)
  const cached = data.upstream_state === 'unavailable' || (
    !data.upstream_state && result.value?.kind === 'news' && result.value.cached
  )
  return { ...data, kind, items: data.items ?? [], cached }
}

async function load(next: Section, page = 1, live = page === 1) {
  if (loading.value && section.value === next && requestedPage.value === page) return
  const request = ++sequence
  if (section.value !== next) result.value = undefined
  section.value = next
  requestedPage.value = page
  requestedLive = live
  loading.value = true
  error.value = ''
  try {
    const data = await fetchActivity(next, page, live)
    if (request !== sequence) return
    if (data.total !== 0 && page > Math.max(1, data.pages)) return load(next, 1, false)
    result.value = { ...data, page: data.total === 0 ? 1 : data.page }
  } catch (e) {
    if (request === sequence) error.value = problem(e)
  } finally {
    if (request === sequence) loading.value = false
  }
}
</script>
<style scoped>
button[aria-pressed='true'] {
  @apply border-primary-600 text-primary-700 dark:text-primary-300;
}
</style>
