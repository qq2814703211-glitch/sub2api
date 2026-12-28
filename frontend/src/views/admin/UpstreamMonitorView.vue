<template>
  <AppLayout>
    <div class="min-w-0 space-y-6">
      <BalanceOverview
        :version="version"
        :manual-version="manualVersion"
        :day="profitDay"
        :requested-day="chosenProfitDay"
        :today="siteToday"
        :channels="items"
        :day-report="dayReport"
        :day-loading="dayLoading"
        :day-error="profitError"
        @calendar="overviewToday = $event"
        @interval="scheduleReads"
        @select="selectProfitDay"
      >
        <template #profit>
          <section data-profit-overview class="min-w-0 border-t border-gray-200 px-4 py-4 dark:border-dark-700 sm:px-5" aria-labelledby="upmon-profit-title" :aria-busy="profitLoading">
            <header class="mb-3 flex flex-wrap items-end justify-between gap-x-6 gap-y-3">
              <div>
                <h3 id="upmon-profit-title" class="text-sm font-semibold text-gray-900 dark:text-gray-100">{{ label('profit.title') }}</h3>
                <p v-if="profit?.timezone" class="mt-1 text-xs text-gray-600 dark:text-gray-300">
                  {{ label('timezone') }} {{ profit.timezone }}
                </p>
              </div>
              <ProfitDayInput :day="profitDay" :today="siteToday" @change="selectProfitDay" />
            </header>
            <ProfitMetrics overview :metric="dayReport?.total" :loading="dayLoading" :error="profitError" />
            <p v-if="dayReport?.total.partial" class="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-gray-600 dark:text-gray-300">
              <span>{{ label('profit.coverage', { observed: dayReport.observed_channels, total: dayReport.total_channels }) }}</span>
              <span v-if="dayReport.key_only_channels > 0" data-profit-key-coverage>
                {{ label('profit.keyOnlyCoverage', { count: dayReport.key_only_channels }) }}
              </span>
              <span class="tabular-nums [overflow-wrap:anywhere]">
                {{ label('profit.unattributed', { amount: amount(dayReport.unattributed_spend, dayReport.currency) }) }}
              </span>
            </p>
            <p v-if="dayLoading" role="status" class="mt-2 text-xs text-gray-600 dark:text-gray-300">{{ label('profit.loading') }}</p>
            <div v-if="profitError" class="mt-2 flex flex-wrap items-center gap-2 text-xs text-red-700 dark:text-red-300">
              <p role="alert">{{ label(dayReport ? 'profit.refreshFailed' : 'profit.failed') }}</p>
              <button type="button" class="btn btn-secondary btn-sm min-h-11 sm:min-h-8" @click="loadProfit">{{ label('retry') }}</button>
            </div>
          </section>
        </template>
      </BalanceOverview>
      <MonitorActivity :version="version" />
      <section aria-labelledby="upmon-channels-title" class="min-w-0 space-y-4">
        <header class="flex flex-wrap items-center justify-between gap-3">
          <h2 id="upmon-channels-title" class="text-lg font-semibold text-gray-900 dark:text-white">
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
          <button type="button" class="btn btn-secondary btn-sm" @click="reload">{{ label('reload') }}</button>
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
        <div class="channel-table card min-w-0 md:overflow-hidden">
          <DataTable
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
          v-model:page="page"
          :total="total"
          :page-size="pageSize"
          :page-size-options="[12, 24, 48, 96]"
          @update:page-size="changePageSize"
        />
      </section>
      <ChannelDetails
        :item="selected"
        :initial-section="initialDetailSection"
        :version="detailVersion"
        :busy="busy"
        :profit="profit"
        :profit-day="profitDay"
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
import { computed, ref, onMounted, onBeforeUnmount, watch } from 'vue'
import { useMediaQuery } from '@vueuse/core'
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
import { channelFailureKinds, checkStatus, refreshFailureKinds, statusKeys, useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
import { monitor, type DailyProfit, type Summary } from '@/api/admin/upstreamMonitor'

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
const detailVersion = ref(0)
const profit = ref<DailyProfit | null>(null)
const overviewToday = ref('')
const chosenProfitDay = ref('') // Empty follows the site's current business day.
const profitLoading = ref(true)
const profitError = ref(false)
const siteToday = computed(() => {
  const reportToday = profit.value?.today || ''
  return reportToday > overviewToday.value ? reportToday : overviewToday.value
})
const profitDay = computed(() => chosenProfitDay.value || siteToday.value)
const dayReport = computed(() => profit.value?.day === profitDay.value ? profit.value : null)
const dayLoading = computed(() => profitLoading.value && !dayReport.value)
const search = ref('')
const status = ref('all')
const failureKind = ref('')
const hasFilters = computed(() => !!search.value || status.value !== 'all' || !!failureKind.value)
const sort = ref('default')
const page = ref(1)
const pageSize = ref(24)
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
let profitRequest: AbortController | undefined
let readTimer: number | undefined
let readInterval = 0
let nextReadAt = 0
function changePageSize(size: number) {
  pageSize.value = size
  page.value = 1
}
watch([search, status, failureKind, sort], () => {
  if (!serverFiltered.value) return
  if (page.value !== 1) page.value = 1
  else void list()
})
watch([page, pageSize], () => void list())
onMounted(() => {
  void list()
  void loadProfit()
  document.addEventListener('visibilitychange', readIfDue)
})
onBeforeUnmount(() => {
  seq++
  profitRequest?.abort()
  window.clearTimeout(readTimer)
  document.removeEventListener('visibilitychange', readIfDue)
})
function queueRead() {
  window.clearTimeout(readTimer)
  if (readInterval && !document.hidden) {
    readTimer = window.setTimeout(readIfDue, Math.max(1000, nextReadAt - Date.now()))
  }
}
function readIfDue() {
  if (!readInterval || document.hidden) {
    window.clearTimeout(readTimer)
    return
  }
  if (Date.now() >= nextReadAt && !busy.value && !loading.value && !editing.value && !removing.value) {
    nextReadAt = Date.now() + readInterval
    version.value++
    void list()
    void loadProfit()
  }
  // A pending read resumes when the edit, confirmation, or request finishes.
  if (Date.now() < nextReadAt) queueRead()
}
function scheduleReads(seconds: number) {
  const interval = seconds * 1000
  if (interval === readInterval || !Number.isFinite(interval) || interval <= 0) return
  readInterval = interval
  nextReadAt = Date.now() + readInterval
  queueRead()
}
watch([busy, loading, editing, removing], readIfDue)
function selectProfitDay(day: string) {
  const requested = day === siteToday.value ? '' : day
  if (requested === chosenProfitDay.value && (profitLoading.value || (requested && !profitError.value))) return
  chosenProfitDay.value = requested
  void loadProfit()
}
async function loadProfit() {
  profitRequest?.abort()
  const request = new AbortController()
  profitRequest = request
  profitLoading.value = true
  profitError.value = false
  try {
    const data = await monitor.dailyProfit(chosenProfitDay.value, request.signal)
    if (request.signal.aborted) return
    profit.value = data
  } catch {
    if (!request.signal.aborted) profitError.value = true
  } finally {
    if (!request.signal.aborted) profitLoading.value = false
  }
}
async function list() {
  const n = ++seq
  loading.value = true
  listError.value = ''
  try {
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
  if (refreshId == null) void reload()
  else void refresh(refreshId, true)
  savedNotice.value = true
}
function reload() {
  if (readInterval) nextReadAt = Date.now() + readInterval
  version.value++
  manualVersion.value++
  detailVersion.value++
  messages.value = []
  savedNotice.value = false
  operationError.value = ''
  void loadProfit()
  return list()
}
async function perform(work: () => Promise<unknown>) {
  if (busy.value) return
  busy.value = true
  messages.value = []
  savedNotice.value = false
  operationError.value = ''
  try {
    await work()
    if (readInterval) nextReadAt = Date.now() + readInterval
    version.value++
    manualVersion.value++
    detailVersion.value++
    void loadProfit()
    await list()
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
      if (afterSave) {
        version.value++
        manualVersion.value++
        detailVersion.value++
        void loadProfit()
        await list()
      }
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
  })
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
}
function toggle(item: Summary) {
  return perform(() => monitor.patch(item.id, item.revision, { monitor_enabled: !item.monitor_enabled }))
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
  })
}
</script>
<style scoped>
@media (min-width: 768px) {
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
