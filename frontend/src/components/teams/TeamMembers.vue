<script setup lang="ts">
import { ref } from 'vue'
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
const { tr, label, quota } = useTeam()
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
  <div class="stack">
    <TeamState v-if="!members" :error="error" @retry="reload" />
    <section v-else class="panel stack">
      <div class="line spread">
        <h3>{{ tr('member') }} · {{ members.length }}</h3>
        <button v-if="!admin && team.status === 'active'" class="btn btn-primary" @click="openInvite">
          {{ tr('invite') }}
        </button>
      </div>
      <div v-if="members.length" class="scroller" tabindex="0">
        <table class="mobile">
          <thead>
            <tr>
              <th v-for="key in ['member', 'role', 'used', 'joinedAt', 'action']" :key="key">
                {{ tr(key) }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="m in members" :key="m.user_id">
              <td class="wrap">
                <div>
                  <strong>{{ m.username || `#${m.user_id}` }}</strong
                  ><small>{{ m.email }}</small>
                </div>
              </td>
              <td :data-label="tr('role')">
                <div>
                  {{ label(m.role) }}<small>{{ label(m.status) }}</small>
                </div>
              </td>
              <td :data-label="tr('used')">{{ money(m.quota_used) }} / {{ quota(m.quota_limit) }}</td>
              <td :data-label="tr('joinedAt')">{{ when(m.joined_at) }}</td>
              <td class="wrap">
                <div
                  v-if="
                    !team.deleted_at && m.role !== 'owner' && (admin || owner || m.role === 'member')
                  "
                  class="line"
                >
                  <template v-if="!admin"
                    ><button class="btn btn-secondary" @click="select(m, 'edit')">
                      {{ tr('edit') }}</button
                    ><button class="btn btn-ghost" @click="select(m, 'reset')">
                      {{ tr('reset') }}
                    </button></template
                  ><button class="btn btn-ghost warn" @click="select(m, 'remove')">
                    {{ tr('remove') }}
                  </button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else>{{ tr('none') }}</p>
    </section>
    <template v-if="!admin">
      <TeamState v-if="!history" :error="historyError" @retry="refreshInvites" />
      <section v-else class="panel stack">
        <h3>{{ tr('invites') }}</h3>
        <div v-for="inv in history.items" :key="inv.id" class="line spread">
          <div>
            <strong>{{ inv.invitee_email || tr('link') }}</strong> · {{ label(inv.role)
            }}<small
              >{{ tr('expires') }} · {{ when(inv.expires_at) }} · {{ tr('uses') }} {{ inv.used_count }} /
              {{ inv.max_uses }}</small
            >
          </div>
          <div class="line">
            <span class="chip">{{
              label(inv.status === 'pending' && expired(inv.expires_at) ? 'expired' : inv.status)
            }}</span
            ><button
              v-if="
                inv.status === 'pending' && !expired(inv.expires_at) && (owner || inv.role === 'member')
              "
              class="btn btn-secondary"
              @click="revoking = inv"
            >
              {{ tr('revoke') }}
            </button>
          </div>
        </div>
        <p v-if="!history.items?.length" class="quiet">{{ tr('none') }}</p>
        <TeamPager v-model="page" :total="history.total" />
      </section>
    </template>
    <TeamDialog
      v-if="inviting"
      :title="tr('invite')"
      :busy="busy"
      @close="inviting = false"
      @confirm="invite"
    >
      <label
        >{{ tr('kind')
        }}<select v-model="draft.invite_type" class="input">
          <option value="link">{{ tr('link') }}</option>
          <option value="direct">{{ tr('direct') }}</option>
        </select></label
      >
      <label v-if="draft.invite_type === 'direct'"
        >{{ tr('email') }}<input v-model.trim="draft.invitee_email" required type="email" class="input"
      /></label>
      <label v-else
        >{{ tr('maxUses')
        }}<input v-model.number="draft.max_uses" required type="number" min="1" max="1000" class="input"
      /></label>
      <div class="duo">
        <label
          >{{ tr('role')
          }}<select v-model="draft.role" class="input">
            <option value="member">{{ tr('member') }}</option>
            <option v-if="owner" value="admin">{{ tr('admin') }}</option>
          </select></label
        >
        <label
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
    <TeamReceipt v-if="receipt" :title="tr('link')" :value="receipt" @close="receipt = ''" />
    <TeamDialog
      v-if="revoking"
      :title="tr('revoke')"
      :busy="busy"
      danger
      @close="revoking = undefined"
      @confirm="revoke(revoking.id)"
      >{{ revoking.invitee_email || tr('link') }} · {{ label(revoking.role) }} ·
      {{ when(revoking.expires_at) }}</TeamDialog
    >
    <TeamDialog
      v-if="target"
      :title="tr(action)"
      :busy="busy"
      :danger="action !== 'edit'"
      @close="target = undefined"
      @confirm="apply"
    >
      <strong>{{ target.username }} · {{ target.email || `#${target.user_id}` }}</strong>
      <template v-if="action === 'edit'"
        ><label v-if="owner"
          >{{ tr('role')
          }}<select v-model="target.role" class="input">
            <option value="member">{{ tr('member') }}</option>
            <option value="admin">{{ tr('admin') }}</option>
          </select></label
        >
        <label
          >{{ tr('status')
          }}<select v-model="target.status" class="input">
            <option value="active">{{ tr('active') }}</option>
            <option value="suspended">{{ tr('suspended') }}</option>
          </select></label
        >
        <label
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
