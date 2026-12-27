<template>
  <AppLayout>
    <div class="min-w-0 space-y-6">
      <BalanceOverview :version="version" />
      <section class="space-y-4">
        <header class="flex flex-wrap items-center justify-between gap-3">
          <h2 class="text-lg font-semibold">{{ label('channels') }}</h2>
          <div class="flex flex-wrap gap-2">
            <button class="btn btn-secondary" :disabled="busy || loading" @click="refresh()">
              {{ label('allRefresh') }}
            </button>
            <button class="btn btn-primary" :disabled="busy" @click="openForm()">
              {{ label('add') }}
            </button>
          </div>
        </header>
        <div class="flex flex-wrap gap-2">
          <input
            v-model.trim="search"
            class="input min-w-0 flex-1 basis-48"
            type="search"
            :aria-label="label('search')"
            :placeholder="label('search')"
          />
          <select v-model="status" class="input sm:w-auto" :aria-label="label('all')">
            <option v-for="key in ['all', 'enabled', 'paused']" :key="key" :value="key">
              {{ label(key) }}
            </option>
          </select>
          <select v-model="sort" class="input sm:w-auto" :aria-label="label('default')">
            <option
              v-for="key in ['default', 'name', 'balanceSort', 'spendSort']"
              :key="key"
              :value="key"
            >
              {{ label(key) }}
            </option>
          </select>
        </div>
        <p v-if="error" role="alert">
          {{ error }}
          <button class="btn btn-secondary btn-sm" @click="reload">{{ label('reload') }}</button>
        </p>
        <div v-if="messages.length" role="status" class="card p-3 text-sm">
          <p v-for="(msg, i) in messages" :key="i">{{ msg }}</p>
        </div>
        <p v-if="loading || busy" role="status">{{ t('common.loading') }}</p>
        <p v-if="!loading && !error && !visible.length" class="card p-8 text-center">
          {{ label(items.length || search || status !== 'all' ? 'notFound' : 'empty') }}
        </p>
        <div class="grid gap-4 md:grid-cols-2 2xl:grid-cols-3">
          <ChannelCard
            v-for="item in visible"
            :key="item.id"
            :item="item"
            :busy="busy || loading"
            @open="selected = item"
            @act="act(item, $event)"
          />
        </div>
        <Pagination
          v-if="total > pageSize"
          v-model:page="page"
          :total="total"
          :page-size="pageSize"
          :page-size-options="[12, 24, 48, 96]"
          @update:page-size="changePageSize"
        />
      </section>
      <ChannelDetails :item="selected" @close="selected = undefined" />
      <ChannelForm
        :show="editing"
        :id="editId"
        @close="editing = false"
        @saved="onSaved"
      />
      <ConfirmDialog
        danger
        :show="!!removing"
        :title="t('common.delete')"
        :message="label('remove', { name: removing?.name || '' })"
        :confirm-text="t('common.delete')"
        @cancel="removing = undefined"
        @confirm="remove"
      />
    </div>
  </AppLayout>
</template>
<script setup lang="ts">
import { computed, ref, onMounted, onBeforeUnmount, watch } from 'vue'
import Pagination from '@/components/common/Pagination.vue'
import AppLayout from '@/components/layout/AppLayout.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import BalanceOverview from '@/components/admin/upstreamMonitor/BalanceOverview.vue'
import ChannelCard from '@/components/admin/upstreamMonitor/ChannelCard.vue'
import ChannelDetails from '@/components/admin/upstreamMonitor/ChannelDetails.vue'
import ChannelForm from '@/components/admin/upstreamMonitor/ChannelForm.vue'
import { useMonitorText } from '@/components/admin/upstreamMonitor/presentation'
import { monitor, type Summary } from '@/api/admin/upstreamMonitor'
const { label, t, problem, time, refreshIssue } = useMonitorText()
const items = ref<Summary[]>([]),
  selected = ref<Summary>(),
  removing = ref<Summary>(),
  editing = ref(false),
  editId = ref<number>(),
  messages = ref<string[]>([])
const error = ref(''),
  loading = ref(false),
  busy = ref(false),
  version = ref(0),
  search = ref(''),
  status = ref('all'),
  sort = ref('default')
const page = ref(1)
const pageSize = ref(24)
const total = ref(0)
// Small lists already in memory can be filtered immediately. Once the list
// spans multiple pages the server must filter and order the whole result.
const serverFiltered = ref(false)
const visible = computed(() => {
  if (serverFiltered.value) return items.value
  const q = search.value.toLowerCase()
  const showing = items.value.filter(
    (i) =>
      (status.value === 'all' || i.monitor_enabled === (status.value === 'enabled')) &&
      [i.name, i.display_name, i.site_url, i.type].some((s) => s?.toLowerCase().includes(q))
  )
  if (sort.value === 'name') showing.sort((a, b) => a.name.localeCompare(b.name))
  if (sort.value === 'balanceSort' || sort.value === 'spendSort') {
    const k = sort.value === 'balanceSort' ? 'balance' : 'today_spent'
    showing.sort((a, b) => {
      const x = a[k],
        y = b[k]
      return (
        x.currency.localeCompare(y.currency) ||
        (x.value === null
          ? y.value === null
            ? 0
            : 1
          : y.value === null
            ? -1
            : Number(y.value) - Number(x.value))
      )
    })
  }
  return showing
})
let seq = 0
function changePageSize(size: number) {
  pageSize.value = size
  page.value = 1
}
watch([search, status, sort], () => {
  if (!serverFiltered.value) return
  if (page.value !== 1) page.value = 1
  else void list()
})
watch([page, pageSize], () => void list())
onBeforeUnmount(() => { seq++ })
async function list() {
  const n = ++seq
  loading.value = true
  error.value = ''
  try {
    const remote = serverFiltered.value
    const data = await monitor.channelPage(
      page.value, pageSize.value,
      remote ? search.value : '', remote ? status.value : 'all', remote ? sort.value : 'default'
    )
    if (n !== seq) return
    total.value = data.total ?? data.items.length
    if (page.value > data.pages && page.value > 1) {
      page.value = Math.max(1, data.pages)
      return
    }
    if (!remote && total.value > pageSize.value) {
      serverFiltered.value = true
      if (search.value || status.value !== 'all' || sort.value !== 'default') {
        await list()
        return
      }
    }
    items.value = data.items
  } catch (e) {
    if (n === seq) error.value = problem(e)
  } finally {
    if (n === seq) loading.value = false
  }
}
function onSaved() {
  editing.value = false
  void reload()
}
function reload() {
  version.value++
  messages.value = []
  return list()
}
onMounted(list)
async function perform(work: () => Promise<unknown>) {
  if (busy.value) return
  busy.value = true
  messages.value = []
  error.value = ''
  try {
    await work()
    version.value++
    await list()
  } catch (e) {
    error.value = problem(e)
  } finally {
    busy.value = false
  }
}
function refresh(id?: number) {
  return perform(async () => {
    const results = await monitor.refresh(id)
    messages.value = results.map((r) => {
      const name = items.value.find((i) => i.id === r.channel_id)?.name ?? r.channel_id
      const state = r.persist_error
        ? label('persistFailed')
        : r.last_error
          ? refreshIssue(r.last_error)
          : r.merged
            ? label('refreshPending')
            : r.applied && !r.canceled
              ? label('refreshed')
              : label('refreshFailed')
      return `${name} · ${state} · ${label('last')} ${time(r.last_success_at)}`
    })
  })
}
function openForm(id?: number) {
  editId.value = id
  editing.value = true
}
function act(item: Summary, action: string) {
  switch (action) {
    case 'edit':
      return openForm(item.id)
    case 'refresh':
      return refresh(item.id)
    case 'toggle':
      return perform(() =>
        monitor.patch(item.id, item.revision, { monitor_enabled: !item.monitor_enabled })
      )
    case 'delete':
      removing.value = item
  }
}
function remove() {
  const id = removing.value?.id
  removing.value = undefined
  if (id) return perform(() => monitor.remove(id))
}
</script>
