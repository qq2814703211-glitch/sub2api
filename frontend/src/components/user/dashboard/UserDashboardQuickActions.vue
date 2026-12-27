<template>
  <nav class="grid grid-cols-2 gap-2 sm:flex sm:flex-wrap" :aria-label="t('dashboard.quickActions')">
    <RouterLink v-for="item in items" :key="item.label" :to="item.to"
      class="btn btn-secondary min-h-11 min-w-0 gap-2 whitespace-normal text-center text-sm max-sm:gap-1 max-sm:px-2 max-sm:text-[13px]">
      <Icon :name="item.icon" size="sm" class="shrink-0" />{{ t(item.label) }}
    </RouterLink>
  </nav>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import Icon from '@/components/icons/Icon.vue'
import { useBatchImageAccess } from '@/composables/useBatchImageAccess'

const props = defineProps<{ range: { start_date: string; end_date: string; granularity: string } }>()
const auth = useAuthStore()
const { t } = useI18n()
const { refreshBatchImageAccess } = useBatchImageAccess()
const batchAllowed = ref(false)
// Do not paint the previous session's cached capability while this user's keys load.
watch([() => auth.user?.id, () => auth.isSimpleMode], async ([id, simple], _, onCleanup) => {
  batchAllowed.value = false
  if (simple || id == null) return
  let active = true
  onCleanup(() => { active = false })
  const allowed = await refreshBatchImageAccess(true)
  if (active) batchAllowed.value = allowed
}, { immediate: true })

const items = computed(() => {
  const keys = { label: 'dashboard.createApiKey', to: '/keys', icon: 'key' } as const
  if (auth.isSimpleMode) return [keys]
  return [
    keys,
    { label: 'dashboard.viewUsage', to: { path: '/usage', query: props.range }, icon: 'chart' },
    ...(batchAllowed.value ? [{ label: 'dashboard.batchImageAgent', to: '/batch-image', icon: 'sparkles' } as const] : []),
    { label: 'dashboard.redeemCode', to: '/redeem', icon: 'gift' }
  ] as const
})
</script>
