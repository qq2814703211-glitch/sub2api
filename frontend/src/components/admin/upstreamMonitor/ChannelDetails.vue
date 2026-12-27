<template>
  <BaseDialog
    :show="!!item"
    :title="item?.display_name || item?.name || ''"
    width="extra-wide"
    @close="emit('close')"
  >
    <div class="space-y-5 text-sm [overflow-wrap:anywhere]">
      <p v-if="error" role="alert">
        {{ error }}
        <button class="btn btn-secondary btn-sm" @click="load">{{ label('retry') }}</button>
      </p>
      <dl v-if="detail" class="grid gap-4 sm:grid-cols-3">
        <div v-for="[key, value] in fields" :key="key">
          <dt class="font-medium">{{ label(key) }}</dt>
          <dd class="break-all">{{ value }}</dd>
        </div>
      </dl>
      <p v-if="detail?.LastError" role="alert">{{ refreshIssue(detail.LastError) }}</p>
      <ChannelActivity v-if="detail" :key="detail.ID" :detail="detail" @changed="load" />
      <section>
        <h3 class="mb-2 font-semibold">{{ label('groups') }}</h3>
        <div
          v-for="g in groups"
          :key="g.group_id"
          class="flex flex-wrap items-center gap-3 border-b border-gray-500/20 py-2"
        >
          <b>{{ g.name }}</b>
          <code>{{ g.stable_key }}</code>
          <span>
            {{ g.effective_base_ratio == null ? label('noData') : g.effective_base_ratio + '×' }}
          </span>
          <span>{{ g.status === 'active' ? label('activeGroup') : g.status }}</span>
          <span v-if="stats">
            {{ label('bindings', { count: stats.accounts_by_group?.[g.group_id] ?? 0 }) }}
          </span>
          <time v-if="g.rate_observed_at">{{ time(g.rate_observed_at) }}</time>
          <button
            data-pin
            type="button"
            class="btn btn-secondary btn-sm ml-auto"
            :disabled="busy"
            @click="togglePin(g)"
          >
            {{ label(g.pinned ? 'unpinned' : 'pin') }}
          </button>
        </div>
        <p v-if="!groups.length && !error && !busy">{{ label('none') }}</p>
      </section>
      <section data-bindings class="space-y-3">
        <header class="flex flex-wrap items-center justify-between gap-2">
          <h3 v-if="stats" class="font-semibold">
            {{ label('bindings', { count: stats.active_account_count }) }}
          </h3>
          <label class="flex items-center gap-2">
            {{ label('selected') }}
            <input v-model="day" class="input w-auto" type="date" @change="query" />
          </label>
        </header>
        <p v-if="queryError" role="alert">
          {{ queryError }}
          <button class="btn btn-secondary btn-sm" @click="query">{{ label('retry') }}</button>
        </p>
        <p v-if="waiting || busy">{{ t('common.loading') }}</p>
        <template v-if="stats">
          <p>
            {{ stats.selected_day }} · {{ stats.business_timezone || stats.timezone }} ·
            {{ label('bindingTerm') }}
          </p>
          <div
            v-if="stats.upstream_summary"
            data-key-summary
            class="space-y-1 border-y border-gray-500/20 py-3"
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
                <dd>
                  {{
                    amount(
                      stats.upstream_summary[period],
                      stats.upstream_summary[`${period}_currency`] ||
                        stats.upstream_summary.currency
                    )
                  }}
                  <small v-if="stats.upstream_summary[period] == null" class="block">{{
                    reason(stats.upstream_summary[`${period}_reason`])
                  }}</small>
                </dd>
              </div>
            </dl>
            <small v-if="stats.upstream_summary.coverage_start"
              >{{ label('coverage') }} · {{ time(stats.upstream_summary.coverage_start) }} –
              {{ time(stats.upstream_summary.coverage_end) }}</small
            >
          </div>
          <div
            v-for="row in stats.rows"
            :key="row.binding_id"
            class="space-y-2 rounded-xl border border-gray-500/30 p-3"
          >
            <h4 class="break-all font-semibold">
              {{ row.account_name }} · {{ row.group_name }} {{ row.remote_key_masked }}
            </h4>
            <p>{{ time(row.local_coverage_start) }} – {{ time(row.local_coverage_end) }}</p>
            <p v-if="row.upstream_shared">
              {{ label('sharedKey') }} · {{ row.upstream_shared_account_count }}
            </p>
            <table class="w-full table-fixed text-right tabular-nums">
              <thead>
                <tr>
                  <th />
                  <th>{{ label('local') }} · USD</th>
                  <th>{{ label('debit') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="period in periods" :key="period">
                  <th class="text-left">{{ label(period === 'today' ? 'todayDay' : period) }}</th>
                  <td class="break-all">{{ amount(row[`${period}_local_cost`], '') }}</td>
                  <td class="break-all">
                    {{
                      amount(
                        row[`upstream_${period}_debit`],
                        row[`upstream_${period}_currency`] ||
                          row.upstream_currency ||
                          stats.currency
                      )
                    }}
                    <small v-if="row[`upstream_${period}_debit`] == null" class="block">{{
                      reason(row[`upstream_${period}_null_reason`])
                    }}</small>
                  </td>
                </tr>
              </tbody>
            </table>
            <p v-if="row.account_total_cost != null" class="text-xs">
              {{ label('accountTotal') }} · {{ amount(row.account_total_cost, 'USD') }}
            </p>
            <p v-if="row.local_null_reason === 'account_stats_unsettled'" class="text-xs">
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
          <template v-if="stats.history?.length">
            <h4 class="font-semibold">{{ label('history') }}</h4>
            <div
              v-for="r in stats.history"
              :key="r.binding_id"
              class="flex flex-wrap justify-between gap-2"
            >
              <span>{{ r.account_name }} · {{ r.group_name }} {{ r.remote_key_masked }}</span>
              <span>{{ time(r.started_at) }} – {{ time(r.ended_at) }}</span>
              <span
                >{{ label('local') }} {{ amount(r.local_cost, 'USD') }}
                {{ reason(r.local_null_reason) }}</span
              >
            </div>
          </template>
        </template>
      </section>
    </div>
  </BaseDialog>
</template>
<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useMonitorText } from './presentation'
import ChannelActivity from './ChannelActivity.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import {
  monitor,
  type Detail,
  type Summary,
  type ChannelGroup,
  type Bindings
} from '@/api/admin/upstreamMonitor'
const props = defineProps<{ item?: Summary }>()
const emit = defineEmits<{ close: [] }>()
const { t, label, amount, time, problem, refreshIssue } = useMonitorText()
const detail = ref<Detail>(),
  groups = ref<ChannelGroup[]>([]),
  day = ref(''),
  stats = ref<Bindings>(),
  error = ref(''),
  queryError = ref(''),
  busy = ref(false),
  waiting = ref(false)
const fields = computed(() => {
  const d = detail.value
  return d
    ? [
        ['type', d.Type],
        ['monitorStatus', label(d.MonitorEnabled ? 'enabled' : 'paused')],
        ['site', d.SiteURL],
        ['timezone', d.Timezone],
        ['currency', d.Currency],
        ['interval', d.RefreshIntervalSeconds?.toString() ?? label('defaultInterval')],
        ['last', time(d.LastSuccessAt)],
        ['checked', time(d.LastCheckedAt)],
        ['tags', d.Tags?.join(', ') || label('none')],
        ['notes', d.Notes || label('none')]
      ]
    : []
})
const periods = ['today', 'selected', 'total'] as const
function reason(code?: string) {
  return code &&
    [
      'window_truncated',
      'scope_mismatch',
      'unsupported',
      'currency_mismatch',
      'account_stats_unsettled'
    ].includes(code)
    ? label(code)
    : ''
}
let version = 0,
  request = 0
async function query() {
  const id = props.item?.id,
    n = ++request
  stats.value = undefined
  queryError.value = ''
  waiting.value = false
  if (!id) return
  waiting.value = true
  const date = day.value
  try {
    const selected = await monitor.bindings(id, date)
    if (n !== request) return
    stats.value = selected
    day.value = selected.selected_day
  } catch (e) {
    if (n === request) queryError.value = problem(e)
  } finally {
    if (n === request) waiting.value = false
  }
}
async function load() {
  const id = props.item?.id,
    n = ++version
  error.value = ''
  groups.value = []
  detail.value = undefined
  busy.value = false
  void query()
  if (!id) return
  busy.value = true
  const [d, g] = await Promise.allSettled([monitor.detail(id), monitor.groups(id)])
  if (n !== version) return
  busy.value = false
  if (d.status === 'fulfilled') detail.value = d.value
  else error.value = problem(d.reason)
  if (g.status === 'fulfilled') groups.value = g.value
  else error.value = problem(g.reason)
}
async function togglePin(g: ChannelGroup) {
  const n = version
  busy.value = true
  try {
    await monitor.pin(g.group_id, !g.pinned, g.revision)
    if (n === version) await load()
  } catch (e) {
    if (n === version) error.value = problem(e)
  } finally {
    if (n === version) busy.value = false
  }
}
watch(
  () => props.item?.id,
  () => {
    day.value = ''
    void load()
  },
  { immediate: true }
)
</script>
