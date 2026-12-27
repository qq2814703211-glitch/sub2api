<script setup lang="ts">
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import Icon from '@/components/icons/Icon.vue'
import { useTeam } from './useTeam'

defineProps<{ error: string }>()
defineEmits<{ retry: [] }>()
const { tr } = useTeam()
</script>

<template>
  <div class="flex min-h-40 flex-col items-center justify-center gap-3 px-4 py-8 text-center">
    <template v-if="error">
      <Icon name="exclamationCircle" size="lg" class="text-red-700 dark:text-red-300" aria-hidden="true" />
      <p role="alert" class="text-sm text-gray-700 dark:text-gray-300">{{ error }}</p>
      <button type="button" class="btn btn-secondary" data-testid="team-retry" @click="$emit('retry')">
        {{ tr('retry') }}
      </button>
    </template>
    <LoadingSpinner v-else class="motion-reduce:animate-none" />
  </div>
</template>
