<script setup lang="ts">
import { teamScope, workspace, type Detail } from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import TeamUsage from './TeamUsage.vue'
import { money, useTeam, useSnapshot } from './useTeam'
const props = defineProps<{ team: Detail; manager: boolean }>()
const emit = defineEmits<{ denied: []; select: [tab: string] }>()
const { tr, quota, label } = useTeam()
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
  <div class="stack">
    <div class="stats">
      <div v-if="manager" class="panel">
        {{ tr('balance') }}<strong class="figure">{{ money(team.balance) }}</strong
        ><small>{{ tr('frozen') }} · {{ money(team.frozen_balance) }}</small>
      </div>
      <div v-else class="panel">
        {{ tr('personal') }}<strong class="figure">{{ quota(team.my_quota_limit) }}</strong
        ><small>{{ tr('spent') }} · {{ money(team.my_quota_used) }}</small>
      </div>
      <div class="panel">
        {{ tr('count') }}<strong class="figure">{{ team.member_count }} / {{ team.max_members }}</strong
        ><small>{{ label(team.my_role) }}</small>
      </div>
      <div class="panel">
        {{ tr('keyCount')
        }}<strong class="figure"
          >{{ data?.keys ?? '—' }}<template v-if="manager"> / {{ team.max_api_keys }}</template></strong
        ><small>{{ tr(team.allow_member_key_creation ? 'allow' : 'restricted') }}</small>
      </div>
      <div class="panel">
        {{ tr('spend') }}<strong class="figure">{{ money(data?.usage.actual_cost) }}</strong
        ><small>{{ tr('requests') }} · {{ data?.usage.requests ?? '—' }}</small>
      </div>
    </div>
    <section class="panel stack">
      <h3>{{ tr('quick') }}</h3>
      <div class="line">
        <button
          v-for="key in manager ? ['members', 'keys', 'usage', 'billing'] : ['keys', 'usage']"
          :key="key"
          class="btn btn-secondary"
          @click="emit('select', key)"
        >
          {{ tr(key) }}
        </button>
      </div>
    </section>
    <TeamUsage v-if="data" :id="team.id" :summary="data.usage" :personal="!manager" /><TeamState
      v-else
      :error="error"
      @retry="reload"
    />
  </div>
</template>
