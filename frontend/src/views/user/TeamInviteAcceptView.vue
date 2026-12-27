<script setup lang="ts">
import { computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import AuthLayout from '@/components/layout/AuthLayout.vue'
import Icon from '@/components/icons/Icon.vue'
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
  loading,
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
    <section class="team-ui team-surface mx-auto max-w-lg space-y-4" :class="{ 'card p-4 sm:p-6': auth.isAuthenticated }">
      <h2 v-if="!auth.isAuthenticated" class="page-title">{{ tr('preview') }}</h2>
      <TeamState v-if="!invite" :error="error" @retry="reload" />
      <template v-else-if="invite.already_member">
        <component :is="auth.isAuthenticated ? 'h2' : 'h3'" class="text-lg font-semibold">{{ tr('joined') }}</component>
        <RouterLink class="btn btn-primary" :to="'/teams/' + invite.team_id">{{ tr('open') }}</RouterLink>
      </template>
      <template v-else-if="!invite.valid">
        <component :is="auth.isAuthenticated ? 'h2' : 'h3'" class="text-lg font-semibold">{{ tr('invalid') }}</component>
        <p class="text-sm text-gray-600 dark:text-gray-400">{{ problem({ reason: invite.invalid_reason }, 'invalid') }}</p>
        <button type="button" class="btn btn-secondary" :disabled="loading" @click="reload">{{ tr('refresh') }}</button>
      </template>
      <template v-else>
        <div class="flex flex-wrap items-center gap-2">
          <component :is="auth.isAuthenticated ? 'h2' : 'h3'" class="text-lg font-semibold">{{ invite.team_name }}</component>
          <span class="badge badge-gray">{{ label(invite.role) }}</span>
        </div>
        <p v-if="invite.team_description" class="text-sm text-gray-600 dark:text-gray-400">{{ invite.team_description }}</p>
        <dl class="space-y-2 border-t pt-3 text-sm">
          <div v-if="invite.inviter_name" class="flex flex-wrap justify-between gap-x-4">
            <dt class="text-gray-600 dark:text-gray-400">{{ tr('inviter') }}</dt>
            <dd class="font-medium">{{ invite.inviter_name }}</dd>
          </div>
          <div class="flex flex-wrap justify-between gap-x-4">
            <dt class="text-gray-600 dark:text-gray-400">{{ tr('expires') }}</dt>
            <dd class="font-medium tabular-nums">{{ when(invite.expires_at) }}</dd>
          </div>
        </dl>
        <div class="flex flex-wrap gap-2">
          <button v-if="auth.isAuthenticated" type="button" class="btn btn-primary" :disabled="busy" @click="join">{{ tr('join') }}</button>
          <template v-else>
            <RouterLink class="btn btn-primary" :to="{ path: '/login', query: { redirect: route.path } }">{{ tr('login') }}</RouterLink>
            <RouterLink v-if="app.cachedPublicSettings?.registration_enabled" class="btn btn-secondary" :to="{ path: '/register', query: { redirect: route.path } }">{{ tr('register') }}</RouterLink>
          </template>
        </div>
      </template>
    </section>
    <div v-if="auth.isAuthenticated" class="team-ui mx-auto mt-4 max-w-lg">
      <RouterLink class="btn btn-secondary" to="/teams"><Icon name="arrowLeft" size="md" aria-hidden="true" />{{ tr('back') }}</RouterLink>
    </div>
  </component>
</template>
