<template>
  <section
    data-monitor-email
    class="card space-y-5 p-5 text-sm"
    @keydown.enter="preventOuterSubmit"
  >
    <header class="flex flex-wrap items-center justify-between gap-3">
      <h3 class="text-base font-semibold">{{ label('rules') }}</h3>
      <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="reload">
        {{ label('reload') }}
      </button>
    </header>
    <div v-if="status" role="status" class="flex flex-wrap gap-3">
      <strong v-if="status.undelivered">
        {{ label('undelivered', { n: status.undelivered }) }}
      </strong>
      <strong v-if="status.pending">{{ label('pending', { n: status.pending }) }}</strong>
      <strong v-if="status.dead">{{ label('dead', { n: status.dead }) }}</strong>
      <span>{{ label('sent', { n: status.sent }) }}</span>
      <p v-if="status.last_error" class="break-all">
        {{
          status.last_error.includes('EMAIL_NOT_CONFIGURED')
            ? label('smtpMissing')
            : status.last_error
        }}
      </p>
    </div>
    <fieldset v-if="mail" :disabled="busy" class="min-w-0 space-y-4" @input="saved = false">
      <h4 class="font-medium">{{ label('shared') }}</h4>
      <p class="break-all">{{ mail.shared_recipients_masked?.join(' · ') || label('none') }}</p>
      <div class="flex flex-wrap gap-2">
        <button type="button" class="btn btn-secondary btn-sm" @click="toggleRecipients()">
          {{ shared === undefined ? label('replace') : t('common.cancel') }}
        </button>
        <button
          v-if="mail.shared_recipients_masked.length"
          type="button"
          class="btn btn-secondary btn-sm"
          @click="clearShared"
        >
          {{ label('clear') }}
        </button>
      </div>
      <textarea
        v-if="typeof shared === 'string'"
        v-model="shared"
        data-shared
        class="input"
        :aria-label="label('shared')"
        :placeholder="label('addresses')"
      />
      <strong v-if="shared === null">{{ label('clear') }}</strong>
      <article
        v-for="(draft, index) in drafts"
        :key="draft.key"
        class="space-y-4 rounded-xl border border-gray-500/25 p-4"
      >
        <div class="flex flex-wrap items-center gap-3">
          <input
            v-model="draft.rule.name"
            class="input min-w-0 flex-1 basis-52"
            :aria-label="label('ruleName')"
            :placeholder="label('ruleName')"
            maxlength="128"
          />
          <label class="flex items-center gap-2">
            <input v-model="draft.rule.enabled" type="checkbox" data-rule-enabled />
            {{ label('active') }}
          </label>
          <button type="button" class="btn btn-secondary btn-sm" @click="remove(index)">
            {{ t('common.delete') }}
          </button>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <span class="break-all">{{ label('recipients') }} · {{ draft.masked.join(' · ') }}</span>
          <button
            v-if="draft.rule.id"
            type="button"
            class="btn btn-secondary btn-sm"
            @click="toggleRecipients(draft)"
          >
            {{ draft.addresses === undefined ? label('replace') : t('common.cancel') }}
          </button>
        </div>
        <textarea
          v-if="draft.addresses !== undefined"
          v-model="draft.addresses"
          class="input"
          :aria-label="label('recipients')"
          :placeholder="label('addresses')"
        />
        <fieldset class="flex min-w-0 flex-wrap gap-3">
          <legend class="mb-2 font-medium">
            {{ label('events') }} {{ !draft.rule.events.length ? ' · ' + label('allEvents') : '' }}
          </legend>
          <label
            v-for="event in mail.supported_events"
            :key="event"
            class="flex items-center gap-2"
          >
            <input v-model="draft.rule.events" type="checkbox" :value="event" />
            {{ label(event) }}
          </label>
        </fieldset>
        <fieldset class="flex min-w-0 flex-wrap gap-3">
          <legend class="mb-2 font-medium">
            {{ label('channel') }}
            {{ !draft.rule.channel_ids.length ? ' · ' + label('allChannels') : '' }}
          </legend>
          <label
            v-for="id in missingChannels(draft.rule.channel_ids)"
            :key="id"
            data-missing-channel
            class="flex items-center gap-2 break-all"
          >
            <input type="checkbox" checked disabled />
            {{ label('retiredChannel') }} #{{ id }}
          </label>
          <label v-for="c in channels" :key="c.id" class="flex items-center gap-2 break-all">
            <input v-model="draft.rule.channel_ids" type="checkbox" :value="c.id" />
            {{ c.name }}
          </label>
        </fieldset>
        <select v-model="draft.rule.mode" class="input" :aria-label="label('groups')">
          <option value="all">{{ label('allGroups') }}</option>
          <option value="groups">{{ label('specified') }}</option>
        </select>
        <label v-if="draft.rule.mode === 'groups'" class="block">
          {{ label('groupKeys') }}
          <input v-model="draft.groups" class="input" />
        </label>
        <details>
          <summary class="cursor-pointer font-medium">{{ label('limits') }}</summary>
          <div class="mt-3 grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
            <label v-for="key in limits" :key="key">
              {{ label(key) }}
              <input
                v-model.number="draft.rule.thresholds[key]"
                type="number"
                min="0"
                :max="key.startsWith('subscription_') && key.endsWith('percent') ? 100 : undefined"
                step="any"
                class="input"
              />
            </label>
          </div>
        </details>
      </article>
      <div class="flex flex-wrap justify-between gap-2">
        <button type="button" class="btn btn-secondary" data-add-rule @click="add">
          {{ label('addRule') }}
        </button>
        <button type="button" class="btn btn-primary" data-save-mail @click="save">
          {{ label('save') }}
        </button>
      </div>
    </fieldset>
    <p v-if="busy" role="status">{{ t('common.loading') }}</p>
    <p v-if="error" role="alert" class="break-all">{{ error }}</p>
    <p v-if="saved" role="status">{{ label('saved') }}</p>
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import {
  monitor,
  type Rule,
  type Summary,
  type Mail,
  type MailUpdate
} from '@/api/admin/upstreamMonitor'
import { useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
interface Draft {
  key: number
  rule: Rule
  masked: string[]
  addresses?: string
  groups: string
}
const limits = [
  'subscription_daily_remaining_percent',
  'subscription_weekly_remaining_percent',
  'subscription_monthly_remaining_percent',
  'subscription_expiry_hours',
  'min_rate_change_percent',
  'balance_low_cooldown_minutes'
]
const { label, t, problem } = useMonitorText()
const mail = ref<Mail>(),
  channels = ref<Summary[]>([]),
  drafts = ref<Draft[]>([]),
  shared = ref<string | null>(),
  error = ref(''),
  saved = ref(false),
  busy = ref(false)
const status = computed(() => mail.value?.delivery_status)
let serial = 0,
  baseline = ''
function missingChannels(ids: number[]) {
  return ids.filter((id) => !channels.value.some((channel) => channel.id === id))
}
function preventOuterSubmit(e: KeyboardEvent) {
  if (e.target instanceof HTMLInputElement) e.preventDefault()
}
function apply(view: Mail) {
  mail.value = view
  shared.value = undefined
  drafts.value = view.rules.map((r) => ({
    key: ++serial,
    masked: r.recipients_masked ?? [],
    groups: (r.groups ?? []).join(', '),
    rule: {
      id: r.id,
      revision: r.revision,
      name: r.name,
      enabled: r.enabled,
      mode: r.mode,
      events: [...(r.events ?? [])],
      groups: [...(r.groups ?? [])],
      channel_ids: [...(r.channel_ids ?? [])],
      thresholds: { ...r.thresholds }
    }
  }))
  baseline = JSON.stringify(drafts.value)
}
function toggleRecipients(draft?: Draft) {
  if (draft) draft.addresses = draft.addresses === undefined ? '' : undefined
  else shared.value = shared.value === undefined ? '' : undefined
  saved.value = false
}
function add() {
  saved.value = false
  drafts.value.push({
    key: ++serial,
    addresses: '',
    masked: [],
    groups: '',
    rule: {
      name: '',
      mode: 'all',
      groups: [],
      channel_ids: [],
      events: [],
      thresholds: {},
      enabled: true
    }
  })
}
function remove(index: number) {
  if (window.confirm(label('confirmDelete'))) {
    drafts.value.splice(index, 1)
    saved.value = false
  }
}
function clearShared() {
  if (window.confirm(label('confirmClear'))) {
    shared.value = null
    saved.value = false
  }
}
async function reload() {
  if (busy.value) return
  if (
    mail.value &&
    (shared.value !== undefined || baseline !== JSON.stringify(drafts.value)) &&
    !window.confirm(label('discard'))
  )
    return
  busy.value = true
  error.value = ''
  saved.value = false
  const [rules, list] = await Promise.allSettled([monitor.mail(), monitor.channels()])
  busy.value = false
  if (rules.status === 'fulfilled') apply(rules.value)
  else error.value = problem(rules.reason)
  if (list.status === 'fulfilled') channels.value = list.value
  else error.value = problem(list.reason)
}
function split(s: string) {
  return s
    .split(/[,，;；\n]/)
    .map((v) => v.trim())
    .filter(Boolean)
}
function addresses(s: string) {
  const values = split(s)
  if (!values.length || values.some((a) => a.includes('*') || !/^\S+@[^\s@]+\.[^\s@]+$/.test(a)))
    throw new Error(label('invalid'))
  return values
}
function serialize(d: Draft) {
  const r = d.rule,
    groups = r.mode === 'groups' ? split(d.groups) : [],
    thresholds = { ...r.thresholds }
  if (!r.name.trim() || (r.mode === 'groups' && !groups.length)) throw new Error(label('invalid'))
  for (const key of limits) {
    const v = thresholds[key]
    if (v === '' || v == null) delete thresholds[key]
    else if (
      !Number.isFinite(Number(v)) ||
      Number(v) < 0 ||
      (key.startsWith('subscription_') && key.endsWith('percent') && Number(v) > 100)
    )
      throw new Error(label('invalid'))
  }
  return {
    ...r,
    thresholds,
    groups,
    ...(d.addresses !== undefined ? { recipients: addresses(d.addresses) } : {})
  }
}
// Retain the preflight check for servers predating the collection version.
async function checkChanges(body: MailUpdate) {
  const previous = mail.value!
  const latest = await monitor.mail()
  if (body.rules) {
    const revisions = new Map(latest.rules.map((r) => [r.id, r.revision]))
    const kept = new Set(body.rules.map((r) => r.id))
    if (
      previous.rules.length !== latest.rules.length ||
      previous.rules.some(
        (r) => !revisions.has(r.id) || (!kept.has(r.id) && revisions.get(r.id) !== r.revision)
      )
    )
      throw new Error(label('conflict'))
  }
  if (
    body.shared_recipients !== undefined &&
    JSON.stringify(previous.shared_recipients_masked) !==
      JSON.stringify(latest.shared_recipients_masked)
  )
    throw new Error(label('conflict'))
}
async function save() {
  if (busy.value) return
  busy.value = true
  saved.value = false
  error.value = ''
  try {
    const body: MailUpdate = {}
    if (shared.value !== undefined)
      body.shared_recipients = shared.value === null ? [] : addresses(shared.value)
    if (JSON.stringify(drafts.value) !== baseline) body.rules = drafts.value.map(serialize)
    if (!body.rules && body.shared_recipients === undefined) return
    if (mail.value?.collection_version) body.collection_version = mail.value.collection_version
    else await checkChanges(body)
    apply(await monitor.saveMail(body))
    saved.value = true
  } catch (e) {
    error.value = problem(e)
  } finally {
    busy.value = false
  }
}
onMounted(reload)
</script>
