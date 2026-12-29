<template>
  <BaseDialog
    :show="!!item"
    :title="item?.display_name || item?.name || ''"
    width="extra-wide"
    @close="emit('close')"
  >
    <div v-if="item" class="space-y-4 text-sm [overflow-wrap:anywhere]">
      <div class="flex flex-wrap items-start justify-between gap-3">
        <div>
          <p class="font-medium text-gray-900 dark:text-white">{{ item.type === 'newapi' ? 'NewAPI' : 'Sub2API' }}</p>
          <p class="mt-0.5 text-gray-600 dark:text-gray-300">{{ detail?.SiteURL || item.site_url }}</p>
        </div>
        <div class="flex flex-wrap gap-2">
          <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="emit('edit', item.id)">{{ label('edit') }}</button>
          <button type="button" data-toggle class="btn btn-secondary btn-sm" :disabled="busy || loading" @click="emit('toggle', item)">{{ label(item.monitor_enabled ? 'pause' : 'resume') }}</button>
          <button type="button" class="btn btn-ghost btn-sm text-red-700 dark:text-red-300" :disabled="busy" @click="emit('remove', item)">{{ t('common.delete') }}</button>
        </div>
      </div>
      <p v-if="actionError" role="alert" class="text-red-700 dark:text-red-300">{{ actionError }}</p>
      <p v-if="error" role="alert" class="flex flex-wrap items-center gap-2 text-red-700 dark:text-red-300">
        {{ label('operationErrorAt', { issue: error, time: time(errorAt) }) }}
        <button type="button" class="btn btn-secondary btn-sm" @click="load">{{ label('retry') }}</button>
      </p>
      <div class="flex flex-wrap gap-x-4 border-b border-gray-200 dark:border-dark-700" role="group" :aria-label="label('channelSections')">
        <button
          v-for="part in sections"
          :key="part"
          type="button"
          :data-section="part"
          :aria-pressed="activeSection === part"
          class="min-h-11 border-b-2 px-1 py-2 text-sm font-medium focus-visible:outline-primary-600"
          :class="activeSection === part ? 'border-primary-600 text-primary-700 dark:text-primary-300' : 'border-transparent text-gray-600 hover:text-gray-900 dark:text-gray-300 dark:hover:text-white'"
          @click="showSection(part)"
        >
          {{ label(part === 'bindings' ? 'accountBindings' : part) }}
        </button>
      </div>
      <section v-if="activeSection === 'diagnostics'" class="space-y-3" :aria-label="label('diagnostics')">
        <p v-if="loading && !detail" role="status">{{ t('common.loading') }}</p>
        <dl class="grid grid-cols-2 gap-x-4 gap-y-3 rounded-md bg-gray-50 p-3 dark:bg-dark-800 sm:grid-cols-3">
          <div v-for="[key, value] in fields" :key="key" class="min-w-0">
            <dt class="text-xs text-gray-600 dark:text-gray-300">{{ label(key) }}</dt>
            <dd class="mt-1 font-medium tabular-nums">
              <template v-if="typeof value === 'string'">{{ value }}</template>
              <MonitorAmount v-else :value="value.value" :currency="value.currency" :estimated="value.estimated" />
            </dd>
          </div>
        </dl>
        <p v-if="refreshError" role="status" class="rounded-md bg-red-50 p-3 text-red-700 dark:bg-red-900/25 dark:text-red-300">
          {{ refreshIssue(refreshError) }}
        </p>
        <ChannelActivity v-if="detail" :key="detail.ID" :detail="detail" @changed="load" />
      </section>
      <section v-if="activeSection === 'groups'" data-detail-groups :aria-label="label('groups')">
        <div class="mb-3" data-detail-profit-date>
          <ProfitDayInput :day="inputDay" :today="calendarDay" @change="changeDay" />
        </div>
        <p v-if="profitError" role="status" class="mb-2 text-xs text-red-700 dark:text-red-300">{{ profitErrorText }}</p>
        <p v-else-if="profitPending" role="status" class="mb-2 text-xs text-gray-600 dark:text-gray-300">{{ label('profit.loading') }}</p>
        <p class="mb-2 text-gray-600 dark:text-gray-300">{{ label('groupBindingHint') }}</p>
        <p v-if="groups.length && showProfit" class="mb-2 text-xs text-gray-600 dark:text-gray-300">
          {{ label('profit.groupBasis') }}
        </p>
        <p v-if="groupsLoading" role="status">{{ t('common.loading') }}</p>
        <p v-if="groupError" role="alert" class="mb-2 flex flex-wrap items-center gap-2 text-red-700 dark:text-red-300">
          {{ label('operationErrorAt', { issue: groupError, time: time(groupErrorAt) }) }}
          <button type="button" class="btn btn-secondary btn-sm" @click="loadGroups">{{ label('retry') }}</button>
        </p>
        <div
          v-for="g in groups"
          :key="g.group_id"
          :data-group-id="g.group_id"
          class="grid grid-cols-[minmax(0,1fr)_auto] items-start gap-2 border-b border-gray-200 py-3 dark:border-dark-700"
        >
          <div class="min-w-0">
            <p class="font-semibold text-gray-900 dark:text-white">{{ g.name }}</p>
            <p class="mt-0.5 text-xs text-gray-600 dark:text-gray-300">
              <code>{{ g.stable_key }}</code> · {{ g.status === 'active' ? label('activeGroup') : g.status }}
              <span v-if="stats"> · {{ label('bindings', { count: stats.accounts_by_group?.[g.group_id] ?? 0 }) }}</span>
            </p>
            <p class="mt-0.5 text-xs tabular-nums text-gray-600 dark:text-gray-300">
              {{ label('applied') }} {{ g.effective_base_ratio == null ? label('noData') : g.effective_base_ratio + '×' }}
              <time v-if="g.rate_observed_at" :datetime="g.rate_observed_at"> · {{ time(g.rate_observed_at) }}</time>
            </p>
          </div>
          <button
            data-pin
            type="button"
            class="btn btn-secondary btn-sm"
            :disabled="busy || groupsLoading || pinning"
            @click="togglePin(g)"
          >
            {{ label(g.pinned ? 'unpinned' : 'pin') }}
          </button>
          <ProfitMetrics
            v-if="showProfit"
            class="col-span-2"
            inline
            :metric="profitReport?.groups?.[g.group_id]"
            :loading="profitPending"
            :error="profitError"
          />
        </div>
        <p v-if="!groups.length && !groupError && !groupsLoading">{{ label('groupsEmpty') }}</p>
      </section>
      <section v-if="activeSection === 'bindings'" data-bindings class="space-y-3" :aria-label="label('accountBindings')">
        <header class="flex flex-wrap items-center justify-between gap-2">
          <h3 class="font-semibold">
            {{ stats ? label('bindings', { count: stats.active_account_count }) : label('accountBindings') }}
          </h3>
          <div data-detail-profit-date>
            <ProfitDayInput :day="inputDay" :today="calendarDay" @change="changeDay" />
          </div>
        </header>
        <p v-if="profitError" role="status" class="text-xs text-red-700 dark:text-red-300">{{ profitErrorText }}</p>
        <p v-else-if="profitPending" role="status" class="text-xs text-gray-600 dark:text-gray-300">{{ label('profit.loading') }}</p>
        <p class="text-xs text-gray-600 dark:text-gray-300">{{ label('accountBindingHint') }}</p>
        <RouterLink :to="{ name: 'AdminAccounts' }" class="inline-flex min-h-11 items-center text-sm font-medium text-primary-700 underline focus-visible:outline-primary-600 dark:text-primary-300">
          {{ label('goToAccounts') }}
        </RouterLink>
        <p v-if="queryError" role="alert" class="flex flex-wrap items-center gap-2 text-red-700 dark:text-red-300">
          {{ label('operationErrorAt', { issue: queryError, time: time(queryErrorAt) }) }}
          <button type="button" class="btn btn-secondary btn-sm" @click="query">{{ label('retry') }}</button>
        </p>
        <p v-if="waiting" role="status">{{ t('common.loading') }}</p>
        <template v-if="stats">
          <p v-if="inputDay" class="text-gray-600 dark:text-gray-300">
            {{ label('selected') }} · {{ inputDay }} · {{ stats.business_timezone || stats.timezone }}
          </p>
          <p v-if="!stats.rows.length">{{ label('noActiveBindings') }}</p>
          <div
            v-if="stats.upstream_summary"
            data-key-summary
            class="space-y-2 rounded-md bg-gray-50 p-3 dark:bg-dark-800"
          >
            <b>{{
              label('keySummary', {
                count: stats.upstream_summary.key_count,
                shared: stats.upstream_summary.shared_key_count
              })
            }}</b>
            <dl class="grid grid-cols-3 gap-2 tabular-nums">
              <div v-for="period in periods" :key="period">
                <dt>{{ label(period === 'today' ? 'todayDay' : period) }}</dt>
                <dd :data-key-summary-period="period">
                  <template v-if="period === 'selected' && !selectedBindingDayReady">—</template>
                  <template v-else>
                    <MonitorAmount
                      :value="stats.upstream_summary[period]"
                      :currency="stats.upstream_summary[`${period}_currency`] || stats.upstream_summary.currency"
                      :estimated="stats.upstream_summary[`${period}_estimated`]"
                      :description="stats.upstream_summary[`${period}_estimated`] ? label('profit.estimatedKeyDebit') : ''"
                    />
                    <small v-if="stats.upstream_summary[period] == null" class="block">{{
                      reason(stats.upstream_summary[`${period}_reason`])
                    }}</small>
                  </template>
                </dd>
              </div>
            </dl>
            <small v-if="stats.upstream_summary.coverage_start"
              >{{ label('coverage') }} · {{ time(stats.upstream_summary.coverage_start) }} –
              {{ time(stats.upstream_summary.coverage_end) }}</small
            >
          </div>
          <p v-if="hasSharedProfit" class="text-xs text-gray-600 dark:text-gray-300">{{ label('profit.sharedKeyScope') }}</p>
          <div
            v-for="row in stats.rows"
            :key="row.binding_id"
            :data-binding-id="row.binding_id"
            class="space-y-2 border-b border-gray-200 pb-3 dark:border-dark-700"
          >
            <h4 class="font-semibold">{{ row.account_name }}</h4>
            <p class="text-xs text-gray-600 dark:text-gray-300">
              {{ row.group_name }}<template v-if="row.remote_key_masked"> · {{ row.remote_key_masked }}</template>
            </p>
            <ProfitMetrics
              v-if="showProfit"
              binding
              inline
              :metric="profitReport?.bindings?.[row.binding_id]"
              :loading="profitPending"
              :error="profitError"
            />
            <p class="text-xs text-gray-600 dark:text-gray-300">
              {{ label('bindingTerm') }} · {{ time(row.local_coverage_start) }} – {{ time(row.local_coverage_end) }}
            </p>
            <p v-if="row.upstream_shared">
              {{ label('sharedKey') }} · {{ row.upstream_shared_account_count }}
            </p>
            <table class="w-full table-fixed text-right tabular-nums">
              <thead>
                <tr>
                  <th scope="col"><span class="sr-only">{{ label('period') }}</span></th>
                  <th scope="col" class="w-2/5">{{ label('local') }} · USD</th>
                  <th scope="col" class="w-2/5">{{ label('debit') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="period in periods" :key="period">
                  <th scope="row" class="text-left font-medium">{{ label(period === 'today' ? 'todayDay' : period) }}</th>
                  <td :data-local-cost-period="period" class="px-1">
                    <template v-if="period === 'selected' && !selectedBindingDayReady">—</template>
                    <template v-else>{{ localCost(row[`${period}_local_cost`], row[`${period}_local_null_reason`]) }}</template>
                  </td>
                  <td :data-upstream-cost-period="period" class="break-all">
                    <template v-if="period === 'selected' && !selectedBindingDayReady">—</template>
                    <template v-else>
                      <MonitorAmount
                        :value="row[`upstream_${period}_debit`]"
                        :currency="row[`upstream_${period}_currency`] || row.upstream_currency || stats.currency"
                        :estimated="row[`upstream_${period}_estimated`]"
                        :description="row[`upstream_${period}_estimated`] ? label('profit.estimatedKeyDebit') : ''"
                      />
                      <small v-if="row[`upstream_${period}_debit`] == null" class="block">{{
                        reason(row[`upstream_${period}_null_reason`])
                      }}</small>
                    </template>
                  </td>
                </tr>
              </tbody>
            </table>
            <p
              v-if="row.account_total_cost != null || row.account_total_null_reason"
              data-local-cost-period="account_total"
              class="text-xs"
            >
              {{ label('accountTotal') }} · {{ localCost(row.account_total_cost, row.account_total_null_reason, 'USD') }}
            </p>
            <p v-if="selectedBindingDayReady && legacyUnsettled(row)" class="text-xs">
              {{ reason(row.local_null_reason) }}
            </p>
            <p v-if="row.remote_key_id" class="text-xs">
              {{ label('keyDay') }}
              <span v-if="row.upstream_coverage_from">
                · {{ label('coverage') }} {{ row.upstream_coverage_from }} –
                {{ row.upstream_coverage_to }}</span
              >
            </p>
          </div>
          <details v-if="stats.history?.length">
            <summary class="cursor-pointer py-2 font-semibold focus-visible:outline-primary-600">{{ label('history') }}</summary>
            <p v-if="hasHistoricalAccountSpend" class="mb-2 text-xs text-gray-600 dark:text-gray-300">
              {{ label('profit.historyAccountSpendScope') }}
            </p>
            <div
              v-for="r in stats.history"
              :key="r.binding_id"
              :data-binding-history-id="r.binding_id"
              class="flex flex-wrap justify-between gap-2"
            >
              <span>{{ r.account_name }} · {{ r.group_name }} {{ r.remote_key_masked }}</span>
              <span>{{ time(r.started_at) }} – {{ time(r.ended_at) }}</span>
              <span>{{ label('local') }} · {{ localCost(r.local_cost, r.local_null_reason, 'USD') }}</span>
              <ProfitMetrics
                v-if="profitReport?.bindings?.[r.binding_id]"
                class="basis-full"
                binding
                inline
                :metric="profitReport.bindings[r.binding_id]"
              />
            </div>
          </details>

        </template>
      </section>
    </div>
  </BaseDialog>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { createDayCache } from './monitorReads'
import { checkStatus, statusKeys, useMonitorText } from './presentation'
import ChannelActivity from './ChannelActivity.vue'
import MonitorAmount from './MonitorAmount.vue'
import ProfitDayInput from './ProfitDayInput.vue'
import ProfitMetrics from './ProfitMetrics.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { monitor, type Detail, type Summary, type ChannelGroup, type Bindings, type DailyProfit } from '@/api/admin/upstreamMonitor'

const sections = ['diagnostics', 'groups', 'bindings'] as const
type Section = (typeof sections)[number]
const props = defineProps<{
  item?: Summary
  version: number
  readVersion?: number
  today?: string
  busy: boolean
  actionError?: string
  initialSection?: Section
  profit?: DailyProfit | null
  profitDay?: string
  profitLoading?: boolean
  profitError?: boolean
}>()
const emit = defineEmits<{
  close: []
  edit: [id: number]
  toggle: [item: Summary]
  remove: [item: Summary]
  'groups-changed': []
  profitDayChange: [day: string]
}>()
const { t, label, amount, money, time, interval, problem, refreshIssue } = useMonitorText()
const activeSection = ref<Section>('diagnostics')
const detail = ref<Detail>()
const groups = ref<ChannelGroup[]>([])
const day = ref('')
const stats = ref<Bindings>()
const statsRequestDay = ref<string>()
const error = ref('')
const errorAt = ref('')
const queryError = ref('')
const queryErrorAt = ref('')
const groupError = ref('')
const groupErrorAt = ref('')
const loading = ref(false)
const waiting = ref(false)
const groupsLoading = ref(false)
const pinning = ref(false)
const loadedGroups = ref(false)
const bindingCache = createDayCache<Bindings>()
const calendarDay = computed(() => props.today || props.profit?.today || '')
const bindingDay = computed(() => (props.profitDay ?? day.value) || calendarDay.value)
const selectedBindingDayReady = computed(() => !!stats.value && (
  bindingDay.value ? stats.value.selected_day === bindingDay.value : statsRequestDay.value === ''
))
const inputDay = computed(() => bindingDay.value || (selectedBindingDayReady.value ? stats.value?.selected_day : '') || '')
const showProfit = computed(() => props.profitDay !== undefined || !!(props.profit || props.profitLoading || props.profitError))
const profitReport = computed(() => props.profit?.day === bindingDay.value ? props.profit : undefined)
const profitPending = computed(() => props.profitLoading && !profitReport.value)
const profitErrorText = computed(() => label(profitReport.value ? 'profit.refreshFailed' : 'profit.failed'))
const hasSharedProfit = computed(() => {
  const bindings = profitReport.value?.bindings
  return !!bindings && [...(stats.value?.rows ?? []), ...(stats.value?.history ?? [])]
    .some(({ binding_id }) => bindings[binding_id]?.shared)
})
const hasHistoricalAccountSpend = computed(() => stats.value?.history?.some(({ binding_id }) => {
  const metric = profitReport.value?.bindings?.[binding_id]
  return metric?.shared && metric.account_spend != null
}))
const refreshError = computed(() => props.item?.last_error ?? detail.value?.LastError)
const fields = computed(() => {
  const row = props.item
  const d = detail.value
  if (!row) return []
  const next = row.next_refresh_at ?? d?.NextRefreshAt
  const autoPaused = row.auto_refresh_paused ?? d?.AutoRefreshPaused
  const state = row.refresh_status ?? d?.RefreshStatus ?? checkStatus({
    ...row, last_error: refreshError.value, last_checked_at: row.last_checked_at ?? d?.LastCheckedAt
  })
  return [
    ['current', money(row.balance)],
    ['balanceObservedAt', time(row.balance_observed_at ?? d?.BalanceObservedAt)],
    ['today', row.today_spent],
    ['monitorStatus', label(row.monitor_enabled ? statusKeys[state] : 'paused')],
    ['checked', time(row.last_checked_at ?? d?.LastCheckedAt)],
    ['last', time(row.last_success_at ?? d?.LastSuccessAt)],
    ['nextRefresh', !row.monitor_enabled ? label('paused') : autoPaused ? label('autoRefreshPaused') : time(next)],
    ['automaticRefresh', row.monitor_enabled ? interval(row.refresh_interval_seconds ?? d?.EffectiveRefreshIntervalSeconds ?? d?.RefreshIntervalSeconds) : label('paused')],
    ['timezone', d?.Timezone || row.business_timezone || label('noData')],
    ...(d?.Tags?.length ? [['channelTags', d.Tags.join(', ')]] : []),
    ...(d?.Notes ? [['notes', d.Notes]] : [])
  ] as const
})
const periods = ['today', 'selected', 'total'] as const
const knownReasons = ['window_truncated', 'scope_mismatch', 'unsupported', 'currency_mismatch', 'account_stats_unsettled']
function reason(code?: string) {
  return code && knownReasons.includes(code) ? label(code) : ''
}
const localCostReasons = ['no_requests', 'before_binding', 'account_stats_unsettled', 'query_failed', 'no_data']
function localCost(value: string | null | undefined, code?: string, currency = '') {
  if (value == null && code && localCostReasons.includes(code)) return label('localCostReasons.' + code)
  return amount(value, currency)
}
function legacyUnsettled(row: Bindings['rows'][number]) {
  return row.local_null_reason === 'account_stats_unsettled' && !row.account_total_null_reason &&
    !periods.some((period) => row[`${period}_local_null_reason`])
}
let detailRequest = 0
let bindingRequest = 0
let groupRequest = 0
let activeBindingDay: string | undefined
onBeforeUnmount(() => {
  detailRequest++
  bindingRequest++
  groupRequest++
  bindingCache.clear()
})

async function query() {
  const id = props.item?.id
  if (!id) return
  const request = ++bindingRequest
  const requestedDay = bindingDay.value
  activeBindingDay = requestedDay
  queryError.value = ''
  const cached = bindingCache.get(requestedDay)
  if (cached) {
    stats.value = cached
    statsRequestDay.value = requestedDay
    waiting.value = false
    return
  }
  waiting.value = true
  try {
    const selected = await bindingCache.read(requestedDay, async () => {
      const data = await monitor.bindings(id, requestedDay)
      // Older servers serialize a nil slice as null for channels without bindings.
      return { ...data, rows: data.rows ?? [] }
    })
    if (!selected || request !== bindingRequest) return
    if (!requestedDay && selected.selected_day && !bindingCache.get(selected.selected_day)) {
      bindingCache.set(selected.selected_day, selected)
    }
    if (!requestedDay && bindingDay.value && selected.selected_day !== bindingDay.value) {
      void query()
    } else {
      stats.value = selected
      statsRequestDay.value = requestedDay
    }
  } catch (e) {
    if (request !== bindingRequest) return
    if (!requestedDay && bindingDay.value) void query()
    else {
      queryError.value = problem(e)
      queryErrorAt.value = new Date().toISOString()
    }
  } finally {
    if (request === bindingRequest) waiting.value = false
  }
}
function changeDay(next: string) {
  if (props.profitDay === undefined) day.value = next
  emit('profitDayChange', next)
}
async function load() {
  const id = props.item?.id
  if (!id) return
  const request = ++detailRequest
  error.value = ''
  loading.value = true
  try {
    const response = await monitor.detail(id)
    if (request === detailRequest) detail.value = response
  } catch (e) {
    if (request !== detailRequest) return
    error.value = problem(e)
    errorAt.value = new Date().toISOString()
  } finally {
    if (request === detailRequest) loading.value = false
  }
}
async function loadGroups() {
  const id = props.item?.id
  if (!id) return
  const request = ++groupRequest
  groupError.value = ''
  groupsLoading.value = true
  try {
    const response = await monitor.groups(id)
    if (request !== groupRequest) return
    groups.value = response
    loadedGroups.value = true
  } catch (e) {
    if (request !== groupRequest) return
    groupError.value = problem(e)
    groupErrorAt.value = new Date().toISOString()
  } finally {
    if (request === groupRequest) groupsLoading.value = false
  }
}
async function togglePin(g: ChannelGroup) {
  if (pinning.value) return
  const id = props.item?.id
  pinning.value = true
  try {
    await monitor.pin(g.group_id, !g.pinned, g.revision)
    emit('groups-changed')
    if (props.item?.id === id) await loadGroups()
  } catch (e) {
    if (props.item?.id !== id) return
    groupError.value = problem(e)
    groupErrorAt.value = new Date().toISOString()
  } finally {
    pinning.value = false
  }
}
function showSection(section: Section) {
  activeSection.value = section
  if (section === 'groups' && !loadedGroups.value && !groupsLoading.value) void loadGroups()
  if (section === 'bindings' && (waiting.value
    ? activeBindingDay !== bindingDay.value
    : !selectedBindingDayReady.value || queryError.value)) void query()
}
watch(() => props.item?.id, (id) => {
  detailRequest++
  bindingRequest++
  groupRequest++
  activeSection.value = 'diagnostics'
  detail.value = undefined
  error.value = ''
  loading.value = false
  day.value = ''
  bindingCache.clear()
  stats.value = undefined
  statsRequestDay.value = undefined
  waiting.value = false
  queryError.value = ''
  groups.value = []
  loadedGroups.value = false
  groupsLoading.value = false
  groupError.value = ''
  if (id) {
    void load()
    showSection(props.initialSection ?? 'diagnostics')
  }
}, { immediate: true })
watch([bindingDay, calendarDay, () => props.version, () => props.readVersion], ([next, today, version, readVersion], [previousDay, previousToday, previousVersion, previousReadVersion]) => {
  if (!props.item) return
  const refresh = version !== previousVersion || readVersion !== previousReadVersion || (!!previousToday && today !== previousToday)
  if (refresh) {
    bindingCache.clear()
    bindingRequest++
    waiting.value = false
    if (activeSection.value !== 'bindings') {
      stats.value = undefined
      statsRequestDay.value = undefined
      queryError.value = ''
    }
  }
  // Let the pending default read answer the first date supplied by the parent.
  const resolvingDefault = !previousDay && !activeBindingDay && waiting.value
  if (activeSection.value === 'bindings' && (refresh || (next !== previousDay && !resolvingDefault))) void query()
})
watch(() => props.version, () => {
  if (!props.item) return
  void load()
  loadedGroups.value = false
  if (activeSection.value === 'groups') void loadGroups()
})
</script>
