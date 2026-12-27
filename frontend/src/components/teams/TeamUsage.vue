<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { teamScope, type TeamUsageFilters, type Usage } from '@/api/teamCollaboration'
import TeamPager from './TeamPager.vue'
import TeamState from './TeamState.vue'
import { useTeam, useSnapshot, money, when } from './useTeam'

const props = defineProps<{ id: number; admin?: boolean; summary?: Usage; personal?: boolean }>()
const emit = defineEmits<{ denied: [] }>()
const { tr, label } = useTeam()
const start = ref('')
const end = ref('')
const model = ref('')
const member = ref<number>()
const page = ref(1)
const filters = ref<TeamUsageFilters>({})
const { value, error, reload, loading } = useSnapshot(
  async () => {
    if (props.summary) return { usage: props.summary, history: undefined }
    const scope = teamScope(props.id, props.admin)
    const query = filters.value
    const [usage, history] = await Promise.all([
      scope.usage(query.start_date, query.end_date),
      scope.requests(page.value, query),
    ])
    return { usage, history }
  },
  [page, () => props.id, () => props.summary],
  () => emit('denied'),
)
const usage = computed(() => value.value?.usage)
const history = computed(() => value.value?.history)
watch(usage, (result) => {
  if (!result || start.value) return
  start.value = result.start_date
  end.value = result.end_date
  filters.value = { start_date: start.value, end_date: end.value }
})
function apply() {
  filters.value = {
    start_date: start.value,
    end_date: end.value,
    user_id: props.personal ? undefined : member.value,
    model: model.value.trim() || undefined,
  }
  if (page.value === 1) void reload()
  else page.value = 1
}
</script>
<template>
  <div class="stack">
    <form v-if="!summary" class="line items-end" @submit.prevent="apply">
      <label>
        {{ tr('start') }}
        <input v-model="start" type="date" class="input" :max="end" required />
      </label>
      <label>
        {{ tr('end') }}
        <input v-model="end" type="date" class="input" :min="start" required />
      </label>
      <label v-if="!personal">
        {{ tr('requestMember') }}
        <select v-model="member" class="input">
          <option :value="undefined">{{ tr('allMembers') }}</option>
          <option v-for="m in usage?.members" :key="m.user_id" :value="m.user_id">
            {{ m.username || m.email }} #{{ m.user_id }}
          </option>
          <option v-if="member && !usage?.members.some(m => m.user_id === member)" :value="member">
            #{{ member }}
          </option>
        </select>
      </label>
      <label>
        {{ tr('requestModel') }}
        <input v-model="model" class="input" type="text" />
      </label>
      <button class="btn btn-secondary" :disabled="loading">{{ tr('filter') }}</button>
    </form>
    <TeamState v-if="!usage" :error="error" @retry="reload" />
    <template v-else>
      <div v-if="!summary" class="stats">
        <div
          v-for="[key, val] in [
            ['requests', usage.requests],
            ['input', usage.input_tokens],
            ['output', usage.output_tokens],
            ['cache', usage.cache_tokens],
            ['total', money(usage.total_cost)],
            ['cost', money(usage.actual_cost)],
          ]"
          :key="key"
          class="panel"
        >
          <span class="quiet">{{ tr(String(key)) }}</span
          ><strong class="figure">{{ val }}</strong>
        </div>
      </div>
      <section class="panel stack">
        <div class="line spread">
          <h3>{{ tr(personal ? 'spent' : 'ranking') }}</h3>
          <small>{{ usage.start_date }} – {{ usage.end_date }}</small>
        </div>
        <p v-if="personal && !summary" class="quiet">{{ tr('selfOnly') }}</p>
        <div v-if="usage.members?.length" class="scroller" tabindex="0">
          <table class="mobile">
            <thead>
              <tr>
                <th>{{ tr('member') }}</th>
                <th>{{ tr('requests') }}</th>
                <template v-if="!summary"
                  ><th>{{ tr('input') }}</th>
                  <th>{{ tr('output') }}</th>
                  <th>{{ tr('cache') }}</th>
                  <th>{{ tr('total') }}</th></template
                >
                <th>{{ tr('cost') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="m in summary ? usage.members.slice(0, 5) : usage.members" :key="m.user_id">
                <td class="wrap">
                  <div>
                    {{ m.username || m.email || `#${m.user_id}`
                    }}<small>{{ label(m.role) }} · #{{ m.user_id }}</small>
                  </div>
                </td>
                <td :data-label="tr('requests')">{{ m.requests }}</td>
                <template v-if="!summary"
                  ><td :data-label="tr('input')">{{ m.input_tokens }}</td>
                  <td :data-label="tr('output')">{{ m.output_tokens }}</td>
                  <td :data-label="tr('cache')">{{ m.cache_tokens }}</td>
                  <td :data-label="tr('total')">{{ money(m.total_cost) }}</td></template
                >
                <td :data-label="tr('cost')">{{ money(m.actual_cost) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <p v-else class="quiet">{{ tr('none') }}</p>
      </section>
      <section v-if="history" class="panel stack">
        <h3>{{ tr('history') }} · {{ history.total }}</h3>
        <div v-if="history.items.length" class="scroller" tabindex="0">
          <table class="mobile">
            <thead>
              <tr>
                <th v-for="key in ['time', 'member', 'requestModel', 'keyId', 'tokens', 'cost']" :key="key">
                  {{ tr(key) }}
                </th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in history.items" :key="item.id">
                <td class="wrap">
                  <div>{{ when(item.created_at) }}<small>{{ item.request_id }}</small></div>
                </td>
                <td :data-label="tr('member')">#{{ item.user_id }}</td>
                <td class="wrap" :data-label="tr('requestModel')">{{ item.model }}</td>
                <td :data-label="tr('keyId')">#{{ item.api_key_id }}</td>
                <td :data-label="tr('tokens')">{{ item.tokens }}</td>
                <td :data-label="tr('cost')">{{ money(item.actual_cost) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <p v-else class="quiet">{{ tr('none') }}</p>
        <TeamPager v-model="page" :total="history.total" />
      </section>
    </template>
  </div>
</template>
