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
    <p v-if="loading" role="status">{{ t('common.loading') }}</p>
    <p v-else-if="error" role="alert">
      {{ error }}
      <button type="button" class="btn btn-secondary btn-sm" @click="load(section, page)">
        {{ label('retry') }}
      </button>
    </p>
    <template v-else-if="section">
      <p v-if="cached" role="status">{{ label('cached') }}</p>
      <p v-for="change in changes" :key="change.id" class="flex flex-wrap gap-2 tabular-nums">
        <time>{{ time(change.changed_at) }}</time
        ><b>{{ change.model_name }}</b>
        <span
          >{{ change.old_ratio ?? label('noData') }} →
          {{ change.new_ratio ?? label('noData') }}</span
        >
        <span v-if="change.new_completion_ratio != null"
          >{{ label('completion') }} {{ change.old_completion_ratio ?? label('noData') }} →
          {{ change.new_completion_ratio }}</span
        >
      </p>
      <div v-for="note in announcements" :key="note.id">
        <time>{{ time(note.published_at || note.first_seen_at) }}</time>
        <h4 class="font-semibold">{{ note.title }}</h4>
        <p class="whitespace-pre-wrap">{{ note.content }}</p>
      </div>
      <div v-for="item in subscriptions" :key="item.id">
        <h4 class="font-semibold">
          {{ item.group_name }} · {{ item.status }} · {{ label('expires') }}
          {{ time(item.expires_at) }}
        </h4>
        <p v-for="{ key, value } in windows(item)" :key="key" class="tabular-nums">
          {{ label(key) }} · USD {{ value.used_usd }} / {{ value.limit_usd }} ·
          {{ label('remaining') }} {{ value.remaining_usd }}
          <time v-if="value.resets_at"> · {{ label('resets') }} {{ time(value.resets_at) }}</time>
        </p>
      </div>
      <p v-if="!announcements.length && !changes.length && !subscriptions.length">
        {{ label('none') }}
      </p>
      <div v-if="pages > 1" class="flex items-center gap-3">
        <button type="button" :disabled="page <= 1" @click="load(section, page - 1)">
          {{ label('previous') }}
        </button>
        <span>{{ page }} / {{ pages }}</span>
        <button type="button" :disabled="page >= pages" @click="load(section, page + 1)">
          {{ label('next') }}
        </button>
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
import { onBeforeUnmount, ref } from 'vue'
import {
  monitor,
  type Announcement,
  type Detail,
  type RateChange,
  type Subscription
} from '@/api/admin/upstreamMonitor'
import { useMonitorText } from './presentation'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'

const { t, label, time, problem, refreshIssue } = useMonitorText()
const props = defineProps<{ detail: Detail }>()
const emit = defineEmits<{ changed: [] }>()
const status = ref('')
const confirmClear = ref(false)
const busy = ref(false)
const loading = ref(false)
const error = ref('')
const cached = ref(false)
const changes = ref<RateChange[]>([])
const announcements = ref<Announcement[]>([])
const subscriptions = ref<Subscription[]>([])
const page = ref(1)
const pages = ref(1)
type Section = 'changes' | 'news' | 'usage' | ''
const section = ref<Section>('')
let sequence = 0
let active = true
onBeforeUnmount(() => {
  active = false
  sequence++
})

async function probe() {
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
async function load(next: Section, number = 1) {
  const id = props.detail.ID
  const request = ++sequence
  section.value = next
  page.value = number
  pages.value = 1
  loading.value = true
  error.value = ''
  cached.value = false
  changes.value = []
  announcements.value = []
  subscriptions.value = []
  try {
    if (next === 'usage') {
      const data = await monitor.subscriptions(id)
      if (request === sequence) subscriptions.value = data.items ?? []
    } else if (next === 'changes') {
      const data = await monitor.changes(id, number)
      if (request !== sequence) return
      changes.value = data.items ?? []
      pages.value = data.pages
    } else {
      const data = await monitor.announcements(id, number)
      if (request !== sequence) return
      announcements.value = data.items ?? []
      pages.value = data.pages
      cached.value = data.upstream_state === 'unavailable'
    }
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
