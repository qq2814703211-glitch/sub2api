<script setup lang="ts">
import { ref } from 'vue'
import { teamScope, type Team } from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import TeamPager from './TeamPager.vue'
import TeamMoney from './TeamMoney.vue'
import { useTeam, useSnapshot, money, when } from './useTeam'
const props = defineProps<{ team: Team; admin?: boolean; owner?: boolean }>()
const emit = defineEmits<{ denied: []; saved: [] }>()
const { tr, label } = useTeam()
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
  <div class="stack">
    <div v-if="!admin" class="panel line spread">
      <div>
        <span class="quiet">{{ tr('balance') }}</span
        ><strong class="figure">{{ money(team.balance) }}</strong
        ><small>{{ tr('frozen') }} · {{ money(team.frozen_balance) }}</small>
      </div>
      <div class="line">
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
    <section v-else class="panel stack">
      <h3>{{ tr('billing') }}</h3>
      <div v-if="ledger.items?.length" class="scroller" tabindex="0">
        <table class="mobile">
          <thead>
            <tr>
              <th v-for="key in ['time', 'action', 'actor', 'amount', 'after', 'note']" :key="key">
                {{ tr(key) }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in ledger.items" :key="row.id">
              <td class="wrap">
                <div>
                  {{ when(row.created_at) }}<small :title="tr('ref')">{{ row.ref_id }}</small>
                </div>
              </td>
              <td :data-label="tr('action')">{{ label(row.action) }}</td>
              <td class="wrap" :data-label="tr('actor')">
                {{ row.actor_username || `#${row.actor_user_id}` }}
              </td>
              <td :data-label="tr('amount')">{{ money(row.amount) }}</td>
              <td :data-label="tr('after')">{{ money(row.team_balance_after) }}</td>
              <td class="wrap" :data-label="tr('note')">{{ row.note || '—' }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else class="quiet">{{ tr('none') }}</p>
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
