<template>
  <AppLayout>
    <div class="min-w-0 space-y-6">
      <BalanceOverview
        :version="version"
        :manual-version="manualVersion"
        :structure-version="structureVersion"
        :day="profitDay"
        :requested-day="chosenProfitDay"
        :today="siteToday"
        :channels="items"
        :day-report="dayReport"
        :day-loading="dayLoading"
        :day-error="profitError"
        @calendar="updateCalendar"
        @interval="scheduleReads"
        @interval-saved="onIntervalSaved"
        @history-snapshot="onHistorySnapshot"
        @select="selectProfitDay"
      >
        <template #profit>
          <section data-profit-overview class="min-w-0 border-t border-gray-200 px-4 py-4 dark:border-dark-700 sm:px-5" aria-labelledby="upmon-profit-title" :aria-busy="profitLoading">
            <header class="mb-3 flex flex-wrap items-end justify-between gap-x-6 gap-y-3">
              <div>
                <h3 id="upmon-profit-title" class="text-sm font-semibold text-gray-900 dark:text-gray-100">{{ label('profit.title') }}</h3>
                <p v-if="daySummary?.timezone" class="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-xs text-gray-600 dark:text-gray-300">
                  <span>{{ label('timezone') }} {{ daySummary.timezone }}</span>
                  <span v-if="daySummary.snapshot_at">
                    {{ label('profit.updatedAt') }}
                    <time :datetime="daySummary.snapshot_at">{{ time(daySummary.snapshot_at, daySummary.timezone) }}</time>
                  </span>
                </p>
              </div>
              <ProfitDayInput :day="profitDay" :today="siteToday" @change="selectProfitDay" />
            </header>
            <ProfitMetrics overview :metric="daySummary?.total" :loading="dayLoading && !daySummary" :error="profitError" />
            <p v-if="daySummary?.total.partial" class="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-gray-600 dark:text-gray-300">
              <span>{{ label('profit.coverage', { observed: daySummary.observed_channels, total: daySummary.total_channels }) }}</span>
              <span v-if="daySummary.key_only_channels > 0" data-profit-key-coverage>
                {{ label('profit.keyOnlyCoverage', { count: daySummary.key_only_channels }) }}
              </span>
              <span class="tabular-nums [overflow-wrap:anywhere]">
                {{ label('profit.unattributed', { amount: amount(daySummary.unattributed_spend, daySummary.currency) }) }}
              </span>
            </p>
            <p v-if="dayLoading && !daySummary" role="status" class="mt-2 text-xs text-gray-600 dark:text-gray-300">{{ label('profit.loading') }}</p>
            <div v-if="profitError" class="mt-2 flex flex-wrap items-center gap-2 text-xs text-red-700 dark:text-red-300">
              <p role="alert">{{ label(dayReport ? 'profit.refreshFailed' : 'profit.failed') }}</p>
              <button type="button" class="btn btn-secondary btn-sm min-h-11 sm:min-h-8" @click="loadProfit(true, true)">{{ label('retry') }}</button>
            </div>
          </section>
        </template>
      </BalanceOverview>
      <MonitorActivity :version="version" />
      <section aria-labelledby="upmon-channels-title" class="min-w-0 space-y-4">
        <header class="flex flex-wrap items-center justify-between gap-3">
          <h2 id="upmon-channels-title" ref="channelHeading" tabindex="-1" class="scroll-mt-20 text-lg font-semibold text-gray-900 dark:text-white">
            {{ label('channels') }}
          </h2>
          <div class="flex flex-wrap gap-2" :aria-busy="busy">
            <button type="button" class="btn btn-secondary" :disabled="busy || loading" @click="refresh()">
              <Icon name="refresh" size="sm" class="mr-1.5" aria-hidden="true" />
              {{ label(busy && refreshingAll ? 'refreshing' : 'allRefresh') }}
            </button>
            <button type="button" class="btn btn-primary" :disabled="busy" @click="openForm()">
              <Icon name="plus" size="sm" class="mr-1.5" aria-hidden="true" />
              {{ label('add') }}
            </button>
          </div>
        </header>
        <div class="flex flex-wrap items-end gap-2 sm:gap-3">
          <label class="relative w-full min-w-0 sm:w-64">
            <span class="sr-only">{{ label('search') }}</span>
            <Icon name="search" size="sm" class="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-gray-500 dark:text-gray-400" aria-hidden="true" />
            <input v-model.trim="search" class="input pl-9" type="search" :placeholder="label('search')" />
          </label>
          <label class="min-w-0 flex-1 basis-[9rem] sm:flex-none">
            <span class="sr-only">{{ label('monitorStatus') }}</span>
            <select v-model="status" class="input w-full sm:w-auto">
              <option v-for="option in statusOptions" :key="option.value" :value="option.value">{{ label(option.label) }}</option>
            </select>
          </label>
          <label class="min-w-0 flex-1 basis-[9rem] sm:flex-none">
            <span class="sr-only">{{ label('syncFailureType') }}</span>
            <select v-model="failureKind" class="input w-full sm:w-auto">
              <option value="">{{ label('syncFailureType') }}</option>
              <option v-for="kind in refreshFailureKinds" :key="kind" :value="kind">{{ label('syncFailureKinds.' + kind) }}</option>
            </select>
          </label>
          <label class="min-w-0 flex-1 basis-[9rem] sm:flex-none">
            <span class="sr-only">{{ label('sort') }}</span>
            <select v-model="sort" class="input w-full sm:w-auto">
              <option v-for="key in ['default', 'name', 'balanceSort', 'spendSort']" :key="key" :value="key">{{ label(key) }}</option>
            </select>
          </label>
        </div>
        <div v-if="operationError || listError" role="alert" class="flex flex-wrap items-center gap-2 rounded-md bg-red-50 p-3 text-sm text-red-700 dark:bg-red-900/25 dark:text-red-300">
          <span>{{ label('operationErrorAt', { issue: operationError || listError, time: time(operationError ? operationFailedAt : listFailedAt) }) }}</span>
          <button type="button" class="btn btn-secondary btn-sm" @click="reload()">{{ label('reload') }}</button>
        </div>
        <p v-if="savedNotice" role="status" class="text-sm text-gray-700 dark:text-gray-200">{{ label('savedChannel') }}</p>
        <section v-if="messages.length" role="status" class="rounded-md bg-gray-50 p-3 text-sm dark:bg-dark-800">
          <h3 class="mb-1 font-semibold text-gray-900 dark:text-white">{{ label('refreshResults') }}</h3>
          <ul class="max-h-44 space-y-1 overflow-y-auto break-words text-gray-700 dark:text-gray-200">
            <li v-for="msg in messages" :key="msg">{{ msg }}</li>
          </ul>
        </section>
        <p v-if="loading && !items.length" role="status" class="sr-only">{{ t('common.loading') }}</p>
        <div v-if="!isDesktopViewport && visible.length" class="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs font-medium text-gray-600 dark:text-gray-300">
          <div v-for="column in profitNotes" :key="column.key" class="inline-flex items-center">
            <span>{{ column.title }}</span>
            <HelpTooltip trigger="auto" :label="column.helpLabel" width-class="w-64 max-w-[calc(100vw-1rem)]">
              <p class="mb-1.5">{{ column.basis }}</p>
              <p>{{ label('profit.estimateNote') }}</p>
            </HelpTooltip>
          </div>
        </div>
        <div
          class="channel-table card min-w-0 md:overflow-hidden"
          :class="{ 'channel-table-windowed': visible.length > channelVirtualThreshold }"
        >
          <DataTable
            ref="channelTable"
            :virtualize-threshold="channelVirtualThreshold"
            :estimate-row-height="240"
            :columns="columns"
            :data="visible"
            :loading="loading && !items.length"
            :sticky-first-column="false"
            :sticky-actions-column="false"
            :expandable-actions="false"
            row-key="id"
          >
            <template v-for="column in profitNotes" :key="column.key" #[`header-${column.key}`]>
              <span>{{ column.title }}</span>
              <HelpTooltip trigger="auto" :label="column.helpLabel" width-class="w-64 max-w-[calc(100vw-1rem)]">
                <p class="mb-1.5">{{ column.basis }}</p>
                <p>{{ label('profit.estimateNote') }}</p>
              </HelpTooltip>
            </template>
            <template #cell-name="{ row }">
              <div :data-channel-id="row.id" class="whitespace-normal [overflow-wrap:anywhere] md:max-w-[14rem]">
                <button
                  type="button"
                  aria-haspopup="dialog"
                  data-channel-details
                  class="inline-flex min-h-11 items-center gap-1 font-semibold text-primary-700 hover:underline focus-visible:outline-primary-600 dark:text-primary-300 md:min-h-0 md:py-1"
                  @click="openDetails(row)"
                >
                  {{ row.display_name || row.name }}
                  <Icon name="chevronRight" size="xs" class="shrink-0" aria-hidden="true" />
                </button>
                <p v-if="row.site_url" class="text-xs text-gray-600 dark:text-gray-300">{{ row.site_url }}</p>
              </div>
            </template>
            <template #cell-groups="{ row }">
              <ChannelGroups
                :groups="row.groups"
                :channel-name="row.display_name || row.name"
                :profit="dayReport?.groups"
                :profit-loading="dayLoading"
                :profit-error="profitError"
                @manage="openDetails(row, 'groups')"
              />
            </template>
            <template #cell-balance="{ row }">
              <span class="font-semibold tabular-nums text-gray-900 dark:text-gray-100">{{ money(row.balance) }}</span>
              <time v-if="row.balance_observed_at" :datetime="row.balance_observed_at" :aria-label="label('balanceObservedAt') + ' ' + time(row.balance_observed_at)" class="block text-xs tabular-nums text-gray-600 dark:text-gray-300">
                {{ time(row.balance_observed_at) }}
              </time>
              <p class="mt-2 text-xs tabular-nums text-gray-600 dark:text-gray-300">
                <span class="block">{{ label('today') }}</span>
                <MonitorAmount :value="row.today_spent.value" :currency="row.today_spent.currency" :estimated="row.today_spent.estimated" />
              </p>
            </template>
            <template #cell-profit="{ row }">
              <ProfitMetrics
                :data-channel-profit="row.id"
                :metric="dayReport?.channels[row.id]"
                :loading="dayLoading"
                :error="profitError"
              />
            </template>
            <template #cell-refresh_status="{ row }">
              <div class="whitespace-normal md:max-w-[15rem]">
                <span class="font-medium" :class="checkTone[checkStatus(row)]">
                  {{ label(statusKeys[checkStatus(row)]) }}
                </span>
                <time v-if="row.last_checked_at" :datetime="row.last_checked_at" class="block text-xs tabular-nums text-gray-600 dark:text-gray-300">
                  {{ time(row.last_checked_at) }}
                </time>
                <p v-if="row.last_error" class="mt-1 text-xs text-gray-700 dark:text-gray-200">
                  {{ refreshIssue(row.last_error) }}
                </p>
              </div>
            </template>
            <template #cell-next_refresh_at="{ row }">
              <span v-if="!row.monitor_enabled" class="text-gray-600 dark:text-gray-300">{{ label('paused') }}</span>
              <span v-else-if="row.auto_refresh_paused" class="text-amber-800 dark:text-amber-300">{{ label('autoRefreshPaused') }}</span>
              <template v-else>
                <time v-if="row.next_refresh_at" :datetime="row.next_refresh_at" class="block tabular-nums">
                  {{ time(row.next_refresh_at) }}
                </time>
                <span v-else class="text-gray-600 dark:text-gray-300">{{ label('noData') }}</span>
                <span v-if="row.refresh_interval_seconds" class="block text-xs text-gray-600 dark:text-gray-300">
                  {{ interval(row.refresh_interval_seconds) }}
                </span>
              </template>
            </template>
            <template #cell-actions="{ row }">
              <div class="flex flex-wrap items-center gap-2">
                <button type="button" class="btn btn-secondary btn-sm min-h-11 md:min-h-0" :disabled="busy || loading || !row.monitor_enabled" :title="!row.monitor_enabled ? label('paused') : undefined" @click="refresh(row.id)">
                  {{ label(busy && refreshingId === row.id ? 'refreshing' : 'refresh') }}
                </button>
                <button type="button" data-edit class="btn btn-ghost btn-sm min-h-11 md:min-h-0" :disabled="busy" @click="openForm(row.id)">
                  {{ t('common.edit') }}
                </button>
              </div>
            </template>
            <template #empty>
              <p class="text-sm text-gray-600 dark:text-gray-300">
                {{ label(listError ? 'listFailed' : hasFilters || items.length ? 'notFound' : 'empty') }}
              </p>
            </template>
          </DataTable>
        </div>
        <Pagination
          v-if="total > pageSize"
          :page="page"
          :total="total"
          :page-size="pageSize"
          :show-page-size-selector="false"
          @update:page="changePage"
        />
      </section>
      <ChannelDetails
        :item="selected"
        :initial-section="initialDetailSection"
        :version="detailVersion"
        :read-version="version"
        :busy="busy"
        :profit="fullReport"
        :site-timezone="siteTimezone"
        :profit-day="profitDay"
        :today="siteToday"
        :profit-loading="profitLoading"
        :profit-error="profitError"
        :action-error="operationError && label('operationErrorAt', { issue: operationError, time: time(operationFailedAt) })"
        @close="selected = undefined"
        @edit="openForm($event)"
        @toggle="toggle"
        @remove="removing = $event"
        @groups-changed="list"
        @profit-day-change="selectProfitDay"
      />
      <ChannelForm :show="editing" :id="editId" @close="editing = false" @saved="onSaved" />
      <ConfirmDialog
        danger
        :show="!!removing"
        :title="t('common.delete')"
        :message="label('remove', { name: removing?.display_name || removing?.name || '' })"
        :confirm-text="t('common.delete')"
        :loading="busy"
        @cancel="busy || (removing = undefined)"
        @confirm="remove"
      />
    </div>
  </AppLayout>
</template>
<script setup lang="ts">
import { computed, ref, shallowReactive, shallowRef, onMounted, onBeforeUnmount, watch } from 'vue'
import { useMediaQuery } from '@vueuse/core'
import { useAppStore } from '@/stores/app'
import { getConfiguredTableDefaultPageSize } from '@/utils/tablePreferences'
import Pagination from '@/components/common/Pagination.vue'
import DataTable from '@/components/common/DataTable.vue'
import HelpTooltip from '@/components/common/HelpTooltip.vue'
import AppLayout from '@/components/layout/AppLayout.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import Icon from '@/components/icons/Icon.vue'
import BalanceOverview from '@/components/admin/upstreamMonitor/BalanceOverview.vue'
import MonitorActivity from '@/components/admin/upstreamMonitor/MonitorActivity.vue'
import MonitorAmount from '@/components/admin/upstreamMonitor/MonitorAmount.vue'
import ChannelDetails from '@/components/admin/upstreamMonitor/ChannelDetails.vue'
import ChannelForm from '@/components/admin/upstreamMonitor/ChannelForm.vue'
import ChannelGroups from '@/components/admin/upstreamMonitor/ChannelGroups.vue'
import ProfitDayInput from '@/components/admin/upstreamMonitor/ProfitDayInput.vue'
import ProfitMetrics from '@/components/admin/upstreamMonitor/ProfitMetrics.vue'
import { compareSnapshotTimes, createDayCache, defaultRefreshSeconds, nextBusinessDay } from '@/components/admin/upstreamMonitor/monitorReads'
import { channelFailureKinds, checkStatus, refreshFailureKinds, statusKeys, useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
import { monitor, type BillingDayOverview, type BillingSeriesPoint, type DailyProfit, type ProfitOverview, type Summary } from '@/api/admin/upstreamMonitor'

const { label, t, amount, money, problem, time, interval, refreshIssue } = useMonitorText()
const statusOptions = [
  { value: 'all', label: 'all' },
  { value: 'enabled', label: 'enabled' },
  { value: 'paused', label: 'paused' },
  { value: 'failed', label: 'syncFailureStatus' }
]
const checkTone = {
  disabled: 'text-gray-600 dark:text-gray-300',
  pending: 'text-gray-600 dark:text-gray-300',
  success: 'text-gray-900 dark:text-gray-100',
  partial: 'text-amber-800 dark:text-amber-300',
  failed: 'text-red-700 dark:text-red-300'
}
const columns = computed(() => [
  { key: 'name', label: label('channel'), class: 'channel-name' },
  { key: 'groups', label: label('groupRates'), class: 'channel-groups' },
  { key: 'balance', label: label('current'), class: 'channel-balance' },
  { key: 'profit', label: label('profit.daily'), class: 'channel-profit' },
  { key: 'refresh_status', label: label('checked'), class: 'channel-status' },
  { key: 'next_refresh_at', label: label('nextRefresh'), class: 'channel-next-check' },
  { key: 'actions', label: label('actions'), class: 'channel-actions' }
])
const isDesktopViewport = useMediaQuery('(min-width: 768px)')
const profitNotes = computed(() => [
  { key: 'groups', title: label('groupRates'), basis: label('profit.groupBasis') },
  { key: 'profit', title: label('profit.daily'), basis: label('profit.channelBasis') }
].map(column => ({ ...column, helpLabel: label('profit.columnHelp', { column: column.title }) })))
const items = ref<Summary[]>([])
const selected = ref<Summary>()
const initialDetailSection = ref<'diagnostics' | 'groups'>('diagnostics')
const removing = ref<Summary>()
const editing = ref(false)
const editId = ref<number>()
const messages = ref<string[]>([])
const savedNotice = ref(false)
const listError = ref('')
const operationError = ref('')
const listFailedAt = ref('')
const operationFailedAt = ref('')
const loading = ref(false)
const busy = ref(false)
const refreshingAll = ref(false)
const refreshingId = ref<number>()
const version = ref(0)
const manualVersion = ref(0)
const structureVersion = ref(0)
const detailVersion = ref(0)
const profit = shallowRef<DailyProfit | null>(null)
const siteToday = ref('')
const siteTimezone = ref('')
const chosenProfitDay = ref('') // Empty follows the site's current business day.
const profitLoading = ref(true)
const profitError = ref(false)
const profitDay = computed(() => chosenProfitDay.value || siteToday.value)
type DaySummary = BillingSeriesPoint & Pick<ProfitOverview, 'timezone' | 'as_of' | 'currency'>
const historySnapshots = shallowReactive(new Map<string, DaySummary>())
const historyOverviews = shallowReactive(new Map<string, ProfitOverview & { manualVersion: number }>())
const fullReport = computed(() => profit.value?.day === profitDay.value && !isOlderThanHistory(profit.value) ? profit.value : null)
const dayReport = computed(() => fullReport.value ?? historyOverviews.get(profitDay.value) ?? null)
const daySummary = computed(() => dayReport.value ?? historySnapshots.get(profitDay.value))
const dayLoading = computed(() => profitLoading.value && !dayReport.value)
const search = ref('')
const status = ref('all')
const failureKind = ref('')
const hasFilters = computed(() => !!search.value || status.value !== 'all' || !!failureKind.value)
const sort = ref('default')
const appStore = useAppStore()
const channelHeading = ref<HTMLElement>()
const channelTable = ref<InstanceType<typeof DataTable>>()
const channelVirtualThreshold = 100
const page = ref(1)
const pageSize = ref(getConfiguredTableDefaultPageSize())
const total = ref(0)
// When the list fits on one page, filters can apply without a round trip.
const serverFiltered = ref(false)
const visible = computed(() => {
  if (serverFiltered.value) return items.value
  const q = search.value.toLowerCase()
  const showing = items.value.filter((item) => {
    if (status.value === 'enabled' && !item.monitor_enabled) return false
    if (status.value === 'paused' && item.monitor_enabled) return false
    if (q && ![item.name, item.display_name, item.site_url, item.type].some((value) => value?.toLowerCase().includes(q))) return false
    const kinds = channelFailureKinds(item)
    return (status.value !== 'failed' || kinds.length > 0) && (!failureKind.value || kinds.includes(failureKind.value))
  })
  if (sort.value === 'name') showing.sort((a, b) => a.name.localeCompare(b.name))
  if (sort.value === 'balanceSort' || sort.value === 'spendSort') {
    const key = sort.value === 'balanceSort' ? 'balance' : 'today_spent'
    showing.sort((a, b) => {
      const x = a[key]
      const y = b[key]
      if (x.value == null) return y.value == null ? 0 : 1
      if (y.value == null) return -1
      return x.currency.localeCompare(y.currency) || Number(y.value) - Number(x.value)
    })
  }
  return showing
})
let seq = 0
const profitCache = createDayCache<DailyProfit>()
let profitRead = 0
let readTimer: number | undefined
let readInterval = defaultRefreshSeconds * 1000
let nextReadAt = 0
let rolloverAt = Infinity
let profitExpiresAt = Infinity
let calendarAsOf = ''
let intervalRevision = 0
function changePage(next: number) {
  page.value = next
  channelHeading.value?.focus({ preventScroll: true })
  channelHeading.value?.scrollIntoView?.({ block: 'start', behavior: 'instant' })
}
watch([page, search, status, failureKind, sort], () => {
  const wrapper = channelTable.value?.tableWrapperEl
  if (wrapper) wrapper.scrollTop = 0
})
watch([search, status, failureKind, sort], () => {
  if (!serverFiltered.value) return
  if (page.value !== 1) page.value = 1
  else void list()
})
watch(page, () => void list())
watch(() => appStore.cachedPublicSettings?.table_default_page_size, () => {
  if (getConfiguredTableDefaultPageSize() !== pageSize.value) void list()
})
onMounted(() => {
  resetReadTimer()
  void list()
  void loadProfit()
  document.addEventListener('visibilitychange', readIfDue)
})
onBeforeUnmount(() => {
  seq++
  profitRead++
  profitCache.clear()
  window.clearTimeout(readTimer)
  document.removeEventListener('visibilitychange', readIfDue)
})
function queueRead() {
  window.clearTimeout(readTimer)
  if (nextReadAt && !document.hidden) {
    const deadline = Math.min(nextReadAt, rolloverAt, profitExpiresAt)
    readTimer = window.setTimeout(readIfDue, Math.max(1, Math.min(2_147_483_647, deadline - Date.now())))
  }
}
function readIfDue() {
  window.clearTimeout(readTimer)
  if (!nextReadAt || document.hidden || busy.value || loading.value || editing.value || removing.value) return
  const now = Date.now()
  if (now >= Math.min(nextReadAt, rolloverAt, profitExpiresAt)) {
    const rollover = now >= rolloverAt
    if (rollover) {
      rolloverAt = Infinity
      if (!chosenProfitDay.value) profit.value = null
    }
    invalidateActiveProfit(rollover)
    resetReadTimer()
    version.value++
    void list()
    void loadProfit(true, true)
    return
  }
  queueRead()
}
function resetReadTimer() {
  nextReadAt = Date.now() + readInterval
  queueRead()
}
function scheduleReads(seconds: number, restart = false) {
  const interval = seconds * 1000
  if ((!restart && interval === readInterval) || !Number.isFinite(interval) || interval <= 0) return
  readInterval = interval
  resetReadTimer()
}
function onIntervalSaved(seconds: number) {
  intervalRevision++
  profitCache.invalidate('', false)
  profitExpiresAt = Infinity
  scheduleReads(seconds, true)
  void list()
}
function updateCalendar(today: string, timezone: string, asOf: string) {
  if (today < siteToday.value) return
  if (today !== siteToday.value) {
    if (siteToday.value) profitCache.invalidate(siteToday.value)
    siteToday.value = today
  }
  if (compareSnapshotTimes(asOf, calendarAsOf) <= 0) return
  calendarAsOf = asOf
  siteTimezone.value = timezone
  const untilRollover = nextBusinessDay(today, timezone, asOf)
  rolloverAt = untilRollover === undefined ? Infinity : Date.now() + untilRollover
  queueRead()
}
function invalidateActiveProfit(rollover: boolean) {
  profitExpiresAt = Infinity
  profitCache.invalidate('', rollover)
  if (chosenProfitDay.value) profitCache.invalidate(chosenProfitDay.value, false)
}
function rememberDay<T extends DaySummary>(cache: Map<string, T>, data: T, limit: number) {
  cache.delete(data.day)
  cache.set(data.day, data)
  if (cache.size <= limit) return
  for (const day of cache.keys()) {
    if (day !== profitDay.value) {
      cache.delete(day)
      return
    }
  }
}
function onHistorySnapshot(point: BillingSeriesPoint, timezone: string, asOf: string, overview?: BillingDayOverview) {
  const day = point.day
  const previous = historySnapshots.get(day)
  const order = previous ? compareSnapshotTimes(point.snapshot_at || asOf, previous.snapshot_at || previous.as_of) : 1
  if (order < 0) return
  const summary = { ...point, timezone, as_of: asOf, currency: 'USD' }
  // Keep the chart's small summaries for two years, and at most eight weeks of channel/group detail.
  rememberDay(historySnapshots, summary, 2 * 366)
  if (overview) rememberDay(historyOverviews, { ...summary, ...overview, manualVersion: manualVersion.value }, 8 * 7)
  else if (order > 0) historyOverviews.delete(day)
  const requested = day === siteToday.value ? '' : day
  const cached = profitCache.get(requested)
  if (cached?.day !== day || !isOlderThanHistory(cached)) return
  profitCache.invalidate(requested, false)
  if (chosenProfitDay.value === requested) void loadProfit()
}
function isOlderThanHistory(report: DailyProfit) {
  const timestamp = historySnapshots.get(report.day)?.snapshot_at
  return !!timestamp && !!report.snapshot_at && compareSnapshotTimes(report.snapshot_at, timestamp) < 0
}
watch([busy, loading, editing, removing], readIfDue)
function selectProfitDay(day: string) {
  const requested = day === siteToday.value ? '' : day
  if (requested === chosenProfitDay.value && !profitError.value) return
  chosenProfitDay.value = requested
  // A hidden or busy tab can reach a scheduled read just before a date change.
  if (Date.now() >= Math.min(rolloverAt, nextReadAt, profitExpiresAt)) {
    const previousVersion = version.value
    readIfDue()
    if (version.value !== previousVersion) return
  }
  void loadProfit()
}
async function loadProfit(retryStale = true, refresh = false) {
  const requested = chosenProfitDay.value
  const read = ++profitRead
  const cached = profitCache.get(requested)
  profitError.value = false
  if (cached && !isOlderThanHistory(cached) &&
      (requested || (cached.day === siteToday.value && Date.now() < Math.min(nextReadAt, rolloverAt, profitExpiresAt)))) {
    profit.value = cached
    profitLoading.value = false
    return
  }
  // A chart click needs only the prefetched metrics. The drawer also needs binding and key data.
  const overview = historyOverviews.get(profitDay.value)
  if (!refresh && !selected.value && overview?.manualVersion === manualVersion.value) {
    profit.value = null
    profitLoading.value = false
    return
  }
  profitLoading.value = true
  try {
    const data = await profitCache.read(requested, async signal => {
      const startedAt = Date.now()
      const revision = intervalRevision
      const report = await monitor.dailyProfit(requested, signal)
      if (!signal.aborted) {
        updateCalendar(report.today, report.timezone, report.as_of)
        if (!requested && report.day === siteToday.value && revision === intervalRevision && !isOlderThanHistory(report)) {
          const untilExpiry = Date.parse(report.expires_at ?? '') - Date.parse(report.as_of)
          profitExpiresAt = untilExpiry > 0 ? Math.max(Date.now() + 1, startedAt + untilExpiry) : Infinity
          queueRead()
        }
      }
      return report
    })
    if (!data || read !== profitRead) return
    if (data.day === (requested || siteToday.value) && !isOlderThanHistory(data)) {
      profit.value = data
      // Keep newer drawer/refresh data when the full report leaves its smaller cache.
      if (historyOverviews.has(data.day)) {
        const { bindings: _bindings, keys: _keys, today: _today, groups, channels, ...summary } = data
        onHistorySnapshot(summary, data.timezone, data.as_of, { groups, channels })
      }
    } else {
      profitCache.invalidate(requested)
      if (retryStale) void loadProfit(false, refresh)
      else profitError.value = true
    }
  } catch {
    if (read === profitRead) profitError.value = true
  } finally {
    if (read === profitRead) profitLoading.value = false
  }
}
async function list() {
  const n = ++seq
  loading.value = true
  listError.value = ''
  try {
    // Static deployments load the site preferences asynchronously on first navigation.
    if (!appStore.publicSettingsLoaded) {
      await appStore.fetchPublicSettings()
      if (n !== seq) return
    }
    const size = getConfiguredTableDefaultPageSize()
    if (size !== pageSize.value) {
      pageSize.value = size
      serverFiltered.value = false
      if (page.value !== 1) {
        page.value = 1
        return
      }
    }
    const remote = serverFiltered.value
    const data = await monitor.channelPage(
      page.value, pageSize.value,
      remote ? search.value : '', remote ? status.value : 'all', remote ? sort.value : 'default',
      remote ? failureKind.value : ''
    )
    if (n !== seq) return
    total.value = data.total ?? data.items.length
    if (page.value > data.pages && page.value > 1) {
      page.value = Math.max(1, data.pages)
      return
    }
    if (!remote && total.value > pageSize.value) {
      serverFiltered.value = true
      if (hasFilters.value || sort.value !== 'default') {
        await list()
        return
      }
    }
    items.value = data.items
    const match = data.items.find((item) => item.id === selected.value?.id)
    if (match) selected.value = match
  } catch (e) {
    if (n === seq) {
      listError.value = problem(e)
      listFailedAt.value = new Date().toISOString()
    }
  } finally {
    if (n === seq) loading.value = false
  }
}
function onSaved(refreshId?: number) {
  editing.value = false
  if (refreshId == null) void reload(true)
  else void refresh(refreshId, true)
  savedNotice.value = true
}
function reload(structureChanged = false) {
  messages.value = []
  savedNotice.value = false
  operationError.value = ''
  return reloadMonitorData(structureChanged)
}
function reloadMonitorData(structureChanged = false) {
  profitCache.clear()
  profitExpiresAt = Infinity
  resetReadTimer()
  version.value++
  manualVersion.value++
  if (structureChanged) {
    structureVersion.value++
    historySnapshots.clear()
    historyOverviews.clear()
  }
  detailVersion.value++
  void loadProfit(true, true)
  return list()
}
async function perform(work: () => Promise<unknown>, structureChanged = false) {
  if (busy.value) return
  busy.value = true
  messages.value = []
  savedNotice.value = false
  operationError.value = ''
  try {
    await work()
    await reloadMonitorData(structureChanged)
  } catch (e) {
    operationError.value = problem(e)
    operationFailedAt.value = new Date().toISOString()
  } finally {
    busy.value = false
    refreshingAll.value = false
    refreshingId.value = undefined
  }
}
function refresh(id?: number, afterSave = false) {
  return perform(async () => {
    refreshingAll.value = id == null
    refreshingId.value = id
    let results
    try {
      results = await monitor.refresh(id)
    } catch (e) {
      if (afterSave) await reloadMonitorData(true)
      const status = (e as { status?: number })?.status
      throw { message: label('refreshRequestFailed', { issue: problem({ status }) }) }
    }
    const receivedAt = new Date().toISOString()
    messages.value = results.map((result) => {
      const channel = items.value.find((item) => item.id === result.channel_id)
      const name = channel?.display_name || channel?.name || label('channelNumber', { id: result.channel_id })
      const state = result.persist_error
        ? label('persistFailed')
        : result.merged
          ? label('refreshPending')
          : result.canceled
            ? label('refreshCanceled')
            : result.last_error
              ? refreshIssue(result.last_error)
              : result.applied
                ? label('refreshed')
                : label('refreshFailed')
      const at = result.applied && !result.canceled && !result.persist_error && !result.merged
        ? result.last_checked_at || receivedAt
        : receivedAt
      return label('channelRefreshResult', { name, state, time: time(at) })
    })
    if (!results.length) messages.value = [label('noRefreshTargets')]
  }, afterSave)
}
function openForm(id?: number) {
  savedNotice.value = false
  operationError.value = ''
  editId.value = id
  editing.value = true
}
function openDetails(item: Summary, initialSection: 'diagnostics' | 'groups' = 'diagnostics') {
  initialDetailSection.value = initialSection
  selected.value = item
  if (!fullReport.value) void loadProfit()
}
function toggle(item: Summary) {
  return perform(() => monitor.patch(item.id, item.revision, { monitor_enabled: !item.monitor_enabled }), true)
}
function remove() {
  const id = removing.value?.id
  if (!id) return
  return perform(async () => {
    try {
      await monitor.remove(id)
      if (selected.value?.id === id) selected.value = undefined
    } finally {
      removing.value = undefined
    }
  }, true)
}
</script>
<style scoped>
@media (min-width: 768px) {
  /* The virtualizer measures this scroll container. Short tables flow with the page. */
  .channel-table-windowed :deep(.table-wrapper) {
    max-height: max(20rem, calc(100dvh - 16rem));
  }

  .channel-table :deep(table) {
    min-width: 100%;
    table-layout: fixed;
  }

  .channel-table :deep(:is(th, td)) {
    white-space: normal;
    overflow-wrap: anywhere;
  }

  .channel-table :deep(td) { vertical-align: top; }
  .channel-table :deep(th.channel-name) { width: 12%; }
  .channel-table :deep(th.channel-groups) { width: 24%; }
  .channel-table :deep(th.channel-balance) { width: 10%; }
  .channel-table :deep(th.channel-profit) { width: 20%; }
  .channel-table :deep(th.channel-status) { width: 13%; }
  .channel-table :deep(th.channel-next-check) { width: 11%; }
  .channel-table :deep(th.channel-actions) { width: 10%; }
  .channel-table :deep(.channel-actions .btn) {
    min-width: 0;
    max-width: 100%;
    padding-inline: 0.375rem;
    white-space: normal;
  }
}

@media (min-width: 768px) and (max-width: 1023px) {
  .channel-table :deep(:is(th, td)) { padding-inline: 0.5rem; }
}

@media (max-width: 767px) {
  .channel-table.card {
    border: 0;
    background: transparent;
    box-shadow: none;
  }

  .channel-table :deep([data-field='name'] > span) {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
  }

  .channel-table :deep([data-field='name'] > div) {
    width: 100%;
    text-align: left;
  }

  .channel-table :deep([data-field] > span) {
    @apply text-gray-700 dark:text-gray-200;
    flex-shrink: 0;
    max-width: 40%;
  }

  .channel-table :deep(:is([data-field='groups'], [data-field='profit'])) {
    display: block;
    border-block: 1px solid;
    @apply border-gray-200 py-2 dark:border-dark-700;
  }

  .channel-table :deep(:is([data-field='groups'], [data-field='profit']) > div) {
    margin-top: 0.25rem;
    text-align: left;
  }
}
</style>
