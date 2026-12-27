<script setup lang="ts">
import { ref } from 'vue'
import DataTable from '@/components/common/DataTable.vue'
import StatusBadge from '@/components/common/StatusBadge.vue'
import Icon from '@/components/icons/Icon.vue'
import {
  teamScope,
  workspace,
  type Member,
  type Role,
  type Team,
  type Invite,
} from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import TeamPager from './TeamPager.vue'
import TeamDialog from './TeamDialog.vue'
import TeamReceipt from './TeamReceipt.vue'
import { when, money, expired, useTeam, useSnapshot, useAction } from './useTeam'
const props = defineProps<{ team: Team; owner?: boolean; admin?: boolean }>()
const emit = defineEmits<{ saved: []; denied: [] }>()
const { tr, label, quota, columns, resultCount } = useTeam()
const scope = teamScope(props.team.id, props.admin),
  api = workspace(props.team.id)
const page = ref(1)
const {
  value: members,
  error,
  reload,
} = useSnapshot(
  async () => (await scope.members()).filter((m) => m.status !== 'removed'),
  [],
  () => emit('denied'),
)
const {
  value: history,
  error: historyError,
  reload: refreshInvites,
} = useSnapshot(
  () => (props.admin ? Promise.resolve(undefined) : api.invitations(page.value)),
  [page],
  () => emit('denied'),
)
const { busy, run } = useAction(() => emit('denied'))
const action = ref<'edit' | 'reset' | 'remove'>('edit'),
  target = ref<Member>(),
  revoking = ref<Invite>()
const inviting = ref(false),
  receipt = ref('')
const defaults = () => ({
  invite_type: 'direct',
  role: 'member' as Role,
  max_uses: 5,
  expires_in_hours: 168,
  invitee_email: '',
})
const draft = ref(defaults())
function select(member: Member, op: typeof action.value) {
  target.value = { ...member }
  action.value = op
}
function apply() {
  if (!target.value) return
  const { user_id, role, status, quota_limit } = target.value
  run(
    () => {
      if (action.value === 'remove') return scope.remove(user_id)
      if (action.value === 'reset') return api.reset(user_id)
      return api.update(user_id, { role, status, quota_limit })
    },
    () => emit('saved'),
  )
}
function invite() {
  const { role, invite_type, invitee_email, max_uses, expires_in_hours } = draft.value
  run(
    () =>
      api.invite({
        role,
        invite_type,
        expires_in_hours,
        ...(invite_type === 'direct' ? { invitee_email } : { max_uses }),
      }),
    (result) => {
      inviting.value = false
      receipt.value = new URL(
        `/teams/invite/${encodeURIComponent(result.token)}`,
        window.location.origin,
      ).href
      if (page.value === 1) void refreshInvites()
      else page.value = 1
    },
  )
}
function revoke(id: number) {
  run(
    () => api.revoke(id),
    () => {
      revoking.value = undefined
      void refreshInvites()
    },
  )
}
function openInvite() {
  draft.value = defaults()
  inviting.value = true
}
</script>

<template>
  <div class="min-w-0 space-y-5">
    <TeamState v-if="!members" :error="error" @retry="reload" />
    <section v-else class="space-y-3">
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h3 class="text-lg font-semibold">{{ tr('member') }}</h3>
          <p class="team-cell-detail tabular-nums">{{ resultCount(members.length) }}</p>
        </div>
        <button v-if="!admin && team.status === 'active'" type="button" class="btn btn-primary" @click="openInvite">
          <Icon name="plus" size="md" aria-hidden="true" />{{ tr('invite') }}
        </button>
      </div>
      <DataTable
        class="team-table"
        :columns="columns(['member', 'role', 'status', 'used', 'joinedAt', ...(!team.deleted_at ? ['actions'] : [])])"
        :data="members"
        row-key="user_id"
      >
        <template #cell-member="{ row }">
          <div class="team-cell-text">
            <strong>{{ row.username || '#' + row.user_id }}</strong>
            <span v-if="row.email" class="team-cell-detail">{{ row.email }}</span>
          </div>
        </template>
        <template #cell-role="{ row }"><span class="badge badge-gray">{{ label(row.role) }}</span></template>
        <template #cell-status="{ row }"><StatusBadge :status="row.status" :label="label(row.status)" class="justify-end md:justify-start" /></template>
        <template #cell-used="{ row }"><span class="tabular-nums">{{ money(row.quota_used) }} / {{ quota(row.quota_limit) }}</span></template>
        <template #cell-joinedAt="{ row }">{{ when(row.joined_at) }}</template>
        <template #cell-actions="{ row }">
          <div v-if="!team.deleted_at && row.role !== 'owner' && (admin || owner || row.role === 'member')" class="flex flex-wrap gap-1">
            <template v-if="!admin">
              <button type="button" class="btn btn-secondary btn-sm" @click="select(row, 'edit')">{{ tr('edit') }}</button>
              <button type="button" class="btn btn-ghost btn-sm" @click="select(row, 'reset')">{{ tr('reset') }}</button>
            </template>
            <button type="button" class="btn btn-ghost btn-sm text-red-700 dark:text-red-300" @click="select(row, 'remove')">{{ tr('remove') }}</button>
          </div>
        </template>
        <template #empty>{{ tr('noMembers') }}</template>
      </DataTable>
    </section>
    <template v-if="!admin">
      <TeamState v-if="!history" :error="historyError" @retry="refreshInvites" />
      <section v-else class="space-y-3">
        <h3 class="text-lg font-semibold">{{ tr('invites') }}</h3>
        <DataTable class="team-table" :columns="columns(['invitation', 'role', 'expires', 'uses', 'status', 'actions'])" :data="history.items ?? []" row-key="id">
          <template #cell-invitation="{ row }"><strong class="team-cell-text">{{ row.invitee_email || tr('link') }}</strong></template>
          <template #cell-role="{ row }"><span class="badge badge-gray">{{ label(row.role) }}</span></template>
          <template #cell-expires="{ row }">{{ when(row.expires_at) }}</template>
          <template #cell-uses="{ row }"><span class="tabular-nums">{{ row.used_count }} / {{ row.max_uses }}</span></template>
          <template #cell-status="{ row }">
            <span class="badge badge-gray">{{ label(row.status === 'pending' && expired(row.expires_at) ? 'expired' : row.status) }}</span>
          </template>
          <template #cell-actions="{ row }">
            <button
              v-if="row.status === 'pending' && !expired(row.expires_at) && (owner || row.role === 'member')"
              type="button"
              class="btn btn-secondary btn-sm"
              @click="revoking = row"
            >{{ tr('revoke') }}</button>
          </template>
          <template #empty>{{ tr('noInvites') }}</template>
        </DataTable>
        <TeamPager v-model="page" :total="history.total" />
      </section>
    </template>
    <TeamDialog
      v-if="inviting"
      :title="tr('invite')" :submit="tr('invite')"
      :busy="busy"
      @close="inviting = false"
      @confirm="invite"
    >
      <label class="input-label min-w-0 space-y-1"
        >{{ tr('kind')
        }}<select v-model="draft.invite_type" class="input">
          <option value="link">{{ tr('link') }}</option>
          <option value="direct">{{ tr('direct') }}</option>
        </select></label
      >
      <label class="input-label min-w-0 space-y-1" v-if="draft.invite_type === 'direct'"
        >{{ tr('email') }}<input v-model.trim="draft.invitee_email" required type="email" class="input"
      /></label>
      <label class="input-label min-w-0 space-y-1" v-else
        >{{ tr('maxUses')
        }}<input v-model.number="draft.max_uses" required type="number" min="1" max="1000" class="input"
      /></label>
      <div class="grid min-w-0 gap-4 sm:grid-cols-2">
        <label class="input-label min-w-0 space-y-1"
          >{{ tr('role')
          }}<select v-model="draft.role" class="input">
            <option value="member">{{ tr('member') }}</option>
            <option v-if="owner" value="admin">{{ tr('admin') }}</option>
          </select></label
        >
        <label class="input-label min-w-0 space-y-1"
          >{{ tr('hours')
          }}<input
            v-model.number="draft.expires_in_hours"
            type="number"
            min="1"
            max="720"
            class="input"
            required
        /></label></div
    ></TeamDialog>
    <TeamReceipt v-if="receipt" :title="tr('link')" :hint="tr('linkReceiptHint')" :value="receipt" @close="receipt = ''" />
    <TeamDialog
      v-if="revoking"
      :title="tr('revoke')" :submit="tr('revoke')"
      :busy="busy"
      danger
      @close="revoking = undefined"
      @confirm="revoke(revoking.id)"
      >{{ revoking.invitee_email || tr('link') }} · {{ label(revoking.role) }} ·
      {{ when(revoking.expires_at) }}</TeamDialog
    >
    <TeamDialog
      v-if="target"
      :title="tr(action)" :submit="tr(action === 'edit' ? 'save' : action)"
      :busy="busy"
      :danger="action !== 'edit'"
      @close="target = undefined"
      @confirm="apply"
    >
      <strong>{{ target.username }} · {{ target.email || `#${target.user_id}` }}</strong>
      <template v-if="action === 'edit'"
        ><label class="input-label min-w-0 space-y-1" v-if="owner"
          >{{ tr('role')
          }}<select v-model="target.role" class="input">
            <option value="member">{{ tr('member') }}</option>
            <option value="admin">{{ tr('admin') }}</option>
          </select></label
        >
        <label class="input-label min-w-0 space-y-1"
          >{{ tr('status')
          }}<select v-model="target.status" class="input">
            <option value="active">{{ tr('active') }}</option>
            <option value="suspended">{{ tr('suspended') }}</option>
          </select></label
        >
        <label class="input-label min-w-0 space-y-1"
          >{{ tr('quota')
          }}<input
            v-model.number="target.quota_limit"
            type="number"
            min="0"
            max="1000000000"
            step="0.00000001"
            required
            class="input" /></label
      ></template>
    </TeamDialog>
  </div>
</template>
