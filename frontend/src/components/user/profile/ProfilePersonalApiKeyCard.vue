<template>
  <section class="card min-w-0 space-y-4 p-5 text-sm text-gray-800 dark:text-gray-100" data-test="personal-api-key-card">
    <header class="flex flex-wrap items-center justify-between gap-3">
      <h2 class="text-base font-semibold">{{ t('usagePanel.title') }}</h2>
      <button type="button" class="btn btn-secondary" data-test="personal-api-key-refresh" :disabled="busy" @click="load">
        {{ t('common.refresh') }}
      </button>
    </header>
    <p>{{ t('usagePanel.intro') }}</p>
    <p v-if="failure" role="alert" data-test="personal-api-key-load-error">{{ t(failure) }}</p>
    <p v-else-if="!status" role="status">{{ t('common.loading') }}</p>
    <template v-else>
      <div v-if="status.exists" class="grid gap-3 sm:grid-cols-3">
        <div class="space-y-1">
          <code class="block break-all font-semibold">{{ status.key_prefix }}</code>
          <span>{{ t(status.allow_api_key_write ? 'usagePanel.write' : 'usagePanel.readonly') }}</span>
        </div>
        <div v-for="(date, key) in { created: status.created_at, last: status.last_used_at }" :key="key">
          <div class="mb-1 text-xs text-gray-600 dark:text-gray-300">{{ t(`usagePanel.${key}`) }}</div>
          <time v-if="date" :datetime="date">{{ new Date(date).toLocaleString() }}</time>
          <span v-else>{{ t('usagePanel.never') }}</span>
        </div>
      </div>
      <p v-else role="status">{{ t(revoked ? 'usagePanel.revoked' : 'usagePanel.empty') }}</p>
      <p v-if="status.rate_limit_rpm" class="text-xs text-gray-600 dark:text-gray-300">
        {{ t('usagePanel.limits', { read: status.rate_limit_rpm, write: status.write_rate_limit_rpm }) }}
      </p>
      <div class="flex flex-wrap gap-2">
        <template v-if="status.exists">
          <button class="btn btn-secondary" data-test="personal-api-key-scope" @click="begin(scope)">{{ t(`usagePanel.${scope}`) }}</button>
          <button class="btn btn-secondary" data-test="personal-api-key-regenerate" @click="begin('regenerate')">{{ t('usagePanel.regenerate') }}</button>
          <button class="btn btn-secondary" data-test="personal-api-key-delete" @click="begin('delete')">{{ t('usagePanel.delete') }}</button>
        </template>
        <button v-else class="btn btn-primary" data-test="personal-api-key-create" @click="begin('create')">{{ t('usagePanel.create') }}</button>
      </div>
    </template>
    <details class="space-y-2" data-test="personal-api-key-example">
      <summary class="cursor-pointer py-3 font-medium">{{ t('usagePanel.example') }}</summary>
      <p>{{ t('usagePanel.help') }}</p>
      <pre class="whitespace-pre-wrap break-all rounded-lg bg-gray-100 p-3 text-xs dark:bg-dark-800">{{ example }}</pre>
      <RouterLink v-if="hasDocs" class="inline-block py-2 underline" to="/docs?page=manage-keys#console-auth">{{ t('usagePanel.docs') }}</RouterLink>
    </details>
    <BaseDialog :show="!!action" :title="action ? t(`usagePanel.${action}`) : ''" :show-close-button="!busy" @close="cancel">
      <div v-if="action === 'once'" class="personal-key-dialog space-y-4">
        <code ref="secretEl" class="block select-all break-all" data-test="personal-api-key-secret">{{ secret }}</code>
        <button class="btn btn-secondary mb-2 me-2" data-test="personal-api-key-copy" @click="copyToClipboard(secret)">{{ t('usagePanel.copy') }}</button>
        <button class="btn btn-primary" data-test="personal-api-key-close" @click="cancel">{{ t('usagePanel.close') }}</button>
      </div>
      <form v-else-if="action" class="personal-key-dialog space-y-4 text-sm text-gray-800 dark:text-gray-100" @submit.prevent="submit">
        <p v-if="action === 'delete' || action === 'regenerate'">{{ t('usagePanel.warning') }}</p>
        <label v-if="generating" class="flex min-h-11 items-center gap-2">
          <input v-model="write" type="checkbox" :disabled="busy" />{{ t('usagePanel.enable') }}
        </label>
        <p v-if="write && (generating || action === 'enable')">{{ t('usagePanel.risk') }}</p>
        <template v-if="needsFactor">
          <label v-if="factor" class="block">
            {{ t(`usagePanel.${factor}`) }}
            <input v-model="value" class="input mt-2" required :disabled="busy"
              :type="factor === 'password' ? 'password' : 'text'" :inputmode="factor === 'password' ? 'text' : 'numeric'"
              :maxlength="factor === 'password' ? undefined : 6" :autocomplete="factor === 'password' ? 'current-password' : 'one-time-code'" />
          </label>
          <button v-if="factor === 'email_code'" type="button" class="btn btn-secondary" :disabled="busy || sending" @click="send">
            {{ t(sent ? 'usagePanel.sent' : 'usagePanel.send') }}
          </button>
          <p v-if="!factor && !message" role="status">{{ t('common.loading') }}</p>
        </template>
        <p v-if="message" role="alert">{{ t(message) }}</p>
        <div class="flex flex-wrap justify-end gap-2">
          <button type="button" class="btn btn-secondary" data-test="personal-api-key-cancel" :disabled="busy" @click="cancel">{{ t('common.cancel') }}</button>
          <button type="submit" class="btn btn-primary" data-test="personal-api-key-confirm" :disabled="!ready">{{ t(`usagePanel.${action}`) }}</button>
        </div>
      </form>
    </BaseDialog>
  </section>
</template>

<script setup lang="ts">
import { inject, computed, onMounted, onBeforeUnmount, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { routerKey } from 'vue-router'
import { personalKeyAPI } from '@/api/user'
import type { PersonalKeyStatus } from '@/types'

import BaseDialog from '@/components/common/BaseDialog.vue'
import { totpAPI } from '@/api/totp'

import { useClipboard } from '@/composables/useClipboard'

const { t } = useI18n()
const { copyToClipboard } = useClipboard()
const hasDocs = inject(routerKey, undefined)?.getRoutes().some(route => route.path === '/docs')
const example = `curl -H "Authorization: Bearer $PERSONAL_API_KEY" "${window.location.origin}/api/v1/user/profile"`
const secretEl = ref<HTMLElement>()
const status = ref<PersonalKeyStatus>()
const busy = ref(false)
const revoked = ref(false)
const failure = ref('')
async function load() {
  if (busy.value || action.value) return
  busy.value = true
  failure.value = ''
  const id = ++generation
  try {
    const next = await personalKeyAPI.status()
    if (id !== generation) return
    revoked.value = !!status.value?.exists && !next.exists
    status.value = next
  } catch (e) {
    if (id !== generation) return
    failure.value = (e as { reason?: string }).reason === 'PERSONAL_API_KEY_DISABLED' ? 'usagePanel.disabled' : 'usagePanel.failed'
  } finally {
    if (id === generation) busy.value = false
  }
}

type Action = 'create' | 'regenerate' | 'enable' | 'disable' | 'delete'
const action = ref<Action | 'once'>()
const scope = computed(() => status.value?.allow_api_key_write ? 'disable' : 'enable')
const generating = computed(() => action.value === 'create' || action.value === 'regenerate')
const needsFactor = computed(() => generating.value || action.value === 'enable')
const write = ref(false)
const secret = ref('')
const message = ref('')
const factor = ref<'password' | 'email_code' | 'totp_code'>()
const value = ref('')
const sent = ref(false)
const sending = ref(false)
const ready = computed(() => {
  if (busy.value || sending.value) return false
  if (!needsFactor.value) return true
  if (!factor.value) return false
  return factor.value === 'password' ? value.value.length > 0 : /^\d{6}$/.test(value.value)
})
let generation = 0
function clear() {
  generation++
  // A leaving Teleport can remain in the DOM until its transition ends.
  if (secretEl.value) secretEl.value.textContent = ''
  secret.value = value.value = message.value = ''
  action.value = factor.value = undefined
  sending.value = sent.value = busy.value = false
}
function cancel() {
  if (!busy.value) clear()
}
async function begin(mode: Action) {
  if (busy.value || action.value) return
  const id = ++generation
  action.value = mode
  write.value = mode === 'enable' || (mode === 'regenerate' && !!status.value?.allow_api_key_write)
  if (!needsFactor.value) return
  try {
    const info = await totpAPI.getStatus()
    if (id !== generation) return
    const method = info.enabled ? 'totp' : (await totpAPI.getVerificationMethod()).method
    if (id === generation) factor.value = method === 'totp' ? 'totp_code' : method === 'email' ? 'email_code' : 'password'
  } catch {
    if (id === generation) message.value = 'usagePanel.operationFailed'
  }
}
async function send() {
  const id = generation
  sending.value = true
  message.value = ''
  try {
    await totpAPI.sendVerifyCode()
    if (id === generation) sent.value = true
  } catch {
    if (id === generation) message.value = 'usagePanel.operationFailed'
  } finally {
    if (id === generation) sending.value = false
  }
}
function verification() {
  if (factor.value === 'totp_code') return { totp_code: value.value.trim() }
  if (factor.value === 'email_code') return { email_code: value.value.trim() }
  return { password: value.value }
}
async function submit() {
  if (!ready.value || !action.value || action.value === 'once') return
  const id = generation
  busy.value = true
  message.value = ''
  try {
    if (generating.value) {
      const result = await personalKeyAPI.generate(write.value, verification())
      if (id !== generation) return
      status.value = result.status
      value.value = ''
      secret.value = result.key
      action.value = 'once'
    } else if (action.value === 'delete') {
      await personalKeyAPI.remove()
      if (id !== generation) return
      clear()
      await load()
    } else {
      const next = await personalKeyAPI.setScope(write.value, write.value ? verification() : undefined)
      if (id !== generation) return
      status.value = next
      clear()
    }
  } catch (err) {
    if (id !== generation) return
    value.value = ''
    const e = err as { reason?: string; status?: number }
    if (e.reason === 'PERSONAL_API_KEY_DISABLED') {
      clear()
      failure.value = 'usagePanel.disabled'
    } else {
      message.value = e.status === 400 || e.status === 403 ? 'usagePanel.invalid' : 'usagePanel.operationFailed'
    }
  } finally {
    if (id === generation) busy.value = false
  }
}
function restorePage(event: PageTransitionEvent) {
  if (event.persisted) void load()
}
onMounted(() => {
  void load()
  window.addEventListener('pageshow', restorePage)
  window.addEventListener('pagehide', clear)
})
onBeforeUnmount(() => {
  clear()
  window.removeEventListener('pagehide', clear)
  window.removeEventListener('pageshow', restorePage)
})
</script>

<style scoped>
/* The teleported security prompt must not reveal text from the card underneath. */
:global(.modal-content:has(.personal-key-dialog)) { background-color: #fff !important; }
:global(.dark .modal-content:has(.personal-key-dialog)),
:global([data-universe-theme] .modal-content:has(.personal-key-dialog)) { background-color: #0f1113 !important; }
@media (max-width: 639px) {
  .btn, .input { min-height: 44px; }
}
</style>
