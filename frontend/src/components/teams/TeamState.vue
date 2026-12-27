<script setup lang="ts">
import { useTeam } from './useTeam'
defineProps<{ error: string }>()
defineEmits<{ retry: [] }>()
const { tr } = useTeam()
</script>
<template>
  <div class="panel blank" role="status">
    <template v-if="error"
      ><p>{{ error }}</p>
      <button class="btn btn-secondary" data-testid="team-retry" @click="$emit('retry')">
        {{ tr('retry') }}
      </button></template
    ><template v-else>{{ tr('loading') }}</template>
  </div>
</template>
