<script setup lang="ts">
import { ref } from 'vue'
import DataTable from '@/components/common/DataTable.vue'
import { teamScope, type Team } from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import TeamPager from './TeamPager.vue'
import TeamMoney from './TeamMoney.vue'
import { useTeam, useSnapshot, money, when } from './useTeam'
const props = defineProps<{ team: Team; admin?: boolean; owner?: boolean }>()
const emit = defineEmits<{ denied: []; saved: [] }>()
const { tr, label, columns } = useTeam()
const page = ref(1),
  action = ref<'deposit' | 'withdraw'>()
const {
  value: ledger,
  error,
  reload,
} = useSnapshot(
  () => teamScope(props.team.id, props.admin).ledger(page.value),
  [page],
  () => emit('denied'),
)
</script>
<template>
  <div class="min-w-0 space-y-5">
    <div v-if="!admin" class="card flex flex-wrap items-center justify-between gap-3 p-4 sm:p-5">
      <div>
        <span class="text-sm text-gray-600 dark:text-gray-400">{{ tr('balance') }}</span
        ><strong class="block text-lg font-semibold tabular-nums">{{ money(team.balance) }}</strong
        ><small class="team-cell-detail">{{ tr('frozen') }} {{ money(team.frozen_balance) }}</small>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button
          v-if="team.status === 'active' || (owner && (team.balance ?? 0) < 0)"
          class="btn btn-primary"
          @click="action = 'deposit'"
        >
          {{ tr('deposit') }}
        </button>
        <button v-if="owner" class="btn btn-secondary" @click="action = 'withdraw'">
          {{ tr('withdraw') }}
        </button>
      </div>
    </div>
    <TeamState v-if="!ledger" :error="error" @retry="reload" />
    <section v-else class="space-y-3">
      <h3 class="text-lg font-semibold">{{ tr('ledger') }}</h3>
      <DataTable
        class="team-table"
        :columns="columns(['time', 'action', 'actor', 'amount', 'after', 'note'])"
        :data="ledger.items ?? []"
        row-key="id"
      >
        <template #cell-time="{ row }">
          <div class="team-cell-text tabular-nums">
            {{ when(row.created_at) }}<code class="team-cell-detail" :title="tr('ref')">{{ row.ref_id }}</code>
          </div>
        </template>
        <template #cell-action="{ row }">{{ label(row.action) }}</template>
        <template #cell-actor="{ row }"><span class="team-cell-text">{{ row.actor_username || '#' + row.actor_user_id }}</span></template>
        <template #cell-amount="{ row }"><span class="tabular-nums">{{ money(row.amount) }}</span></template>
        <template #cell-after="{ row }"><span class="tabular-nums">{{ money(row.team_balance_after) }}</span></template>
        <template #cell-note="{ row }"><span class="team-cell-text">{{ row.note || '—' }}</span></template>
        <template #empty>{{ tr('noLedger') }}</template>
      </DataTable>
      <TeamPager v-model="page" :total="ledger.total" />
    </section>
    <TeamMoney
      v-if="action"
      :team="team"
      :action="action"
      @close="action = undefined"
      @saved="emit('saved')"
      @denied="emit('denied')"
    />
  </div>
</template>
