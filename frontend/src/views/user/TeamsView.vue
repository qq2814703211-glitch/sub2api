<script setup lang="ts">
import { ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import TeamFields from '@/components/teams/TeamFields.vue'
import TeamState from '@/components/teams/TeamState.vue'
import { money, when, useTeam, useSnapshot, useAction } from '@/components/teams/useTeam'
import { teams, type Settings, type Invite } from '@/api/teamCollaboration'
import { useAuthStore } from '@/stores/auth'
const router = useRouter(),
  auth = useAuthStore()
const { tr, label, quota } = useTeam()
const {
  value: data,
  reload,
  error,
  loading,
} = useSnapshot(async () => {
  const [mine, inbox] = await Promise.all([teams.mine(), teams.inbox()])
  return { mine, inbox }
})
const { busy, run } = useAction(reload)
const draft = ref<Settings>()
watch(
  () => auth.user?.id,
  () => (draft.value = undefined),
  { flush: 'sync' },
)
function create() {
  draft.value = {
    name: '',
    description: '',
    max_members: 20,
    max_api_keys: 50,
    allow_member_key_creation: true,
  }
}
function save() {
  const form = draft.value
  if (!form?.name) return
  run(
    () =>
      teams.create({
        ...form,
        daily_limit_usd: typeof form.daily_limit_usd === 'number' ? form.daily_limit_usd : undefined,
        monthly_limit_usd:
          typeof form.monthly_limit_usd === 'number' ? form.monthly_limit_usd : undefined,
      }),
    (created) => {
      draft.value = undefined
      void router.push(`/teams/${created.id}`)
    },
  )
}
function reply(inv: Invite, action: 'accept' | 'decline') {
  run(
    () => teams.respond(inv.id, action),
    () => (action === 'accept' ? router.push(`/teams/${inv.team_id}`) : reload()),
    reload,
  )
}
</script>
<template>
  <AppLayout
    ><div class="tc stack">
      <div class="line spread">
        <h2>
          {{ tr('title') }} <span v-if="data?.mine.length" class="chip">{{ data.mine.length }}</span>
        </h2>
        <div class="line">
          <button class="btn btn-secondary" :disabled="loading || busy" @click="reload">
            {{ tr('refresh') }}
          </button>
          <button v-if="data?.mine.length" class="btn btn-primary" @click="create">
            {{ tr('create') }}
          </button>
        </div>
      </div>
      <TeamState v-if="!data" :error="error" @retry="reload" />
      <template v-else>
        <section v-if="data.inbox.length" class="panel stack">
          <h3>{{ tr('inbox') }}</h3>
          <div v-for="inv in data.inbox" :key="inv.id" class="line spread">
            <div>
              <strong>{{ inv.team_name }}</strong> · {{ label(inv.role) }}
              <small
                >{{ tr('inviter') }} · {{ inv.inviter_name || '—' }} · {{ tr('expires') }}
                {{ when(inv.expires_at) }}</small
              >
            </div>
            <div class="line">
              <button class="btn btn-secondary" :disabled="busy" @click="reply(inv, 'decline')">
                {{ tr('decline') }}</button
              ><button class="btn btn-primary" :disabled="busy" @click="reply(inv, 'accept')">
                {{ tr('accept') }}
              </button>
            </div>
          </div>
        </section>
        <section v-if="!data.mine.length" class="panel blank">
          <h3>{{ tr('empty') }}</h3>
          <p class="quiet">{{ tr('emptyHint') }}</p>
          <button class="btn btn-primary" @click="create">{{ tr('create') }}</button>
        </section>
        <div v-else class="grid gap-4 md:grid-cols-2 2xl:grid-cols-3">
          <article v-for="item in data.mine" :key="item.id" class="panel stack">
            <div class="line spread">
              <h3>{{ item.name }}</h3>
              <div class="line">
                <span class="chip">{{ label(item.my_role) }}</span
                ><span class="chip" :class="{ good: item.status === 'active' }">{{
                  label(item.status)
                }}</span>
              </div>
            </div>
            <p v-if="item.description" class="quiet line-clamp-2">{{ item.description }}</p>
            <div class="line spread mt-auto">
              <div>
                {{ tr('count') }}<strong class="figure">{{ item.member_count }}</strong>
              </div>
              <div v-if="item.balance != null">
                {{ tr('balance') }}<strong class="figure">{{ money(item.balance) }}</strong>
              </div>
              <div v-else>
                {{ tr('personal') }}<strong class="figure">{{ quota(item.my_quota_limit) }}</strong
                ><small>{{ tr('spent') }} · {{ money(item.my_quota_used) }}</small>
              </div>
            </div>
            <small>{{ tr(item.allow_member_key_creation ? 'allow' : 'restricted') }}</small>
            <RouterLink class="btn btn-secondary" :to="`/teams/${item.id}`">{{ tr('open') }}</RouterLink>
          </article>
        </div>
      </template>
      <BaseDialog :show="!!draft" :title="tr('create')" @close="!busy && (draft = undefined)"
        ><form v-if="draft" class="tc stack" @submit.prevent="save">
          <TeamFields v-model="draft" owner />
          <div class="line justify-end">
            <button type="button" class="btn btn-secondary" :disabled="busy" @click="draft = undefined">
              {{ tr('cancel') }}</button
            ><button class="btn btn-primary" :disabled="busy || !draft.name">{{ tr('create') }}</button>
          </div>
        </form></BaseDialog
      >
    </div></AppLayout
  >
</template>
