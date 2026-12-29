<template>
  <BaseDialog :show="show" :title="label(id ? 'edit' : 'add')" width="wide" :z-index="51" @close="close">
    <p v-if="error" role="alert" class="mb-3 flex flex-wrap items-center gap-2 text-sm text-red-700 dark:text-red-300">
      {{ error }}
      <button v-if="!ready" type="button" class="btn btn-secondary" @click="init">{{ label('retry') }}</button>
    </p>
    <form v-if="ready" class="space-y-5" :aria-busy="busy" @submit.prevent="save">
      <fieldset :disabled="busy" class="grid min-w-0 gap-4 sm:grid-cols-2">
        <legend class="mb-2 text-sm font-semibold text-gray-900 dark:text-white">{{ label('connectionSettings') }}</legend>
        <label>
          {{ label('name') }}
          <input v-model.trim="form.name" class="input" maxlength="200" required />
        </label>
        <label>
          {{ label('type') }}
          <select v-model="form.type" class="input" :disabled="!!id">
            <option value="sub2api">Sub2API</option>
            <option value="newapi">NewAPI</option>
          </select>
        </label>
        <label>
          {{ label('site') }}
          <input
            v-model.trim="form.site_url"
            type="url"
            pattern="https?://.+"
            class="input"
            maxlength="500"
            required
          />
        </label>
        <label>
          {{ label('credentialMode') }}
          <select v-model="form.credential_mode" data-credential-mode class="input">
            <option value="password">{{ label('password') }}</option>
            <option value="token">{{ label('token') }}</option>
          </select>
        </label>
        <label v-if="form.credential_mode === 'password'">
          {{ label('user') }}
          <input v-model.trim="form.username" class="input" maxlength="200" autocomplete="off" :placeholder="id ? label('unchanged') : ''" />
        </label>
        <template v-else>
          <label v-if="form.type === 'newapi'">
            {{ label('tokenType') }}
            <select v-model="form.tokenKind" class="input" data-token-type>
              <option value="access_token">{{ label('newapiAccessToken') }}</option>
              <option value="cookie">{{ label('sessionCookie') }}</option>
            </select>
          </label>
          <p class="text-sm text-gray-700 dark:text-gray-200 sm:col-span-2">
            {{ label(form.type === 'newapi' ? (form.tokenKind === 'cookie' ? 'newapiCookieHelp' : 'newapiTokenHelp') : 'sub2apiTokenHelp') }}
          </p>
          <label v-if="form.type === 'newapi'">
            {{ label('newapiId') }}
            <input v-model.trim="form.newAPIUserId" class="input" data-newapi-id inputmode="numeric" maxlength="32" autocomplete="off" :required="tokenRequired" />
          </label>
        </template>
        <label>
          {{ label(secretLabel) }}
          <input
            v-model="form.credential"
            type="password"
            data-credential
            autocomplete="new-password"
            class="input"
            :required="form.credential_mode === 'token' ? tokenRequired : !!id && originalMode !== form.credential_mode"
            :placeholder="id && originalMode === form.credential_mode ? label('unchanged') : undefined"
          />
        </label>
        <label v-if="form.type === 'sub2api' && form.credential_mode === 'token'">
          {{ label('refreshToken') }}
          <input v-model="form.refreshToken" type="password" data-refresh-token class="input" autocomplete="new-password" />
        </label>
        <p v-if="id && (!hasCredential || originalMode !== form.credential_mode)" class="text-sm text-amber-800 dark:text-amber-300 sm:col-span-2">
          {{ label(originalMode !== form.credential_mode ? 'replaceCredential' : 'credentialMissing') }}
        </p>
        <label>
          {{ label('currency') }}
          <input
            v-model.trim="form.currency"
            :disabled="!!id"
            class="input"
            required
            maxlength="16"
          />
        </label>
        <label>
          {{ label('timezone') }}
          <input
            v-model.trim="form.timezone"
            :disabled="!!id"
            class="input"
            required
            maxlength="64"
          />
        </label>
        <label>
          {{ label('tags') }}
          <input v-model.trim="form.tags" class="input" />
        </label>
        <label class="sm:col-span-2">
          {{ label('notes') }}
          <textarea v-model="form.notes" class="input" maxlength="2000" />
        </label>
      </fieldset>
      <fieldset :disabled="busy" class="grid min-w-0 gap-4 border-t border-gray-200 pt-3 dark:border-dark-700 sm:grid-cols-2">
        <legend class="pr-3 text-sm font-semibold text-gray-900 dark:text-white">{{ label('monitorSettings') }}</legend>
        <label>
          {{ label('interval') }}
          <input
            v-model.number="form.interval"
            min="1"
            :max="maxInterval"
            type="number"
            class="input"
            :placeholder="label('defaultInterval')"
          />
        </label>
        <label class="flex items-center gap-2">
          <input v-model="form.monitor_enabled" type="checkbox" />
          {{ label('monitor') }}
        </label>
        <label class="flex items-center gap-2" v-if="form.type === 'sub2api'">
          <input v-model="form.subscription_enabled" type="checkbox" /> {{ label('subscriptions') }}
        </label>
        <label class="flex items-center gap-2">
          <input v-model="form.only_created_key_groups_enabled" type="checkbox" />
          {{ label('onlyKeyGroups') }}
        </label>
        <label class="flex items-center gap-2">
          <input v-model="form.ignore_announcements" type="checkbox" />
          {{ label('ignoreAnnouncements') }}
        </label>
      </fieldset>
      <fieldset :disabled="busy" class="grid min-w-0 gap-4 border-t border-gray-200 pt-3 dark:border-dark-700 sm:grid-cols-2">
        <legend class="pr-3 text-sm font-semibold text-gray-900 dark:text-white">{{ label('billingSettings') }}</legend>
        <label>
          {{ label('balanceThreshold') }}
          <input
            v-model.trim="form.threshold"
            class="input"
            inputmode="decimal"
            pattern="[0-9]+([.][0-9]+)?"
          />
        </label>
        <label>
          {{ label('rechargeMultiplier') }}
          <input
            v-model.trim="form.multiplier"
            class="input"
            inputmode="decimal"
            pattern="[0-9]+([.][0-9]+)?"
          />
        </label>
        <label>
          {{ label('conversion') }}
          <select v-model="form.recharge_multiplier_mode" class="input">
            <option value="divide">{{ label('divide') }}</option>
            <option value="multiply">{{ label('multiply') }}</option>
          </select>
        </label>
        <p class="self-center text-xs leading-5 text-gray-500 dark:text-dark-400">{{ label('rechargeMultiplierHint') }}</p>
      </fieldset>
      <div class="flex flex-wrap justify-end gap-2">
        <button class="btn btn-secondary" type="button" :disabled="busy" @click="close">
          {{ t('common.cancel') }}
        </button>
        <button type="submit" class="btn btn-primary" :disabled="busy || !form.name">
          {{ busy ? label('savingChannel') : t('common.save') }}
        </button>
        <button v-if="form.monitor_enabled" type="submit" value="refresh" data-save-refresh class="btn btn-secondary" :disabled="busy || !form.name">
          {{ label('saveAndRefresh') }}
        </button>
      </div>
    </form>
    <p v-else-if="!error" role="status">{{ t('common.loading') }}</p>
  </BaseDialog>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useMonitorText } from './presentation'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { monitor, timezone, type Detail, type ChannelEdit } from '@/api/admin/upstreamMonitor'
const props = defineProps<{ show: boolean; id?: number }>()
const emit = defineEmits<{ close: []; saved: [refreshId?: number] }>()
const { label, problem, t } = useMonitorText()
const maxInterval = 2_147_483_647
const empty = () => ({
  name: '',
  type: 'sub2api',
  site_url: '',
  username: '',
  currency: 'USD',
  timezone: timezone(),
  monitor_enabled: true,
  notes: '',
  credential: '',
  refreshToken: '',
  newAPIUserId: '',
  tokenKind: 'access_token' as 'access_token' | 'cookie',
  credential_mode: 'password' as 'token' | 'password',
  tags: '',
  threshold: '',
  multiplier: '',
  recharge_multiplier_mode: 'divide' as Detail['RechargeMultiplierMode'],
  subscription_enabled: false,
  only_created_key_groups_enabled: false,
  ignore_announcements: false,
  interval: '' as number | ''
})
const form = ref(empty()),
  error = ref(''),
  busy = ref(false),
  ready = ref(false),
  original = shallowRef<Detail>()
const originalMode = ref<'password' | 'token'>('password')
const hasCredential = ref(false)
const tokenRequired = computed(() => !props.id || originalMode.value !== 'token' || Boolean(
  form.value.credential.trim() || form.value.refreshToken.trim() || form.value.newAPIUserId
))
const secretLabel = computed(() => {
  if (form.value.credential_mode === 'password') return 'password'
  if (form.value.type === 'sub2api') return 'token'
  return form.value.tokenKind === 'cookie' ? 'sessionCookie' : 'newapiAccessToken'
})
watch([() => form.value.type, () => form.value.credential_mode, () => form.value.tokenKind], () => {
  form.value.credential = ''
  form.value.refreshToken = ''
  form.value.newAPIUserId = ''
  error.value = ''
})
let seq = 0
onBeforeUnmount(() => { seq++ })
function close() {
  if (!busy.value) emit('close')
}
async function init() {
  const n = ++seq
  ready.value = false
  error.value = ''
  original.value = undefined
  form.value = empty()
  originalMode.value = 'password'
  hasCredential.value = false
  if (!props.show) return
  try {
    if (props.id) {
      const [d, secret] = await Promise.all([
        monitor.detail(props.id),
        monitor.credential(props.id)
      ])
      if (n !== seq) return
      originalMode.value = secret.credential_mode === 'token' ? 'token' : 'password'
      hasCredential.value = secret.has_credential
      original.value = d
      form.value = {
        ...empty(),
        name: d.Name,
        type: d.Type,
        site_url: d.SiteURL,
        username: '',
        currency: d.Currency,
        timezone: d.Timezone,
        monitor_enabled: d.MonitorEnabled,
        notes: d.Notes,
        credential: '',
        credential_mode: originalMode.value,
        tags: (d.Tags || []).join(', '),
        threshold: d.BalanceThreshold ?? '',
        multiplier: d.RechargeMultiplier ?? '',
        recharge_multiplier_mode: d.RechargeMultiplierMode ?? 'divide',
        subscription_enabled: d.SubscriptionEnabled,
        only_created_key_groups_enabled: d.OnlyCreatedKeyGroupsEnable,
        ignore_announcements: d.IgnoreAnnouncements,
        interval: d.RefreshIntervalSeconds ?? ''
      }
    }
    ready.value = true
  } catch (e) {
    if (n === seq) error.value = problem(e)
  }
}
watch([() => props.show, () => props.id], init, { immediate: true })
async function save(event: SubmitEvent) {
  if (busy.value || !ready.value) return
  busy.value = true
  error.value = ''
  const f = form.value,
    d = original.value
  const request = seq
  const body: ChannelEdit = { monitor_enabled: f.monitor_enabled, notes: f.notes }
  try {
    if (f.credential_mode === 'password' && f.username) body.username = f.username
    if (f.credential_mode === 'token' && tokenRequired.value) {
      const secret = f.credential.trim()
      if (!secret) {
        error.value = label('replaceCredential')
        return
      }
      if (f.type === 'newapi') {
        const userId = /^\d+$/.test(f.newAPIUserId) ? BigInt(f.newAPIUserId) : 0n
        if (userId === 0n || userId > 9_223_372_036_854_775_807n) {
          error.value = label('validNewAPIId')
          return
        }
        body.credential = JSON.stringify({ [f.tokenKind]: secret, user_id: f.newAPIUserId })
      } else {
        const refreshToken = f.refreshToken.trim()
        body.credential = JSON.stringify({ access_token: secret, ...(refreshToken ? { refresh_token: refreshToken } : {}) })
      }
    } else if (f.credential_mode === 'password' && f.credential.trim()) {
      body.credential = f.credential
    } else if (f.credential_mode !== originalMode.value) {
      error.value = label('replaceCredential')
      return
    }
    if (body.credential) body.credential_mode = f.credential_mode
    body.tags = [
      ...new Set(
        f.tags
          .split(/[,，]/)
          .map((tag) => tag.trim())
          .filter(Boolean)
      )
    ]
    body.balance_threshold = f.threshold || null
    body.recharge_multiplier = f.multiplier || null
    body.recharge_multiplier_mode = f.recharge_multiplier_mode
    body.subscription_enabled = f.type === 'sub2api' && f.subscription_enabled
    body.only_created_key_groups_enabled = f.only_created_key_groups_enabled
    body.ignore_announcements = f.ignore_announcements
    if (f.interval !== '') {
      if (!Number.isInteger(f.interval) || f.interval < 1 || f.interval > maxInterval) {
        error.value = label('defaultRefreshInvalid', { max: maxInterval })
        return
      }
      if (f.interval !== d?.RefreshIntervalSeconds) body.refresh_interval_seconds = f.interval
    } else if (d?.RefreshIntervalSeconds != null) body.refresh_interval_seconds = null
    if (d?.Name !== f.name) body.name = f.name
    if (d?.SiteURL !== f.site_url) body.site_url = f.site_url
    let savedId = d?.ID
    if (d) await monitor.patch(d.ID, d.Revision, body)
    else {
      new Intl.DateTimeFormat('en', { timeZone: f.timezone })
      const created = await monitor.create({
        ...body,
        type: f.type,
        currency: f.currency.toUpperCase(),
        timezone: f.timezone
      })
      savedId = created.data?.ID
    }
    if (request !== seq) return
    f.credential = ''
    f.refreshToken = ''
    const refreshAfterSave = (event.submitter as HTMLButtonElement | null)?.value === 'refresh'
    emit('saved', refreshAfterSave && f.monitor_enabled ? savedId : undefined)
  } catch (e) {
    if (request !== seq) return
    const status = (e as { status?: number })?.status
    error.value = body.credential && status !== 409 && status !== 0 ? label('credentialSaveFailed') : problem(e)
  } finally {
    busy.value = false
  }
}
</script>
