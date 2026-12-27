<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, watch } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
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
function change(event: Event) {
  void router.push(`/teams/${(event.target as HTMLSelectElement).value}`)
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
  <AppLayout
    ><div class="tc stack">
      <div class="line spread">
        <RouterLink class="btn btn-secondary" to="/teams">← {{ tr('back') }}</RouterLink>
        <div class="line">
          <select
            v-if="data && data.mine.length > 1"
            class="input !w-auto"
            :aria-label="tr('switch')"
            :value="id"
            @change="change"
          >
            <option v-for="item in data.mine" :key="item.id" :value="item.id">
              {{ item.name }} · #{{ item.id }}
            </option>
          </select>
          <button
            class="btn btn-secondary"
            data-testid="team-refresh"
            :disabled="loading"
            @click="reload"
          >
            {{ tr('refresh') }}
          </button>
        </div>
      </div>
      <TeamState v-if="!team" :error="error" @retry="reload" />
      <template v-else
        ><div>
          <div class="line">
            <h2>{{ team.name }}</h2>
            <span class="chip">{{ label(team.my_role) }}</span
            ><span class="chip" :class="{ good: team.status === 'active' }">{{
              label(team.status)
            }}</span>
          </div>
          <p class="quiet mt-1">{{ team.description }}</p>
        </div>
        <p v-if="team.status !== 'active'" class="panel warn">{{ tr('paused') }}</p>
        <nav class="panel line !p-2" :aria-label="tr('workspace')">
          <button
            v-for="key in tabs"
            :key="key"
            class="nav-item"
            :aria-current="key === tab ? 'page' : undefined"
            @click="select(key)"
          >
            {{ tr(key) }}
          </button>
        </nav>
        <div :key="`${auth.user?.id}:${id}:${team.my_role}`">
          <TeamOverview
            v-if="tab === 'overview'"
            :team="team"
            :manager="manager"
            @select="select"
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
          /></div
      ></template></div
  ></AppLayout>
</template>
