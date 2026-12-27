<script setup lang="ts">
import { ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import DataTable from '@/components/common/DataTable.vue'
import EmptyState from '@/components/common/EmptyState.vue'
import StatusBadge from '@/components/common/StatusBadge.vue'
import Icon from '@/components/icons/Icon.vue'
import TeamDialog from '@/components/teams/TeamDialog.vue'
import TeamFields from '@/components/teams/TeamFields.vue'
import TeamState from '@/components/teams/TeamState.vue'
import { money, when, useTeam, useSnapshot, useAction } from '@/components/teams/useTeam'
import { teams, type Settings, type Invite } from '@/api/teamCollaboration'
import { useAuthStore } from '@/stores/auth'
const router = useRouter(),
  auth = useAuthStore()
const { tr, label, quota, columns } = useTeam()
const {
  value: data,
  reload,
  error,
  loading,
} = useSnapshot(async () => {
  const [mine, inbox] = await Promise.all([teams.mine(), teams.inbox()])
  return { mine, inbox }
})
const { busy, run } = useAction(reload)
const draft = ref<Settings>()
watch(
  () => auth.user?.id,
  () => (draft.value = undefined),
  { flush: 'sync' },
)
function teamPath(id: number) {
  return '/teams/' + id
}
function create() {
  draft.value = {
    name: '',
    description: '',
    max_members: 20,
    max_api_keys: 50,
    allow_member_key_creation: true,
  }
}
function save() {
  const form = draft.value
  if (!form?.name) return
  run(
    () =>
      teams.create({
        ...form,
        daily_limit_usd: typeof form.daily_limit_usd === 'number' ? form.daily_limit_usd : undefined,
        monthly_limit_usd:
          typeof form.monthly_limit_usd === 'number' ? form.monthly_limit_usd : undefined,
      }),
    (created) => {
      draft.value = undefined
      void router.push(teamPath(created.id))
    },
  )
}
function reply(inv: Invite, action: 'accept' | 'decline') {
  run(
    () => teams.respond(inv.id, action),
    () => (action === 'accept' ? router.push(teamPath(inv.team_id)) : reload()),
    reload,
  )
}
</script>

<template>
  <AppLayout>
    <div class="team-ui min-w-0 space-y-6">
      <section v-if="data?.inbox.length" class="card" aria-labelledby="team-inbox-heading">
        <h2 id="team-inbox-heading" class="card-header text-lg font-semibold">{{ tr('inbox') }}</h2>
        <ul class="divide-y dark:divide-dark-800">
          <li v-for="inv in data.inbox" :key="inv.id" class="team-surface flex flex-wrap items-center justify-between gap-3 px-4 py-3 sm:px-5">
            <div class="min-w-0">
              <div class="flex flex-wrap items-center gap-2">
                <strong>{{ inv.team_name }}</strong>
                <span class="badge badge-gray">{{ label(inv.role) }}</span>
              </div>
              <p class="mt-1 text-sm text-gray-600 dark:text-gray-400">
                <span v-if="inv.inviter_name">{{ tr('inviter') }} {{ inv.inviter_name }} · </span>{{ tr('expires') }} {{ when(inv.expires_at) }}
              </p>
            </div>
            <div class="flex flex-wrap gap-2">
              <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="reply(inv, 'decline')">{{ tr('decline') }}</button>
              <button type="button" class="btn btn-primary btn-sm" :disabled="busy" @click="reply(inv, 'accept')">{{ tr('accept') }}</button>
            </div>
          </li>
        </ul>
      </section>
      <TablePageLayout class="!h-auto">
        <template #filters>
          <div class="flex flex-wrap items-center justify-between gap-3">
            <h2 class="text-lg font-semibold">{{ tr('myTeams') }}</h2>
            <div class="flex flex-wrap gap-2">
              <button type="button" class="btn btn-secondary btn-icon" :aria-label="tr('refresh')" :title="tr('refresh')" :disabled="loading || busy" @click="reload">
                <Icon name="refresh" size="md" aria-hidden="true" />
              </button>
              <button v-if="data?.mine.length" type="button" class="btn btn-primary" @click="create">
                <Icon name="plus" size="md" aria-hidden="true" />{{ tr('create') }}
              </button>
            </div>
          </div>
        </template>
        <template #table>
          <TeamState v-if="!data" :error="error" @retry="reload" />
          <DataTable
            v-else-if="data.mine.length"
            class="team-table"
            :columns="columns(['name', 'role', 'status', 'count', 'resources', 'actions'])"
            :data="data.mine"
            row-key="id"
          >
            <template #cell-name="{ row }">
              <div class="team-cell-text">
                <RouterLink class="font-semibold text-primary-800 hover:underline dark:text-primary-300" :to="teamPath(row.id)">{{ row.name }}</RouterLink>
                <span v-if="row.description" class="team-cell-detail line-clamp-2">{{ row.description }}</span>
              </div>
            </template>
            <template #cell-role="{ row }"><span class="badge badge-gray">{{ label(row.my_role) }}</span></template>
            <template #cell-status="{ row }"><StatusBadge :status="row.status" :label="label(row.status)" class="justify-end md:justify-start" /></template>
            <template #cell-count="{ row }"><span class="tabular-nums">{{ row.member_count }}</span></template>
            <template #cell-resources="{ row }">
              <div class="team-cell-text tabular-nums">
                <span v-if="row.balance != null">{{ tr('balance') }} <strong>{{ money(row.balance) }}</strong></span>
                <template v-else>
                  <span>{{ tr('personal') }} <strong>{{ quota(row.my_quota_limit) }}</strong></span>
                  <span class="team-cell-detail">{{ tr('spent') }} {{ money(row.my_quota_used) }}</span>
                </template>
                <span class="team-cell-detail">{{ tr(row.allow_member_key_creation ? 'allow' : 'restricted') }}</span>
              </div>
            </template>
            <template #cell-actions="{ row }">
              <RouterLink class="btn btn-secondary btn-sm" :to="teamPath(row.id)">{{ tr('open') }}<Icon name="chevronRight" size="sm" aria-hidden="true" /></RouterLink>
            </template>
          </DataTable>
          <EmptyState v-else :title="tr('empty')" :description="tr('emptyHint')" :action-text="tr('create')" @action="create" />
        </template>
      </TablePageLayout>
      <TeamDialog
        v-if="draft"
        :title="tr('create')"
        :submit="tr('create')"
        :busy="busy"
        :disabled="!draft.name"
        @close="draft = undefined"
        @confirm="save"
      >
        <TeamFields v-model="draft" owner />
      </TeamDialog>
    </div>
  </AppLayout>
</template>
