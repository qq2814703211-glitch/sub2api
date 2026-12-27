<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import AppLayout from '@/components/layout/AppLayout.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import DataTable from '@/components/common/DataTable.vue'
import StatusBadge from '@/components/common/StatusBadge.vue'
import Select from '@/components/common/Select.vue'
import Icon from '@/components/icons/Icon.vue'
import { useAuthStore } from '@/stores/auth'
import { useAppStore } from '@/stores/app'
import { teams, setTeamStatus, type Team } from '@/api/teamCollaboration'
import TeamDialog from '@/components/teams/TeamDialog.vue'
import TeamMoney from '@/components/teams/TeamMoney.vue'
import TeamState from '@/components/teams/TeamState.vue'
import TeamPager from '@/components/teams/TeamPager.vue'
import TeamMembers from '@/components/teams/TeamMembers.vue'
import TeamUsage from '@/components/teams/TeamUsage.vue'
import TeamLedger from '@/components/teams/TeamLedger.vue'
import TeamSettings from '@/components/teams/TeamSettings.vue'
import { money, when, useTeam, useSnapshot, useAction } from '@/components/teams/useTeam'
const auth = useAuthStore(),
  app = useAppStore()
const { tr, label, columns, resultCount } = useTeam()
const page = ref(1),
  query = ref(''),
  filter = ref(''),
  selected = ref<number>(),
  tab = ref('members')
const adjusting = ref<Team>(),
  changing = ref<Team>()
const access = () => auth.isAdmin && !auth.isSimpleMode
const {
  value: list,
  error,
  loading,
  reload,
} = useSnapshot(async () => {
  if (!access()) throw { status: 403 }
  return teams.adminList(page.value, query.value, filter.value)
}, [page, access])
const {
  value: team,
  error: detailError,
  loading: detailLoading,
  reload: refresh,
  clear,
} = useSnapshot(
  async () => (selected.value && access() ? teams.adminDetail(selected.value) : undefined),
  [selected, access],
)
const { run, busy } = useAction(reset)
function reset() {
  selected.value = undefined
  changing.value = undefined
  adjusting.value = undefined
  clear()
  void reload()
}
function saved() {
  app.showSuccess(tr('saved'))
  reset()
}
const statusOptions = computed(() => [
  { value: '', label: tr('all') },
  { value: 'active', label: tr('active') },
  { value: 'disabled', label: tr('disabled') },
])
function changeFilter(value: string | number | boolean | null) {
  if (typeof value !== 'string') return
  filter.value = value
  apply()
}
function apply() {
  if (page.value === 1) void reload()
  else page.value = 1
}
function open(item: Team) {
  tab.value = 'members'
  selected.value = item.id
}
function change(item: Team) {
  run(() => setTeamStatus(item.id, item.status === 'active' ? 'disabled' : 'active'), saved)
}
watch(
  [() => auth.user?.id, access],
  () => {
    query.value = ''
    filter.value = ''
    reset()
  },
  { flush: 'sync' },
)
</script>

<template>
  <AppLayout>
    <div class="team-ui min-w-0 space-y-5">
      <template v-if="selected">
        <div class="flex flex-wrap justify-between gap-2">
          <button type="button" class="btn btn-secondary" @click="reset">
            <Icon name="arrowLeft" size="md" aria-hidden="true" />{{ tr('back') }}
          </button>
          <button type="button" class="btn btn-secondary btn-icon" :aria-label="tr('refresh')" :title="tr('refresh')" :disabled="detailLoading" @click="refresh">
            <Icon name="refresh" size="md" aria-hidden="true" />
          </button>
        </div>
        <TeamState v-if="!team" :error="detailError" @retry="refresh" />
        <template v-else>
          <header class="team-surface flex flex-wrap items-center gap-3">
            <h2 class="page-title">{{ team.name }}</h2>
            <span class="text-sm tabular-nums text-gray-600 dark:text-gray-400">#{{ team.id }}</span>
            <StatusBadge :status="team.deleted_at ? 'deleted' : team.status" :label="label(team.deleted_at ? 'deleted' : team.status)" />
          </header>
          <dl class="card grid grid-cols-2 gap-x-4 gap-y-3 p-4 md:grid-cols-4">
            <div>
              <dt class="team-cell-detail">{{ tr('owner') }}</dt>
              <dd class="font-semibold tabular-nums">#{{ team.owner_user_id }}</dd>
            </div>
            <div>
              <dt class="team-cell-detail">{{ tr('balance') }}</dt>
              <dd class="font-semibold tabular-nums">{{ money(team.balance) }}</dd>
            </div>
            <div>
              <dt class="team-cell-detail">{{ tr('frozen') }}</dt>
              <dd class="font-semibold tabular-nums">{{ money(team.frozen_balance) }}</dd>
            </div>
            <div>
              <dt class="team-cell-detail">{{ tr('created') }}</dt>
              <dd class="font-semibold tabular-nums">{{ when(team.created_at) }}</dd>
            </div>
          </dl>
          <nav class="tabs w-fit max-w-full flex-wrap" :aria-label="tr('workspace')">
            <button
              v-for="key in ['members', 'usage', 'billing', ...(!team.deleted_at ? ['settings'] : [])]"
              :key="key"
              type="button"
              class="tab"
              :class="{ 'tab-active': key === tab }"
              :aria-current="key === tab ? 'page' : undefined"
              @click="tab = key"
            >{{ tr(key === 'members' ? 'member' : key) }}</button>
          </nav>
          <TeamMembers v-if="tab === 'members'" admin :team="team" @denied="reset" @saved="refresh" />
          <TeamUsage v-else-if="tab === 'usage'" admin :id="team.id" @denied="reset" />
          <TeamLedger v-else-if="tab === 'billing'" admin :team="team" @denied="reset" />
          <TeamSettings v-else-if="!team.deleted_at" admin :team="team" @denied="reset" @saved="saved" />
        </template>
      </template>
      <TablePageLayout v-else>
        <template #filters>
          <form class="flex flex-wrap items-center gap-3" @submit.prevent="apply">
            <div class="relative w-full sm:w-64">
              <label for="team-admin-search" class="sr-only">{{ tr('search') }}</label>
              <Icon name="search" size="md" class="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-gray-500 dark:text-gray-400" aria-hidden="true" />
              <input id="team-admin-search" v-model.trim="query" type="search" class="input pl-10" :placeholder="tr('search')" />
            </div>
            <Select
              class="w-full sm:w-40"
              :model-value="filter"
              :options="statusOptions"
              :aria-label="tr('status')"
              @update:model-value="changeFilter"
            />
            <button type="submit" class="btn btn-primary" :disabled="loading">{{ tr('filter') }}</button>
            <p v-if="list" class="team-cell-detail tabular-nums sm:ml-auto">{{ resultCount(list.total) }}</p>
            <button type="button" class="btn btn-secondary btn-icon" :class="{ 'sm:ml-auto': !list }" :aria-label="tr('refresh')" :title="tr('refresh')" :disabled="loading" @click="reload">
              <Icon name="refresh" size="md" aria-hidden="true" />
            </button>
          </form>
        </template>
        <template #table>
          <TeamState v-if="error" :error="error" @retry="reload" />
          <DataTable
            v-else
            class="team-table"
            :columns="columns(['name', 'owner', 'balance', 'status', 'created', 'actions'])"
            :data="list?.items ?? []"
            :loading="loading"
            row-key="id"
          >
            <template #cell-name="{ row }">
              <div class="team-cell-text"><strong>{{ row.name }}</strong><span class="team-cell-detail">#{{ row.id }}</span></div>
            </template>
            <template #cell-owner="{ row }">#{{ row.owner_user_id }}</template>
            <template #cell-balance="{ row }"><span class="tabular-nums">{{ money(row.balance) }}</span></template>
            <template #cell-status="{ row }"><StatusBadge :status="row.deleted_at ? 'deleted' : row.status" :label="label(row.deleted_at ? 'deleted' : row.status)" class="justify-end md:justify-start" /></template>
            <template #cell-created="{ row }">{{ when(row.created_at) }}</template>
            <template #cell-actions="{ row }">
              <div class="flex flex-wrap gap-1">
                <button type="button" class="btn btn-secondary btn-sm" @click="open(row)">{{ tr('details') }}</button>
                <template v-if="!row.deleted_at">
                  <button type="button" class="btn btn-ghost btn-sm" @click="adjusting = row">{{ tr('adjust') }}</button>
                  <button type="button" class="btn btn-ghost btn-sm" :class="{ 'text-red-700 dark:text-red-300': row.status === 'active' }" @click="changing = row">
                    {{ tr(row.status === 'active' ? 'disable' : 'enable') }}
                  </button>
                </template>
              </div>
            </template>
            <template #empty>{{ tr('noTeamsFound') }}</template>
          </DataTable>
        </template>
        <template #pagination>
          <TeamPager v-if="list" v-model="page" :total="list.total" />
        </template>
      </TablePageLayout>
      <TeamMoney v-if="adjusting" :team="adjusting" action="balance" @saved="saved" @denied="reset" @close="adjusting = undefined" />
      <TeamDialog
        v-if="changing"
        :title="tr(changing.status === 'active' ? 'disable' : 'enable')"
        :submit="tr(changing.status === 'active' ? 'disable' : 'enable')"
        :danger="changing.status === 'active'"
        :busy="busy"
        @close="changing = undefined"
        @confirm="change(changing)"
      >
        <strong>{{ changing.name }} · #{{ changing.id }}</strong>
        <p v-if="changing.status === 'active'">{{ tr('disableHint') }}</p>
      </TeamDialog>
    </div>
  </AppLayout>
</template>
