<template>
  <span
    v-if="enabled === true"
    class="badge badge-warning shrink-0 whitespace-nowrap"
    data-test="credit-badge"
  >
    {{ label }}
  </span>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { formatCreditLimit } from '@/utils/format'

const props = defineProps<{
  enabled?: boolean | null
  limit?: number | null
}>()

const { t } = useI18n()

const label = computed(() => {
  const limit = Number(props.limit ?? 0)
  if (!Number.isFinite(limit) || limit <= 0) {
    return t('admin.users.credit.badgeUnlimited')
  }
  return t('admin.users.credit.badgeLimited', { limit: formatCreditLimit(limit) })
})
</script>
