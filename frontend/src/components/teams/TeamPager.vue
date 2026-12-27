<script setup lang="ts">
import { pageSize } from '@/api/teamCollaboration'
import { useTeam } from './useTeam'
const page = defineModel<number>({ required: true })
defineProps<{ total: number }>()
const { tr } = useTeam()
</script>
<template>
  <div v-if="total > pageSize || page > 1" class="line spread">
    <button class="btn btn-secondary" :disabled="page === 1" @click="page--">{{ tr('prev') }}</button>
    <span>{{ page }} / {{ Math.max(1, Math.ceil(total / pageSize)) }}</span>
    <button class="btn btn-secondary" :disabled="page * pageSize >= total" @click="page++">
      {{ tr('next') }}
    </button>
  </div>
</template>
