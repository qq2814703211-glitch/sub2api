<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import { teamScope, workspace, type Team, type Settings, type Member } from '@/api/teamCollaboration'
import TeamFields from './TeamFields.vue'
import TeamDialog from './TeamDialog.vue'
import { useTeam, useAction } from './useTeam'
const props = defineProps<{ team: Team; owner?: boolean; manager?: boolean; admin?: boolean }>()
const emit = defineEmits<{ saved: []; denied: [] }>()
const router = useRouter(),
  auth = useAuthStore()
const { tr } = useTeam()
const { busy, run } = useAction(() => emit('denied'))
const scope = teamScope(props.team.id, props.admin),
  api = workspace(props.team.id)
const form = ref<Settings>({ ...props.team })
const action = ref<'leave' | 'dissolve' | 'transfer'>(),
  confirmation = ref(''),
  target = ref<number>()
const eligible = ref<Member[]>([])
const blocked = computed(
  () => !!props.team.balance || !!props.team.frozen_balance || props.team.status !== 'active',
)
function save() {
  const {
    name,
    description,
    max_members,
    max_api_keys,
    allow_member_key_creation,
    daily_limit_usd,
    monthly_limit_usd,
  } = form.value
  const common = { name, allow_member_key_creation }
  const daily = typeof daily_limit_usd === 'number',
    monthly = typeof monthly_limit_usd === 'number'
  const fields = props.admin
    ? { ...common, max_api_keys }
    : !props.owner
      ? { ...common, description }
      : {
          ...common,
          description,
          max_members,
          max_api_keys,
          daily_limit_usd: daily ? daily_limit_usd : undefined,
          clear_daily_limit: !daily,
          monthly_limit_usd: monthly ? monthly_limit_usd : undefined,
          clear_monthly_limit: !monthly,
        }
  run(
    () => scope.save(fields),
    () => emit('saved'),
  )
}
function transfer() {
  run(scope.members, (rows) => {
    eligible.value = rows.filter((m) => m.role !== 'owner' && m.status === 'active')
    target.value = undefined
    action.value = 'transfer'
  })
}
function confirm() {
  if (action.value === 'transfer' && target.value) {
    const user = target.value
    run(
      () => api.transfer(user),
      () => emit('saved'),
    )
  } else if (action.value === 'leave' || action.value === 'dissolve') {
    run(action.value === 'leave' ? api.leave : scope.dissolve, () => {
      if (props.admin) emit('saved')
      else {
        void auth.refreshUser().catch(() => {})
        void router.replace('/teams')
      }
    })
  }
}
function openExit() {
  confirmation.value = ''
  action.value = props.owner || props.admin ? 'dissolve' : 'leave'
}
</script>

<template>
  <div class="min-w-0 space-y-5">
    <form v-if="manager || admin" class="card space-y-4 p-4 sm:p-5" @submit.prevent="save">
      <h3 class="text-lg font-semibold">{{ tr('teamSettings') }}</h3>
      <TeamFields v-model="form" :admin="admin" :owner="owner" />
      <div class="flex flex-wrap justify-end gap-2">
        <button class="btn btn-primary" :disabled="busy || !form.name">{{ tr('save') }}</button>
      </div>
    </form>
    <section class="card space-y-4 p-4 sm:p-5">
      <div v-if="owner" class="team-surface flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 class="font-semibold">{{ tr('transfer') }}</h3>
          <small v-if="blocked" class="team-cell-detail">{{ tr('transferHint') }}</small>
        </div>
        <button class="btn btn-secondary" :disabled="busy || blocked" @click="transfer">
          {{ tr('transfer') }}
        </button>
      </div>
      <div class="team-surface flex flex-wrap items-center justify-between gap-3">
        <p class="text-sm text-gray-600 dark:text-gray-400">{{ tr(owner || admin ? 'dissolveHint' : 'leaveHint') }}</p>
        <button class="btn btn-secondary text-red-700 dark:text-red-300" :disabled="busy" @click="openExit">
          {{ tr(owner || admin ? 'dissolve' : 'leave') }}
        </button>
      </div>
    </section>
    <TeamDialog
      v-if="action"
      :title="tr(action)"
      :submit="tr(action)"
      :busy="busy"
      danger
      :disabled="action === 'transfer' ? !target : action === 'dissolve' && confirmation !== team.name"
      @close="action = undefined"
      @confirm="confirm"
    >
      <strong>{{ team.name }}</strong>
      <template v-if="action === 'transfer'"
        ><label class="input-label min-w-0 space-y-1" v-if="eligible.length"
          >{{ tr('target')
          }}<select v-model="target" required class="input">
            <option v-for="m in eligible" :key="m.user_id" :value="m.user_id">
              {{ m.username }} · {{ m.email || m.user_id }}
            </option>
          </select></label
        >
        <p v-else>{{ tr('none') }}</p></template
      >
      <template v-else-if="action === 'dissolve'"
        ><p>{{ tr('dissolveHint') }}</p>
        <label class="input-label min-w-0 space-y-1">{{ tr('match') }}<input v-model="confirmation" class="input" required /></label
      ></template>
      <p v-else>{{ tr('leaveHint') }}</p>
    </TeamDialog>
  </div>
</template>
