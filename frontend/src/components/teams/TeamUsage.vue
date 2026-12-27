<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import DataTable from '@/components/common/DataTable.vue'
import { teamScope, type TeamUsageFilters, type Usage } from '@/api/teamCollaboration'
import TeamPager from './TeamPager.vue'
import TeamState from './TeamState.vue'
import { useTeam, useSnapshot, money, when } from './useTeam'

const props = defineProps<{ id: number; admin?: boolean; summary?: Usage; personal?: boolean }>()
const emit = defineEmits<{ denied: [] }>()
const { tr, label, columns, resultCount } = useTeam()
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
  <div class="min-w-0 space-y-5">
    <form v-if="!summary" class="flex flex-wrap items-end gap-3" @submit.prevent="apply">
      <label class="min-w-0 text-sm font-medium">
        {{ tr('start') }}
        <input v-model="start" type="date" class="input mt-1" :max="end" required />
      </label>
      <label class="min-w-0 text-sm font-medium">
        {{ tr('end') }}
        <input v-model="end" type="date" class="input mt-1" :min="start" required />
      </label>
      <label class="min-w-0 text-sm font-medium" v-if="!personal">
        {{ tr('requestMember') }}
        <select v-model="member" class="input mt-1">
          <option :value="undefined">{{ tr('allMembers') }}</option>
          <option v-for="m in usage?.members" :key="m.user_id" :value="m.user_id">
            {{ m.username || m.email }} #{{ m.user_id }}
          </option>
          <option v-if="member && !usage?.members.some(m => m.user_id === member)" :value="member">
            #{{ member }}
          </option>
        </select>
      </label>
      <label class="min-w-0 text-sm font-medium">
        {{ tr('requestModel') }}
        <input v-model="model" class="input mt-1" type="text" />
      </label>
      <button class="btn btn-secondary" :disabled="loading">{{ tr('filter') }}</button>
    </form>
    <TeamState v-if="!usage" :error="error" @retry="reload" />
    <template v-else>
      <dl v-if="!summary" class="card grid grid-cols-2 gap-4 p-4 sm:grid-cols-3 2xl:grid-cols-6">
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
          class="team-surface"
        >
          <dt class="team-cell-detail">{{ tr(String(key)) }}</dt>
          <dd class="font-semibold tabular-nums">{{ val }}</dd>
        </div>
      </dl>
      <section class="space-y-3">
        <div class="flex flex-wrap items-baseline justify-between gap-2">
          <h3 class="text-lg font-semibold">{{ tr(personal ? 'spent' : 'ranking') }}</h3>
          <p class="team-cell-detail tabular-nums">{{ usage.start_date }} – {{ usage.end_date }}</p>
        </div>
        <p v-if="personal && !summary" class="text-sm text-gray-600 dark:text-gray-400">{{ tr('selfOnly') }}</p>
        <DataTable
          class="team-table"
          :columns="columns(['member', 'requests', ...(!summary ? ['input', 'output', 'cache', 'total'] : []), 'cost'])"
          :data="summary ? usage.members?.slice(0, 5) ?? [] : usage.members ?? []"
          row-key="user_id"
        >
          <template #cell-member="{ row }">
            <div class="team-cell-text">
              <strong>{{ row.username || row.email || '#' + row.user_id }}</strong>
              <span class="team-cell-detail">{{ label(row.role) }} · #{{ row.user_id }}</span>
            </div>
          </template>
          <template #cell-requests="{ row }"><span class="tabular-nums">{{ row.requests }}</span></template>
          <template #cell-input="{ row }"><span class="tabular-nums">{{ row.input_tokens }}</span></template>
          <template #cell-output="{ row }"><span class="tabular-nums">{{ row.output_tokens }}</span></template>
          <template #cell-cache="{ row }"><span class="tabular-nums">{{ row.cache_tokens }}</span></template>
          <template #cell-total="{ row }"><span class="tabular-nums">{{ money(row.total_cost) }}</span></template>
          <template #cell-cost="{ row }"><span class="tabular-nums">{{ money(row.actual_cost) }}</span></template>
          <template #empty>{{ tr('noUsage') }}</template>
        </DataTable>
      </section>
      <section v-if="history" class="space-y-3">
        <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h3 class="text-lg font-semibold">{{ tr('history') }}</h3>
          <p class="team-cell-detail tabular-nums">{{ resultCount(history.total) }}</p>
        </div>
        <DataTable
          class="team-table"
          :columns="columns(['time', 'member', 'requestModel', 'keyId', 'tokens', 'cost'])"
          :data="history.items ?? []"
          row-key="id"
        >
          <template #cell-time="{ row }">
            <div class="team-cell-text tabular-nums">
              {{ when(row.created_at) }}<code class="team-cell-detail">{{ row.request_id }}</code>
            </div>
          </template>
          <template #cell-member="{ row }">#{{ row.user_id }}</template>
          <template #cell-requestModel="{ row }"><span class="team-cell-text">{{ row.model }}</span></template>
          <template #cell-keyId="{ row }">#{{ row.api_key_id }}</template>
          <template #cell-tokens="{ row }"><span class="tabular-nums">{{ row.tokens }}</span></template>
          <template #cell-cost="{ row }"><span class="tabular-nums">{{ money(row.actual_cost) }}</span></template>
          <template #empty>{{ tr('noRequests') }}</template>
        </DataTable>
        <TeamPager v-model="page" :total="history.total" />
      </section>
    </template>
  </div>
</template>
