<script setup lang="ts">
import { workspace } from '@/api/teamCollaboration'
import TeamState from './TeamState.vue'
import { useTeam, useSnapshot, when } from './useTeam'

const props = defineProps<{ id: number }>()
const emit = defineEmits<{ denied: [] }>()
const { tr, label } = useTeam()
const { value: members, error, reload } = useSnapshot(
  () => workspace(props.id).directory(),
  [() => props.id],
  () => emit('denied'),
)
</script>

<template>
  <TeamState v-if="!members" :error="error" @retry="reload" />
  <section v-else class="panel stack">
    <h3>{{ tr('directory') }} · {{ members.length }}</h3>
    <div v-if="members.length" class="scroller" tabindex="0">
      <table class="mobile">
        <thead>
          <tr>
            <th v-for="key in ['member', 'role', 'joinedAt']" :key="key">{{ tr(key) }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="member in members" :key="member.user_id">
            <td class="wrap">{{ member.username || `#${member.user_id}` }}</td>
            <td :data-label="tr('role')">{{ label(member.role) }}</td>
            <td :data-label="tr('joinedAt')">{{ when(member.joined_at) }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <p v-else class="quiet">{{ tr('none') }}</p>
  </section>
</template>
