<script setup lang="ts">
import { ref, watch } from 'vue'
import { teamScope, type Team } from '@/api/teamCollaboration'
import { useAuthStore } from '@/stores/auth'
import { money, useTeam, useAction } from './useTeam'
import TeamDialog from './TeamDialog.vue'
const props = defineProps<{ team: Team; action: 'deposit' | 'withdraw' | 'balance' }>()
const emit = defineEmits<{ close: []; saved: []; denied: [] }>()
const { tr } = useTeam()
const { busy, run } = useAction(() => emit('denied'))
const auth = useAuthStore()
const amount = ref<number>(),
  note = ref('')
// Preserve the idempotency reference for an ambiguous retry of the same transfer.
let reference = ''
watch([amount, note], () => {
  reference = ''
})
function save() {
  if (!amount.value) return
  const { team, action } = props
  reference ||= crypto.randomUUID()
  const body = { amount: amount.value, note: note.value, ref_id: reference }
  run(
    () => teamScope(team.id, action === 'balance').money(action, body),
    () => {
      if (action !== 'balance') void auth.refreshUser().catch(() => {})
      emit('saved')
    },
  )
}
</script>
<template>
  <TeamDialog
    :title="tr(action === 'balance' ? 'adjust' : action)"
    :submit="tr(action === 'balance' ? 'adjust' : action)"
    :busy="busy"
    :disabled="!amount"
    @close="emit('close')"
    @confirm="save"
  >
    <div class="team-surface flex flex-wrap items-center justify-between gap-3">
      <strong>{{ team.name }}</strong
      ><span>{{ tr('balance') }} · {{ money(team.balance) }}</span>
    </div>
    <p v-if="action === 'balance'" class="text-sm text-gray-600 dark:text-gray-400">{{ tr('adjustHint') }}</p>
    <label class="input-label min-w-0 space-y-1"
      >{{ tr('amount')
      }}<input
        v-model.number="amount"
        type="number"
        class="input"
        :disabled="busy"
        step="0.00000001"
        :min="action === 'balance' ? -1e9 : 0.00000001"
        max="1000000000"
        required
    /></label>
    <label class="input-label min-w-0 space-y-1"
      >{{ tr('note')
      }}<input v-model.trim="note" :disabled="busy" maxlength="200" class="input" /></label
  ></TeamDialog>
</template>
