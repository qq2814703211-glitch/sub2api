<script setup lang="ts">
import { computed, defineAsyncComponent, ref } from 'vue'
import { workspace, type Detail, type TeamKey } from '@/api/teamCollaboration'
import { getAvailable } from '@/api/groups'
import { useAppStore } from '@/stores/app'
import TeamPager from './TeamPager.vue'
import TeamState from './TeamState.vue'
import TeamDialog from './TeamDialog.vue'
import TeamReceipt from './TeamReceipt.vue'
import { money, when, expired, useAction, useTeam, useSnapshot } from './useTeam'
const UseKeyModal = defineAsyncComponent(() => import('@/components/keys/UseKeyModal.vue'))
const props = defineProps<{ team: Detail; manager: boolean }>()
const emit = defineEmits<{ denied: [] }>()
const app = useAppStore()
const windowOrigin = window.location.origin
const api = workspace(props.team.id)
const { tr, label, quota } = useTeam()
const writable = computed(
  () => props.team.status === 'active' && (props.manager || props.team.allow_member_key_creation),
)
const page = ref(1),
  status = ref('')
const {
  value: keys,
  error,
  reload,
} = useSnapshot(
  () => api.keys(page.value, status.value),
  [page],
  () => emit('denied'),
)
const {
  value: groups,
  error: groupError,
  reload: loadGroups,
} = useSnapshot(async () =>
  (await getAvailable()).filter((g) => g.status === 'active' && g.subscription_type !== 'subscription'),
)
function group(id: number | null) {
  return groups.value?.find((g) => g.id === id)
}
const { busy, run } = useAction(() => emit('denied'))
const editing = ref(false),
  selected = ref<TeamKey>(),
  receipt = ref(''),
  using = ref(false)
const op = ref<'deleteKey' | 'enable' | 'disable' | 'reset'>('deleteKey')
const limits = [
  ['rate_limit_5h', 'limit5'],
  ['rate_limit_1d', 'limit1'],
  ['rate_limit_7d', 'limit7'],
] as const
const draft = ref(fields())
function fields(key?: TeamKey) {
  return {
    name: key?.name ?? '',
    group_id: key?.group_id ?? null,
    quota: key?.quota ?? 0,
    concurrency_limit: key?.concurrency_limit ?? 0,
    rate_limit_5h: key?.rate_limit_5h ?? 0,
    rate_limit_1d: key?.rate_limit_1d ?? 0,
    rate_limit_7d: key?.rate_limit_7d ?? 0,
    expires_in_days: undefined as number | undefined,
    allow: key?.ip_whitelist?.join('\n') ?? '',
    deny: key?.ip_blacklist?.join('\n') ?? '',
  }
}
function edit(key?: TeamKey) {
  draft.value = fields(key)
  selected.value = key
  editing.value = true
}
function close() {
  editing.value = false
  selected.value = undefined
}
function refresh() {
  close()
  if (page.value === 1) void reload()
  else page.value = 1
}
function save() {
  const { allow, deny, rate_limit_5h, rate_limit_1d, rate_limit_7d, expires_in_days, ...base } =
    draft.value
  const parse = (text: string) => text.split(/[\s,]+/).filter(Boolean)
  const body = { ...base, ip_whitelist: parse(allow), ip_blacklist: parse(deny) }
  const key = selected.value
  if (key) run(() => api.editKey(key.id, body), refresh)
  else
    run(
      () =>
        api.createKey({
          ...body,
          rate_limit_5h,
          rate_limit_1d,
          rate_limit_7d,
          expires_in_days: expires_in_days || undefined,
        }),
      (result) => {
        receipt.value = result.key
        refresh()
      },
    )
}
function apply(key: TeamKey) {
  run(
    () =>
      op.value === 'deleteKey'
        ? api.deleteKey(key.id)
        : api.editKey(
            key.id,
            op.value === 'reset'
              ? { reset_quota: true }
              : { status: op.value === 'enable' ? 'active' : 'disabled' },
          ),
    refresh,
  )
}
function ask(key: TeamKey, action: typeof op.value) {
  op.value = action
  selected.value = key
}
</script>

<template>
  <section class="panel stack">
    <div class="line spread">
      <div>
        <h3>{{ tr('keys') }} · {{ keys?.total ?? '—' }}</h3>
        <small v-if="!manager && !team.allow_member_key_creation">{{ tr('restricted') }}</small>
      </div>
      <div class="line">
        <select v-model="status" class="input !w-auto" :aria-label="tr('status')" @change="refresh">
          <option value="">{{ tr('all') }}</option>
          <option v-for="s in ['active', 'disabled']" :key="s" :value="s">{{ label(s) }}</option>
        </select>
        <button v-if="writable" class="btn btn-primary" @click="edit()">{{ tr('createKey') }}</button>
      </div>
    </div>
    <TeamState v-if="!keys" :error="error" @retry="reload" />
    <template v-else
      ><div v-if="keys.items?.length" class="scroller" tabindex="0">
        <table class="mobile">
          <thead>
            <tr>
              <th v-for="key in ['keyName', 'group', 'used', 'status', 'action']" :key="key">
                {{ tr(key) }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="key in keys.items" :key="key.id">
              <td class="wrap">
                <div>
                  <strong>{{ key.name }}</strong
                  ><small>{{ key.key_prefix }} · {{ tr('creator') }} #{{ key.user_id }}</small>
                </div>
              </td>
              <td :data-label="tr('group')" class="wrap">
                {{ group(key.group_id)?.name || (key.group_id ? `#${key.group_id}` : '—') }}
              </td>
              <td :data-label="tr('used')">{{ money(key.quota_used) }} / {{ quota(key.quota) }}</td>
              <td :data-label="tr('status')">
                <div>
                  {{ label(key.expires_at && expired(key.expires_at) ? 'expired' : key.status)
                  }}<small v-if="key.expires_at">{{ when(key.expires_at) }}</small>
                </div>
              </td>
              <td class="wrap">
                <div v-if="writable" class="line">
                  <button class="btn btn-secondary" @click="edit(key)">{{ tr('edit') }}</button>
                  <button
                    v-if="manager || key.status === 'active'"
                    class="btn btn-ghost"
                    @click="ask(key, key.status === 'active' ? 'disable' : 'enable')"
                  >
                    {{ tr(key.status === 'active' ? 'disable' : 'enable') }}
                  </button>
                  <button
                    v-if="manager && key.quota_used > 0"
                    class="btn btn-ghost"
                    @click="ask(key, 'reset')"
                  >
                    {{ tr('reset') }}
                  </button>
                  <button class="btn btn-ghost warn" @click="ask(key, 'deleteKey')">
                    {{ tr('deleteKey') }}
                  </button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else class="quiet">{{ tr('none') }}</p>
      <TeamPager v-model="page" :total="keys.total"
    /></template>
    <TeamDialog
      v-if="editing"
      :title="tr(selected ? 'edit' : 'createKey')"
      :disabled="!draft.name || !group(draft.group_id)"
      :busy="busy"
      :submit="tr('save')"
      @close="close"
      @confirm="save"
    >
      <label
        >{{ tr('keyName') }}<input v-model.trim="draft.name" class="input" maxlength="100" required
      /></label>
      <TeamState v-if="!groups" :error="groupError" @retry="loadGroups" />
      <label v-else
        >{{ tr('group')
        }}<select v-model="draft.group_id" class="input" required>
          <option disabled :value="null">{{ tr(groups.length ? 'pickGroup' : 'noGroup') }}</option>
          <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
        </select></label
      >
      <div class="duo">
        <label
          >{{ tr('quota')
          }}<input
            v-model.number="draft.quota"
            class="input"
            type="number"
            step="0.00000001"
            min="0"
            required
        /></label>
        <label
          >{{ tr('concurrency')
          }}<input v-model.number="draft.concurrency_limit" type="number" class="input" min="0" required
        /></label>
        <label v-for="[field, title] in limits" :key="field"
          >{{ tr(title)
          }}<input
            v-model.number="draft[field]"
            type="number"
            class="input"
            min="0"
            step="0.00000001"
            :disabled="!!selected"
            required
        /></label>
        <label v-if="!selected"
          >{{ tr('days')
          }}<input
            v-model.number="draft.expires_in_days"
            type="number"
            class="input"
            min="1"
            max="3650"
            :placeholder="tr('unlimited')"
        /></label>
      </div>
      <div class="duo">
        <label>{{ tr('allowIP') }}<textarea v-model="draft.allow" class="input" /></label
        ><label>{{ tr('blockIP') }}<textarea v-model="draft.deny" class="input" /></label></div
    ></TeamDialog>
    <TeamDialog
      v-else-if="selected"
      :title="tr(op)"
      :busy="busy"
      :danger="op !== 'enable'"
      @close="close"
      @confirm="apply(selected)"
      >{{ selected.name }} · {{ selected.key_prefix }}</TeamDialog
    >
    <TeamReceipt
      v-if="receipt && !using"
      :value="receipt"
      :title="tr('keyReceipt')"
      @close="receipt = ''"
    >
      <button class="btn btn-secondary" @click="using = true">{{ tr('use') }}</button></TeamReceipt
    >
    <UseKeyModal
      v-if="using"
      show
      :api-key="receipt"
      :base-url="app.apiBaseUrl || windowOrigin"
      :platform="group(draft.group_id)?.platform || null"
      :claude-code-only="group(draft.group_id)?.claude_code_only"
      :allow-messages-dispatch="group(draft.group_id)?.allow_messages_dispatch"
      @close="using = false"
    />
  </section>
</template>
