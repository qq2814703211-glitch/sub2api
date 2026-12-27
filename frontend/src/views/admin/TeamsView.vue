<script setup lang="ts">
import { ref, watch } from 'vue'
import AppLayout from '@/components/layout/AppLayout.vue'
import { useAuthStore } from '@/stores/auth'
import { useAppStore } from '@/stores/app'
import { teams, setTeamStatus, type Team } from '@/api/teamCollaboration'
import TeamDialog from '@/components/teams/TeamDialog.vue'
import TeamMoney from '@/components/teams/TeamMoney.vue'
import TeamState from '@/components/teams/TeamState.vue'
import TeamPager from '@/components/teams/TeamPager.vue'
import TeamMembers from '@/components/teams/TeamMembers.vue'
import TeamUsage from '@/components/teams/TeamUsage.vue'
import TeamLedger from '@/components/teams/TeamLedger.vue'
import TeamSettings from '@/components/teams/TeamSettings.vue'
import { money, when, useTeam, useSnapshot, useAction } from '@/components/teams/useTeam'
const auth = useAuthStore(),
  app = useAppStore()
const { tr, label } = useTeam()
const page = ref(1),
  query = ref(''),
  filter = ref(''),
  selected = ref<number>(),
  tab = ref('members')
const adjusting = ref<Team>(),
  changing = ref<Team>()
const access = () => auth.isAdmin && !auth.isSimpleMode
const {
  value: list,
  error,
  reload,
} = useSnapshot(async () => {
  if (!access()) throw { status: 403 }
  return teams.adminList(page.value, query.value, filter.value)
}, [page, access])
const {
  value: team,
  error: detailError,
  reload: refresh,
  clear,
} = useSnapshot(
  async () => (selected.value && access() ? teams.adminDetail(selected.value) : undefined),
  [selected, access],
)
const { run, busy } = useAction(reset)
function reset() {
  selected.value = undefined
  changing.value = undefined
  adjusting.value = undefined
  clear()
  void reload()
}
function saved() {
  app.showSuccess(tr('saved'))
  reset()
}
function apply() {
  if (page.value === 1) void reload()
  else page.value = 1
}
function open(item: Team) {
  tab.value = 'members'
  selected.value = item.id
}
function change(item: Team) {
  run(() => setTeamStatus(item.id, item.status === 'active' ? 'disabled' : 'active'), saved)
}
watch(
  [() => auth.user?.id, access],
  () => {
    query.value = ''
    filter.value = ''
    reset()
  },
  { flush: 'sync' },
)
</script>
<template>
  <AppLayout
    ><div class="tc stack">
      <template v-if="selected"
        ><div class="line spread">
          <button class="btn btn-secondary" @click="reset">← {{ tr('back') }}</button
          ><button class="btn btn-secondary" @click="refresh">{{ tr('refresh') }}</button>
        </div>
        <TeamState v-if="!team" :error="detailError" @retry="refresh" />
        <template v-else
          ><div class="line">
            <h2>{{ team.name }} · #{{ team.id }}</h2>
            <span class="chip">{{ label(team.deleted_at ? 'deleted' : team.status) }}</span>
          </div>
          <div class="stats">
            <div class="panel">
              {{ tr('owner') }}<strong class="figure">#{{ team.owner_user_id }}</strong>
            </div>
            <div class="panel">
              {{ tr('balance') }}<strong class="figure">{{ money(team.balance) }}</strong>
            </div>
            <div class="panel">
              {{ tr('frozen') }}<strong class="figure">{{ money(team.frozen_balance) }}</strong>
            </div>
            <div class="panel">
              {{ tr('created') }}<strong class="block mt-2">{{ when(team.created_at) }}</strong>
            </div>
          </div>
          <nav class="panel line !p-2">
            <button
              v-for="key in ['members', 'usage', 'billing', ...(!team.deleted_at ? ['settings'] : [])]"
              :key="key"
              class="nav-item"
              :aria-current="key === tab ? 'page' : undefined"
              @click="tab = key"
            >
              {{ tr(key === 'members' ? 'member' : key) }}
            </button>
          </nav>
          <TeamMembers v-if="tab === 'members'" admin :team="team" @denied="reset" @saved="refresh" />
          <TeamUsage v-else-if="tab === 'usage'" admin :id="team.id" @denied="reset" />
          <TeamLedger v-else-if="tab === 'billing'" admin :team="team" @denied="reset" />
          <TeamSettings
            v-else-if="!team.deleted_at"
            admin
            :team="team"
            @denied="reset"
            @saved="saved"
          /> </template
      ></template>
      <template v-else
        ><form class="line" @submit.prevent="apply">
          <input
            v-model.trim="query"
            type="search"
            class="input !w-auto basis-full sm:flex-1"
            :aria-label="tr('search')"
            :placeholder="tr('search')"
          />
          <select v-model="filter" class="input !w-auto" :aria-label="tr('status')" @change="apply">
            <option value="">{{ tr('all') }}</option>
            <option v-for="key in ['active', 'disabled']" :key="key" :value="key">{{ tr(key) }}</option>
          </select>
          <button class="btn btn-primary">{{ tr('filter') }}</button
          ><button type="button" class="btn btn-secondary" @click="reload">{{ tr('refresh') }}</button>
        </form>
        <TeamState v-if="!list" :error="error" @retry="reload" />
        <section v-else class="panel stack">
          <h3>{{ tr('adminTitle') }} · {{ list.total }}</h3>
          <div v-if="list.items?.length" class="scroller" tabindex="0">
            <table class="mobile">
              <thead>
                <tr>
                  <th
                    v-for="key in ['name', 'owner', 'balance', 'status', 'created', 'action']"
                    :key="key"
                  >
                    {{ tr(key) }}
                  </th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="item in list.items" :key="item.id">
                  <td class="wrap">
                    <div>
                      <strong>{{ item.name }}</strong
                      ><small>#{{ item.id }}</small>
                    </div>
                  </td>
                  <td :data-label="tr('owner')">#{{ item.owner_user_id }}</td>
                  <td :data-label="tr('balance')">{{ money(item.balance) }}</td>
                  <td :data-label="tr('status')">
                    {{ label(item.deleted_at ? 'deleted' : item.status) }}
                  </td>
                  <td :data-label="tr('created')">{{ when(item.created_at) }}</td>
                  <td class="wrap">
                    <div class="line">
                      <button class="btn btn-secondary" @click="open(item)">{{ tr('details') }}</button
                      ><template v-if="!item.deleted_at"
                        ><button class="btn btn-ghost" @click="adjusting = item">
                          {{ tr('adjust') }}</button
                        ><button
                          class="btn btn-ghost"
                          :class="{ warn: item.status === 'active' }"
                          @click="changing = item"
                        >
                          {{ tr(item.status === 'active' ? 'disable' : 'enable') }}
                        </button></template
                      >
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-else>{{ tr('none') }}</p>
          <TeamPager v-model="page" :total="list.total" /></section
      ></template>
      <TeamMoney
        v-if="adjusting"
        :team="adjusting"
        action="balance"
        @saved="saved"
        @denied="reset"
        @close="adjusting = undefined"
      />
      <TeamDialog
        v-if="changing"
        :title="tr(changing.status === 'active' ? 'disable' : 'enable')"
        :danger="changing.status === 'active'"
        :busy="busy"
        @close="changing = undefined"
        @confirm="change(changing)"
        ><strong>{{ changing.name }} · #{{ changing.id }}</strong>
        <p v-if="changing.status === 'active'">{{ tr('disableHint') }}</p></TeamDialog
      >
    </div></AppLayout
  >
</template>
