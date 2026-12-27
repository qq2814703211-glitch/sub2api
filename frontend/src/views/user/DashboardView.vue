<template>
  <AppLayout>
    <section class="user-dashboard flex min-w-0 flex-col gap-4 sm:gap-6" :aria-label="t('dashboard.title')">
      <DashboardToolbar v-model:start-date="startDate" v-model:end-date="endDate" v-model:granularity="granularity"
        :refreshing="stats.loading || charts.loading" @refresh="refreshAll" />
      <div v-for="issue in failures" :key="issue.label" role="alert"
        class="card flex flex-wrap items-center justify-between gap-2 px-4 py-2 text-sm text-red-800 dark:text-red-200">
        {{ t(issue.label) }}
        <button type="button" class="btn btn-secondary min-h-11" @click="issue.section.load()">{{ t('dashboard.retry') }}</button>
      </div>
      <div v-if="stats.loading && !stats.data" data-testid="dashboard-skeleton" role="status" :aria-label="t('common.loading')"
        class="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <div v-for="n in 8" :key="n" class="card h-28 animate-pulse motion-reduce:animate-none" />
      </div>
      <UserDashboardStats v-if="stats.data" :stats="stats.data" :trend="charts.data ? charts.data.trend ?? [] : undefined"
        :is-simple="authStore.isSimpleMode" section="summary" />
      <UserDashboardQuickActions :range="windowParams" />
      <div v-if="charts.loading && !charts.data" class="card h-64 animate-pulse motion-reduce:animate-none"
        role="status" :aria-label="t('common.loading')" />
      <template v-if="charts.data">
        <UserDashboardCharts :trend="charts.data.trend ?? []" :simple="authStore.isSimpleMode" />
        <UserDashboardModels :models="charts.data.models ?? []" :range="windowParams" :simple="authStore.isSimpleMode" />
      </template>
      <div v-if="!authStore.isSimpleMode" class="card divide-y divide-gray-200 dark:divide-dark-700">
        <div v-for="fold in folds" :key="fold.id">
          <button type="button" :aria-expanded="open[fold.id]" :aria-controls="`dashboard-${fold.id}`"
            class="flex min-h-12 w-full items-center justify-between px-4 text-left text-sm font-medium text-gray-900 dark:text-white"
            @click="toggle(fold)">
            {{ t(fold.label) }}
            <Icon name="chevronDown" size="sm" :class="{ 'rotate-180': open[fold.id] }" />
          </button>
          <div v-show="open[fold.id]" :id="`dashboard-${fold.id}`">
            <p v-if="fold.section.loading" role="status" class="p-4 text-sm">{{ t('common.loading') }}</p>
            <div v-if="fold.section.failed" role="alert" class="flex flex-wrap items-center justify-between gap-2 p-4 text-sm">
              {{ t(fold.error) }}
              <button type="button" class="btn btn-secondary min-h-11" @click="fold.section.load()">{{ t('dashboard.retry') }}</button>
            </div>
            <template v-if="open[fold.id]">
              <UserDashboardRecentUsage v-if="fold.id === 'recent' && recent.data" :data="recent.data" :range="windowParams" />
              <UserDashboardStats v-if="fold.id === 'platforms' && stats.data" :stats="stats.data" :platform-quotas="quotas.data"
                section="platforms" :is-simple="false" />
            </template>
          </div>
        </div>
      </div>
    </section>
  </AppLayout>
</template>

<script setup lang="ts">
import Icon from '@/components/icons/Icon.vue'
import { computed, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import { usageAPI } from '@/api/usage'
import { getMyPlatformQuotas } from '@/api/user'
import { formatDateLocalInput } from '@/utils/format'
import AppLayout from '@/components/layout/AppLayout.vue'
import DashboardToolbar from '@/components/dashboard/DashboardToolbar.vue'
import UserDashboardStats from '@/components/user/dashboard/UserDashboardStats.vue'
import UserDashboardModels from '@/components/user/dashboard/UserDashboardModels.vue'
import UserDashboardCharts from '@/components/user/dashboard/UserDashboardCharts.vue'
import UserDashboardRecentUsage from '@/components/user/dashboard/UserDashboardRecentUsage.vue'
import UserDashboardQuickActions from '@/components/user/dashboard/UserDashboardQuickActions.vue'
import { useDashboardSection } from '@/components/user/dashboard/useDashboardSection'

const { t } = useI18n()
const authStore = useAuthStore()
const weekStart = new Date()
weekStart.setDate(weekStart.getDate() - 6)
const startDate = ref(formatDateLocalInput(weekStart))
const endDate = ref(formatDateLocalInput(new Date()))
const granularity = ref<'day' | 'hour'>('day')
const dates = computed(() => ({ start_date: startDate.value, end_date: endDate.value }))
const windowParams = computed(() => ({ ...dates.value, granularity: granularity.value }))

const profile = useDashboardSection(async () => { await authStore.refreshUser() })
const stats = useDashboardSection(() => usageAPI.getDashboardStats())
const charts = useDashboardSection(signal => usageAPI.getDashboardSnapshotV2({
  ...windowParams.value, include_trend: true, include_model_stats: true, include_group_stats: false
}, signal))
const quotas = useDashboardSection(async () => (await getMyPlatformQuotas()).platform_quotas ?? [])
const recent = useDashboardSection(async signal => (await usageAPI.query({
  ...dates.value, page: 1, page_size: 5, sort_by: 'created_at', sort_order: 'desc'
}, { signal })).items)
const sections = [
  { label: 'dashboard.profileFailed', section: profile },
  { label: 'dashboard.statsFailed', section: stats },
  { label: 'dashboard.chartsFailed', section: charts }
]
const failures = computed(() => sections.filter(({ section }) => section.failed))

const open = reactive({ platforms: false, recent: false })
const folds = [
  { id: 'platforms', label: 'dashboard.platformBreakdown', error: 'dashboard.quotaFailed', section: quotas },
  { id: 'recent', label: 'dashboard.recentUsage', error: 'dashboard.recentFailed', section: recent }
] as const

function toggle({ id, section }: typeof folds[number]) {
  open[id] = !open[id]
  if (open[id] && !section.loading && !section.data) void section.load()
}

function closeDetails() {
  for (const { id, section } of folds) {
    open[id] = false
    section.reset()
  }
}

function refreshAll() {
  for (const { section } of sections) void section.load()
  for (const { id, section } of folds) {
    if (open[id]) void section.load()
    else section.reset()
  }
}

watch(() => authStore.isSimpleMode, closeDetails)

watch(() => authStore.user?.id, id => {
  closeDetails()
  for (const { section } of sections) section.reset()
  if (id != null) refreshAll()
}, { immediate: true, flush: 'sync' })
watch(windowParams, () => {
  charts.reset()
  if (authStore.user) void charts.load()
})
watch(dates, () => {
  recent.reset()
  if (authStore.user && open.recent) void recent.load()
})
</script>
