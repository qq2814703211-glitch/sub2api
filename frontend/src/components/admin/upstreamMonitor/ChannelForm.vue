<template>
  <BaseDialog :show="show" :title="label(id ? 'edit' : 'add')" width="wide" @close="close">
    <p v-if="error" role="alert">
      {{ error }}
      <button v-if="!ready" class="btn btn-secondary" @click="init">{{ label('retry') }}</button>
    </p>
    <form v-if="ready" class="grid gap-4 sm:grid-cols-2" @submit.prevent="save">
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
        {{
          label(form.type === 'newapi' && form.credential_mode === 'token' ? 'newapiId' : 'user')
        }}
        <input
          v-model.trim="form.username"
          class="input"
          maxlength="200"
          autocomplete="off"
          :placeholder="id ? label('unchanged') : ''"
        />
      </label>
      <label>
        {{ label('credentialMode') }}
        <select v-model="form.credential_mode" data-credential-mode class="input">
          <option value="password">{{ label('password') }}</option>
          <option value="token">{{ label('token') }}</option>
        </select>
      </label>
      <label>
        {{ label(form.credential_mode) }}
        <input
          v-model="form.credential"
          type="password"
          data-credential
          autocomplete="new-password"
          class="input"
          :required="!!id && originalMode !== form.credential_mode"
          :placeholder="id && originalMode === form.credential_mode ? label('unchanged') : ''"
        />
        <small v-if="id && originalMode !== form.credential_mode">{{
          label('replaceCredential')
        }}</small>
      </label>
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
        {{ label('interval') }}
        <input
          v-model.number="form.interval"
          min="1"
          type="number"
          class="input"
          :placeholder="id ? label('unchanged') : label('defaultInterval')"
        />
      </label>
      <label class="flex items-center gap-2">
        <input v-model="form.monitor_enabled" type="checkbox" />
        {{ label('monitor') }}
      </label>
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
        {{ label('tags') }}
        <input v-model.trim="form.tags" class="input" />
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
      <label class="sm:col-span-2">
        {{ label('notes') }}
        <textarea v-model="form.notes" class="input" maxlength="2000" />
      </label>
      <div class="flex justify-end gap-2 sm:col-span-2">
        <button class="btn btn-secondary" type="button" :disabled="busy" @click="close">
          {{ t('common.cancel') }}
        </button>
        <button class="btn btn-primary" :disabled="busy || !form.name">
          {{ t('common.save') }}
        </button>
      </div>
    </form>
    <p v-else-if="!error">{{ t('common.loading') }}</p>
  </BaseDialog>
</template>
<script setup lang="ts">
import { ref, watch } from 'vue'
import { useMonitorText } from './presentation'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { monitor, timezone, type Detail, type ChannelEdit } from '@/api/admin/upstreamMonitor'
const props = defineProps<{ show: boolean; id?: number }>()
const emit = defineEmits<{ close: []; saved: [] }>()
const { label, problem, t } = useMonitorText()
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
  original = ref<Detail>()
const originalMode = ref('password')
let seq = 0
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
  if (!props.show) return
  try {
    if (props.id) {
      const [d, secret] = await Promise.all([
        monitor.detail(props.id),
        monitor.credential(props.id)
      ])
      if (n !== seq) return
      originalMode.value = secret.credential_mode
      original.value = d
      form.value = {
        name: d.Name,
        type: d.Type,
        site_url: d.SiteURL,
        username: '',
        currency: d.Currency,
        timezone: d.Timezone,
        monitor_enabled: d.MonitorEnabled,
        notes: d.Notes,
        credential: '',
        credential_mode: secret.credential_mode,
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
watch(() => [props.show, props.id], init, { immediate: true })
async function save() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  const f = form.value,
    d = original.value
  try {
    const body: ChannelEdit = { monitor_enabled: f.monitor_enabled, notes: f.notes }
    if (f.username) body.username = f.username
    if (f.credential.trim()) {
      body.credential = f.credential
      body.credential_mode = f.credential_mode
    } else if (f.credential_mode !== originalMode.value) {
      error.value = label('replaceCredential')
      return
    }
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
    if (f.interval !== '') body.refresh_interval_seconds = f.interval
    else if (d?.RefreshIntervalSeconds) body.refresh_interval_seconds = null
    if (d?.Name !== f.name) body.name = f.name
    if (d?.SiteURL !== f.site_url) body.site_url = f.site_url
    if (d) await monitor.patch(d.ID, d.Revision, body)
    else {
      new Intl.DateTimeFormat('en', { timeZone: f.timezone })
      await monitor.create({
        ...body,
        type: f.type,
        currency: f.currency.toUpperCase(),
        timezone: f.timezone
      })
    }
    f.credential = ''
    emit('saved')
  } catch (e) {
    error.value = problem(e)
  } finally {
    busy.value = false
  }
}
</script>
