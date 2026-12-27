<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, watch } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import StatusBadge from '@/components/common/StatusBadge.vue'
import Select from '@/components/common/Select.vue'
import Icon from '@/components/icons/Icon.vue'
import { teams } from '@/api/teamCollaboration'
import { useAuthStore } from '@/stores/auth'
import { useAppStore } from '@/stores/app'
import TeamState from '@/components/teams/TeamState.vue'
import TeamOverview from '@/components/teams/TeamOverview.vue'
import TeamDirectory from '@/components/teams/TeamDirectory.vue'
import TeamMembers from '@/components/teams/TeamMembers.vue'
import TeamKeys from '@/components/teams/TeamKeys.vue'
import TeamUsage from '@/components/teams/TeamUsage.vue'
import TeamLedger from '@/components/teams/TeamLedger.vue'
import TeamSettings from '@/components/teams/TeamSettings.vue'
import { denied, useTeam, useSnapshot } from '@/components/teams/useTeam'
const route = useRoute(),
  router = useRouter(),
  auth = useAuthStore(),
  app = useAppStore()
const { tr, label } = useTeam()
const id = computed(() => Number(route.params.id))
const {
  value: data,
  error,
  loading,
  reload,
  clear,
} = useSnapshot(async () => {
  const key = id.value
  if (
    !Number.isSafeInteger(key) ||
    key <= 0 ||
    !auth.isAuthenticated ||
    auth.isSimpleMode ||
    app.cachedPublicSettings?.teams_enabled === false
  )
    throw { status: 403 }
  const team = await teams.detail(key)
  const mine = await teams.mine()
  return { team, mine }
}, [id, () => auth.isSimpleMode, () => app.cachedPublicSettings?.teams_enabled === false])
const team = computed(() => data.value?.team)
const owner = computed(() => team.value?.my_role === 'owner')
const manager = computed(() => owner.value || team.value?.my_role === 'admin')
const tabs = computed(() =>
  manager.value
    ? ['overview', 'members', 'keys', 'usage', 'billing', 'settings']
    : ['overview', 'directory', 'keys', 'usage', 'settings'],
)
const tab = computed(() => tabs.value.find((x) => route.query.tab === x) ?? 'overview')
function select(key: string) {
  void router.replace({ query: { ...route.query, tab: key } })
}
const teamOptions = computed(() =>
  data.value?.mine.map((item) => ({ value: item.id, label: item.name + ' · #' + item.id })) ?? [],
)
function change(value: string | number | boolean | null) {
  if (typeof value === 'number') void router.push('/teams/' + value)
}
function revoke() {
  clear()
  error.value = tr('denied')
}
function saved() {
  app.showSuccess(tr('saved'))
  void reload()
}
// Revalidate on return and while visible. Stale reads may not invalidate another visit.
let check = 0,
  timer: number
async function verify() {
  const prev = team.value
  if (document.hidden || !prev) return
  const seq = ++check
  try {
    const latest = await teams.detail(prev.id)
    if (seq !== check || team.value !== prev) return
    if (
      latest.my_role !== prev.my_role ||
      latest.status !== prev.status ||
      latest.allow_member_key_creation !== prev.allow_member_key_creation
    )
      void reload()
  } catch (e) {
    if (seq === check && team.value === prev && denied(e)) revoke()
  }
}
watch(tab, () => void verify())
onMounted(() => {
  document.addEventListener('visibilitychange', verify)
  window.addEventListener('focus', verify)
  timer = window.setInterval(verify, 30000)
})
onBeforeUnmount(() => {
  ++check
  document.removeEventListener('visibilitychange', verify)
  window.removeEventListener('focus', verify)
  clearInterval(timer)
})
</script>
<template>
  <AppLayout>
    <div class="team-ui min-w-0 space-y-5">
      <div class="flex flex-wrap items-center justify-between gap-3">
        <RouterLink class="btn btn-secondary" to="/teams">
          <Icon name="arrowLeft" size="md" aria-hidden="true" />{{ tr('back') }}
        </RouterLink>
        <div class="flex max-w-full items-center gap-2">
          <Select
            v-if="teamOptions.length > 1"
            class="min-w-0 sm:w-56"
            :aria-label="tr('switch')"
            :options="teamOptions"
            :model-value="id"
            @update:model-value="change"
          />
          <button
            type="button"
            class="btn btn-secondary btn-icon shrink-0"
            data-testid="team-refresh"
            :aria-label="tr('refresh')"
            :title="tr('refresh')"
            :disabled="loading"
            @click="reload"
          >
            <Icon name="refresh" size="md" aria-hidden="true" />
          </button>
        </div>
      </div>
      <TeamState v-if="!team" :error="error" @retry="reload" />
      <template v-else>
        <header class="team-surface space-y-2">
          <div class="flex flex-wrap items-center gap-2 sm:gap-3">
            <h2 class="page-title min-w-0">{{ team.name }}</h2>
            <span class="badge badge-gray">{{ label(team.my_role) }}</span>
            <StatusBadge :status="team.status" :label="label(team.status)" />
          </div>
          <p v-if="team.description" class="max-w-prose text-sm text-gray-600 dark:text-gray-400">{{ team.description }}</p>
        </header>
        <p v-if="team.status !== 'active'" role="status" class="flex items-start gap-2 rounded-lg bg-amber-50 px-4 py-3 text-sm text-amber-900 dark:bg-amber-950 dark:text-amber-200">
          <Icon name="exclamationCircle" size="md" class="shrink-0" aria-hidden="true" />{{ tr('paused') }}
        </p>
        <nav class="tabs w-fit max-w-full flex-wrap" :aria-label="tr('workspace')">
          <button
            v-for="key in tabs"
            :key="key"
            type="button"
            class="tab"
            :class="{ 'tab-active': key === tab }"
            :aria-current="key === tab ? 'page' : undefined"
            @click="select(key)"
          >{{ tr(key) }}</button>
        </nav>
        <div :key="`${auth.user?.id}:${id}:${team.my_role}`">
          <TeamOverview
            v-if="tab === 'overview'"
            :team="team"
            :manager="manager"
            @denied="revoke"
          />
          <TeamDirectory v-else-if="tab === 'directory'" :id="id" @denied="revoke" />
          <TeamMembers
            v-else-if="tab === 'members' && manager"
            :team="team"
            :owner="owner"
            @saved="saved"
            @denied="revoke"
          />
          <TeamKeys v-else-if="tab === 'keys'" :team="team" :manager="manager" @denied="revoke" />
          <TeamUsage v-else-if="tab === 'usage'" :id="id" :personal="!manager" @denied="revoke" />
          <TeamLedger
            v-else-if="tab === 'billing' && manager"
            :team="team"
            :owner="owner"
            @saved="saved"
            @denied="revoke"
          />
          <TeamSettings
            v-else
            :team="team"
            :owner="owner"
            :manager="manager"
            @saved="saved"
            @denied="revoke"
          />
        </div>
      </template>
    </div>
  </AppLayout>
</template>
