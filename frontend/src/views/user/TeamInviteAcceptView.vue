<script setup lang="ts">
import { computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import AuthLayout from '@/components/layout/AuthLayout.vue'
import TeamState from '@/components/teams/TeamState.vue'
import { when, useTeam, useSnapshot, useAction } from '@/components/teams/useTeam'
import { teams } from '@/api/teamCollaboration'
import { useAuthStore } from '@/stores/auth'
import { useAppStore } from '@/stores/app'
const route = useRoute(),
  router = useRouter(),
  auth = useAuthStore(),
  app = useAppStore()
const token = computed(() => String(route.params.token || ''))
const { tr, label, problem } = useTeam()
const {
  value: invite,
  reload,
  error,
} = useSnapshot(async () => {
  const current = token.value
  if (!current) return
  const preview = await teams.preview(current)
  // A historical membership (removed or suspended) is not an active grant.
  if (preview.already_member && auth.isAuthenticated && current === token.value) {
    await teams.detail(preview.team_id)
  }
  return preview
}, [token])
const { run, busy, invalidate } = useAction(reload)
watch(token, invalidate, { flush: 'sync' })
function join() {
  run(
    () => teams.accept(token.value),
    (m) => void router.replace(`/teams/${m.team_id}`),
    reload,
  )
}
</script>
<template>
  <component :is="auth.isAuthenticated ? AppLayout : AuthLayout">
    <div class="tc stack mx-auto max-w-lg">
      <h2>{{ tr('preview') }}</h2>
      <TeamState v-if="!invite" :error="error" @retry="reload" />
      <section v-else class="panel stack">
        <template v-if="invite.already_member"
          ><h3>{{ tr('joined') }}</h3>
          <RouterLink class="btn btn-primary" :to="`/teams/${invite.team_id}`">{{
            tr('open')
          }}</RouterLink></template
        >
        <template v-else-if="!invite.valid"
          ><h3>{{ tr('invalid') }}</h3>
          <p>{{ problem({ reason: invite.invalid_reason }, 'invalid') }}</p>
          <button class="btn btn-secondary" @click="reload">{{ tr('refresh') }}</button></template
        >
        <template v-else
          ><div class="line spread">
            <h3>{{ invite.team_name }}</h3>
            <span class="chip">{{ label(invite.role) }}</span>
          </div>
          <p v-if="invite.team_description">{{ invite.team_description }}</p>
          <div>
            {{ tr('inviter') }} · {{ invite.inviter_name || '—'
            }}<small>{{ tr('expires') }} · {{ when(invite.expires_at) }}</small>
          </div>
          <button v-if="auth.isAuthenticated" class="btn btn-primary" :disabled="busy" @click="join">
            {{ tr('join') }}
          </button>
          <template v-else
            ><RouterLink
              class="btn btn-primary"
              :to="{ path: '/login', query: { redirect: route.path } }"
              >{{ tr('login') }}</RouterLink
            >
            <RouterLink
              v-if="app.cachedPublicSettings?.registration_enabled"
              class="btn btn-secondary"
              :to="{ path: '/register', query: { redirect: route.path } }"
              >{{ tr('register') }}</RouterLink
            ></template
          ></template
        >
      </section>
      <RouterLink v-if="auth.isAuthenticated" class="btn btn-secondary" to="/teams">{{
        tr('back')
      }}</RouterLink>
    </div>
  </component>
</template>
