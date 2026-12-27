<script setup lang="ts">
import DataTable from '@/components/common/DataTable.vue'
import { workspace } from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import { useTeam, useSnapshot, when } from './useTeam'

const props = defineProps<{ id: number }>()
const emit = defineEmits<{ denied: [] }>()
const { tr, label, columns, resultCount } = useTeam()
const { value: members, error, reload } = useSnapshot(
  () => workspace(props.id).directory(),
  [() => props.id],
  () => emit('denied'),
)
</script>

<template>
  <section class="space-y-3">
    <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
      <h3 class="text-lg font-semibold">{{ tr('directory') }}</h3>
      <p v-if="members" class="team-cell-detail tabular-nums">{{ resultCount(members.length) }}</p>
    </div>
    <TeamState v-if="!members" :error="error" @retry="reload" />
    <DataTable
      v-else
      class="team-table"
      :columns="columns(['member', 'role', 'joinedAt'])"
      :data="members"
      row-key="user_id"
    >
      <template #cell-member="{ row }">
        <span class="team-cell-text font-medium">{{ row.username || `#${row.user_id}` }}</span>
      </template>
      <template #cell-role="{ row }"><span class="badge badge-gray">{{ label(row.role) }}</span></template>
      <template #cell-joinedAt="{ row }">{{ when(row.joined_at) }}</template>
      <template #empty>{{ tr('noMembers') }}</template>
    </DataTable>
  </section>
</template>
