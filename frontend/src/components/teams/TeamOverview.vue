<script setup lang="ts">
import { teamScope, workspace, type Detail } from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import TeamUsage from './TeamUsage.vue'
import { money, useTeam, useSnapshot } from './useTeam'
const props = defineProps<{ team: Detail; manager: boolean }>()
const emit = defineEmits<{ denied: [] }>()
const { tr, quota } = useTeam()
const {
  value: data,
  error,
  reload,
} = useSnapshot(
  async () => {
    const [usage, keys] = await Promise.all([
      teamScope(props.team.id).usage(),
      workspace(props.team.id).keys(1),
    ])
    return { usage, keys: keys.total }
  },
  [],
  () => emit('denied'),
)
</script>
<template>
  <div class="space-y-5">
    <dl class="card grid grid-cols-2 gap-x-4 gap-y-3 p-4 md:grid-cols-4">
      <div v-if="manager" class="team-surface">
        <dt class="team-cell-detail">{{ tr('balance') }}</dt>
        <dd class="text-lg font-semibold tabular-nums">{{ money(team.balance) }}</dd>
        <dd class="team-cell-detail">{{ tr('frozen') }} {{ money(team.frozen_balance) }}</dd>
      </div>
      <div v-else class="team-surface">
        <dt class="team-cell-detail">{{ tr('personal') }}</dt>
        <dd class="text-lg font-semibold tabular-nums">{{ quota(team.my_quota_limit) }}</dd>
        <dd class="team-cell-detail">{{ tr('spent') }} {{ money(team.my_quota_used) }}</dd>
      </div>
      <div class="team-surface">
        <dt class="team-cell-detail">{{ tr('count') }}</dt>
        <dd class="text-lg font-semibold tabular-nums">{{ team.member_count }} / {{ team.max_members }}</dd>
      </div>
      <div class="team-surface">
        <dt class="team-cell-detail">{{ tr('keyCount') }}</dt>
        <dd class="text-lg font-semibold tabular-nums">
          {{ data?.keys ?? '—' }}<template v-if="manager"> / {{ team.max_api_keys }}</template>
        </dd>
        <dd class="team-cell-detail">{{ tr(team.allow_member_key_creation ? 'allow' : 'restricted') }}</dd>
      </div>
      <div class="team-surface">
        <dt class="team-cell-detail">{{ tr('spend') }}</dt>
        <dd class="text-lg font-semibold tabular-nums">{{ money(data?.usage.actual_cost) }}</dd>
        <dd class="team-cell-detail">{{ tr('requests') }} {{ data?.usage.requests ?? '—' }}</dd>
      </div>
    </dl>
    <TeamUsage v-if="data" :id="team.id" :summary="data.usage" :personal="!manager" />
    <TeamState v-else :error="error" @retry="reload" />
  </div>
</template>
