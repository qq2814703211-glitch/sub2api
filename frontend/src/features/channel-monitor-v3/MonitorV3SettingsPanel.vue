<template>
  <section class="mx-auto w-full max-w-6xl space-y-5 px-1 py-2 sm:px-2">
    <header
      class="page-header mb-0 flex flex-wrap items-center justify-between gap-3 rounded-3xl bg-white p-5 shadow-sm ring-1 ring-gray-900/5 dark:bg-dark-800 dark:ring-dark-700 sm:p-6"
    >
      <div class="min-w-0">
        <h2 class="page-title flex items-center gap-2 text-xl font-semibold text-gray-900 dark:text-white">
          <span class="inline-flex h-8 w-8 items-center justify-center rounded-lg bg-indigo-50 text-indigo-500 dark:bg-indigo-900/30 dark:text-indigo-400">
            <Icon name="chart" size="sm" />
          </span>
          {{ t('channelMonitorV3.admin.title') }}
        </h2>
        <p class="page-description mt-1.5 text-xs text-gray-500 dark:text-gray-400">
          {{ t('channelMonitorV3.admin.description') }}
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button type="button" class="btn btn-secondary" :disabled="probing || !draft?.enabled" @click="probeNow">
          <Icon name="refresh" size="sm" />
          {{ probing ? t('channelMonitorV3.admin.probing') : t('channelMonitorV3.admin.probeNow') }}
        </button>
        <button type="button" class="btn btn-primary" :disabled="saving || !dirty" @click="save">
          <Icon name="check" size="sm" />
          {{ saving ? t('channelMonitorV3.admin.saving') : t('channelMonitorV3.admin.save') }}
        </button>
      </div>
    </header>

    <!-- Which version this page shows is decided only by the system setting;
         this banner explains that V3 keeps its own switch. -->
    <div
      class="rounded-xl border border-indigo-200 bg-indigo-50 px-4 py-3 text-sm text-indigo-900 dark:border-indigo-900/50 dark:bg-indigo-950/40 dark:text-indigo-100"
      role="status"
    >
      {{ t('channelMonitorV3.admin.independenceNotice') }}
    </div>

    <div
      v-if="loading"
      class="card flex min-h-[200px] items-center justify-center !rounded-3xl !border-0 text-sm text-gray-500 shadow-sm ring-1 ring-gray-900/5 dark:text-dark-300 dark:ring-dark-700"
    >
      <span>{{ t('channelMonitorV3.admin.loading') }}</span>
    </div>

    <template v-else-if="draft">
      <!-- Switch + cache window -->
      <div class="card divide-y divide-gray-100 !rounded-3xl !border-0 shadow-sm ring-1 ring-gray-900/5 dark:divide-dark-700 dark:!bg-dark-800 dark:ring-dark-700">
        <div class="flex flex-wrap items-center justify-between gap-4 px-5 py-4">
          <div class="min-w-0">
            <strong class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('channelMonitorV3.admin.enableTitle') }}</strong>
            <p class="mt-0.5 text-xs text-gray-500 dark:text-dark-400">{{ t('channelMonitorV3.admin.enableHint') }}</p>
          </div>
          <Toggle v-model="draft.enabled" />
        </div>
        <div class="flex flex-wrap items-center justify-between gap-4 px-5 py-4">
          <div class="min-w-0">
            <strong class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('channelMonitorV3.admin.cacheWindowTitle') }}</strong>
            <p class="mt-0.5 text-xs text-gray-500 dark:text-dark-400">{{ t('channelMonitorV3.admin.cacheWindowHint') }}</p>
          </div>
          <div class="flex flex-col items-end gap-1">
            <div class="flex items-center gap-2">
              <input
                v-model.number="windowValue"
                type="number"
                :min="1"
                :max="windowMax"
                class="input w-24 text-sm"
                :aria-label="t('channelMonitorV3.admin.cacheWindowTitle')"
                :aria-invalid="!windowValid"
              />
              <!-- Unit is a separate selection rather than one number that silently changes
                   meaning: a minute window has to reach SQL as minutes. -->
              <Select v-model="windowUnit" class="w-24" :options="windowUnitOptions" />
            </div>
            <span v-if="!windowValid" class="text-[11px] text-red-600 dark:text-red-400" role="alert">
              {{ t('channelMonitorV3.admin.windowInvalid', { max: windowMax, unit: windowUnitLabel }) }}
            </span>
            <span v-else class="text-[11px] text-gray-500 dark:text-dark-400">
              {{ t('channelMonitorV3.admin.windowRangeHint', { max: MAX_WINDOW_DAYS, maxMinutes: MAX_WINDOW_MINUTES }) }}
            </span>
          </div>
        </div>
      </div>

      <!-- Group picker: the only precondition for V3 is being checked here. -->
      <div class="card !rounded-3xl !border-0 shadow-sm ring-1 ring-gray-900/5 dark:!bg-dark-800 dark:ring-dark-700">
        <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 px-5 py-4 dark:border-dark-700">
          <div class="min-w-0">
            <strong class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('channelMonitorV3.admin.groupsTitle') }}</strong>
            <p class="mt-0.5 text-xs text-gray-500 dark:text-dark-400">{{ t('channelMonitorV3.admin.groupsHint') }}</p>
          </div>
          <span class="text-xs text-gray-500 dark:text-dark-400">
            {{ t('channelMonitorV3.admin.groupsSelected', { selected: selectedGroupCount, total: visibleRows.length }) }}
          </span>
        </div>
        <div v-if="visibleRows.length === 0" class="px-5 py-6 text-sm text-gray-500 dark:text-dark-400">
          {{ t('channelMonitorV3.admin.groupsEmpty') }}
        </div>
        <ul v-else class="divide-y divide-gray-100 dark:divide-dark-700">
          <li
            v-for="row in visibleRows"
            :key="row.id"
            class="px-5 py-3"
            :class="row.deleted ? 'bg-red-50/60 dark:bg-red-950/20' : ''"
            :data-group-id="row.id"
            :data-deleted="row.deleted ? 'true' : 'false'"
          >
            <div class="flex flex-wrap items-center gap-3">
              <!-- A stale entry must be impossible to re-enable: the group is gone,
                   so checking it would silently monitor nothing. -->
              <Toggle v-if="!row.deleted" v-model="row.entry.enabled" />
              <span
                v-else
                class="inline-flex h-6 w-11 flex-shrink-0 items-center justify-center rounded-full border-2 border-dashed border-red-300 text-red-400 dark:border-red-800"
                :aria-label="t('channelMonitorV3.admin.deletedGroup')"
              >
                <Icon name="exclamationTriangle" size="sm" />
              </span>
              <div class="min-w-0 flex-1">
                <div
                  class="truncate text-sm font-medium"
                  :class="row.deleted
                    ? 'text-red-700 line-through dark:text-red-300'
                    : 'text-gray-900 dark:text-white'"
                >
                  {{ row.name }}
                </div>
                <div class="mt-0.5 flex flex-wrap items-center gap-2 text-[11px] text-gray-500 dark:text-dark-400">
                  <span class="rounded bg-gray-100 px-1.5 py-0.5 font-mono dark:bg-dark-700">{{ row.platform }}</span>
                  <span class="font-mono">#{{ row.id }}</span>
                  <span v-if="row.deleted" class="text-red-600 dark:text-red-400">
                    {{ t('channelMonitorV3.admin.deletedGroupHint') }}
                  </span>
                </div>
              </div>
              <button
                v-if="row.deleted"
                type="button"
                class="btn btn-secondary btn-sm"
                :data-group-remove="row.id"
                @click="removeDeletedGroup(row.id)"
              >
                <Icon name="trash" size="sm" />
                {{ t('channelMonitorV3.admin.removeDeletedGroup') }}
              </button>
            </div>

            <!-- Selected groups only need the single probe model and the interval. -->
            <div
              v-if="!row.deleted && row.entry.enabled"
              class="mt-3 grid gap-3 rounded-xl border border-gray-200 bg-gray-50/60 px-4 py-3 dark:border-dark-600 dark:bg-dark-900/40 sm:grid-cols-2"
              :data-group-probe-fields="row.id"
            >
              <label class="block">
                <span class="text-[11px] font-medium text-gray-600 dark:text-dark-300">{{ t('channelMonitorV3.admin.primaryModel') }}</span>
                <input
                  v-model.trim="row.entry.probe.primary_model"
                  type="text"
                  class="input mt-1 w-full text-sm"
                  :placeholder="t('channelMonitorV3.admin.primaryModelPlaceholder')"
                  :data-group-primary-model="row.id"
                />
              </label>
              <label class="block">
                <span class="text-[11px] font-medium text-gray-600 dark:text-dark-300">{{ t('channelMonitorV3.admin.interval') }}</span>
                <input
                  v-model.number="row.entry.probe.interval_seconds"
                  type="number"
                  min="15"
                  max="3600"
                  class="input mt-1 w-full text-sm"
                  placeholder="300"
                  :data-group-interval="row.id"
                />
                <span class="mt-0.5 block text-[11px] text-gray-500 dark:text-dark-400">
                  {{ t('channelMonitorV3.admin.groupIntervalHint') }}
                </span>
              </label>
            </div>
          </li>
        </ul>
      </div>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import Toggle from '@/components/common/Toggle.vue'
import Select from '@/components/common/Select.vue'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'
import {
  getV3Config,
  listV3Groups,
  probeV3Now,
  updateV3Config,
} from '@/api/channelMonitorV3'
import type {
  ChannelMonitorV3Config,
  ChannelMonitorV3ConfigPayload,
  ChannelMonitorV3GroupConfig,
  ChannelMonitorV3MonitorableGroup,
  ChannelMonitorV3ProbeConfig,
  ChannelMonitorV3WindowUnit,
} from '@/api/channelMonitorV3'

/**
 * Channel Monitor V3 configuration surface.
 *
 * The monitor page mounts this panel only when the system setting
 * `channel_monitor_mode` is `v3`. Each selected group submits only its
 * `primary_model` and `interval_seconds`; the server owns probe identity and
 * keys. The global cache-average window and the V3 switch are kept here.
 */

const { t } = useI18n()
const appStore = useAppStore()

/** Backend limits: 90 days == 129600 minutes, one physical cap for both units. */
const MAX_WINDOW_DAYS = 90
const MAX_WINDOW_MINUTES = MAX_WINDOW_DAYS * 24 * 60

const loading = ref(true)
const saving = ref(false)
const probing = ref(false)
const draft = ref<ChannelMonitorV3Config | null>(null)
const original = ref('')
const candidates = ref<ChannelMonitorV3MonitorableGroup[]>([])
const windowValue = ref(30)
const windowUnit = ref<ChannelMonitorV3WindowUnit>('day')
/** Sticky list of deleted group ids the operator has not removed yet. */
const removedDangling = ref(new Set<number>())

/**
 * Live row state, built once per load and mutated in place.
 *
 * It deliberately does NOT live inside a computed: a computed would hand back a
 * fresh entry object for every candidate that is not in the stored config, so
 * typing into a not-yet-configured group's probe (or just toggling another row)
 * would silently discard it. One array, mutated in place.
 */
const rows = ref<GroupRow[]>([])

const windowUnitOptions = computed(() => [
  { value: 'minute', label: t('channelMonitorV3.admin.windowUnitMinute') },
  { value: 'day', label: t('channelMonitorV3.admin.windowUnitDay') },
])

const windowMax = computed(() =>
  windowUnit.value === 'minute' ? MAX_WINDOW_MINUTES : MAX_WINDOW_DAYS,
)

const windowUnitLabel = computed(() =>
  windowUnit.value === 'minute'
    ? t('channelMonitorV3.admin.windowUnitMinute')
    : t('channelMonitorV3.admin.windowUnitDay'),
)

// Validating here (not mutating the value) is what keeps a unit switch from
// silently rewriting what the operator typed.
const windowValid = computed(() => {
  const value = Number(windowValue.value)
  return Number.isFinite(value) && value >= 1 && value <= windowMax.value
})

const dirty = computed(() => draft.value !== null && serialize(draft.value) !== original.value)

interface GroupRow {
  id: number
  name: string
  platform: string
  entry: ChannelMonitorV3GroupConfig & { probe: ChannelMonitorV3ProbeConfig }
  /** True when the group is only in the config, not in the candidate list. */
  deleted: boolean
}

function normalizeInterval(value: unknown): number {
  const numeric = Number(value)
  return Number.isFinite(numeric) && numeric > 0 ? Math.round(numeric) : 300
}

function emptyProbe(): ChannelMonitorV3ProbeConfig {
  return { primary_model: '', interval_seconds: 300 }
}

function rowProbe(stored?: ChannelMonitorV3ProbeConfig): ChannelMonitorV3ProbeConfig {
  if (!stored) return emptyProbe()
  return {
    primary_model: stored.primary_model ?? '',
    interval_seconds: normalizeInterval(stored.interval_seconds),
  }
}

/**
 * Build the row list: every candidate group, plus every configured group that is
 * no longer a candidate.
 *
 * The union is deliberate: a group that has since been deleted must stay visible,
 * otherwise it is stuck in the config with no way for an operator to remove it.
 * What it must NOT do is look like a normal row — a deleted entry cannot be
 * enabled, shows its own id and a red warning, and can be removed outright.
 */
function buildRows(config: ChannelMonitorV3Config, available: ChannelMonitorV3MonitorableGroup[]): GroupRow[] {
  const configured = new Map<number, ChannelMonitorV3GroupConfig>()
  for (const entry of config.groups ?? []) configured.set(entry.group_id, entry)
  const built: GroupRow[] = []
  const seen = new Set<number>()
  for (const candidate of available) {
    const stored = configured.get(candidate.id)
    built.push({
      id: candidate.id,
      name: candidate.name,
      platform: candidate.platform,
      deleted: false,
      entry: {
        group_id: candidate.id,
        enabled: stored?.enabled ?? false,
        // Frontend owns no probe checkbox: probing follows the monitoring switch.
        probe_enabled: stored?.enabled ?? false,
        probe: rowProbe(stored?.probe),
      },
    })
    seen.add(candidate.id)
  }
  for (const [id, stored] of configured) {
    if (seen.has(id)) continue
    built.push({
      id,
      name: t('channelMonitorV3.admin.deletedGroupNamed', { id }),
      platform: '—',
      deleted: true,
      entry: {
        group_id: id,
        // Force it off: the group is gone, so an enabled stale entry would claim
        // to be monitored while probing nothing.
        enabled: false,
        probe_enabled: false,
        probe: rowProbe(stored.probe),
      },
    })
  }
  return built.sort((a, b) => {
    // Deleted entries sink to the bottom: they need attention, not prominence.
    if (a.deleted !== b.deleted) return a.deleted ? 1 : -1
    return a.platform === b.platform ? a.id - b.id : a.platform.localeCompare(b.platform)
  })
}

/** Visible rows: removed dangling entries drop out immediately. */
const visibleRows = computed<GroupRow[]>(() =>
  rows.value.filter((row) => !row.deleted || !removedDangling.value.has(row.id)),
)

const selectedGroupCount = computed(() => visibleRows.value.filter((row) => row.entry.enabled).length)

function removeDeletedGroup(groupID: number) {
  const next = new Set(removedDangling.value)
  next.add(groupID)
  removedDangling.value = next
}

function serialize(config: ChannelMonitorV3Config): string {
  return JSON.stringify({
    enabled: config.enabled,
    window: { value: windowValue.value, unit: windowUnit.value },
    // Including the dangling set is what makes "remove a deleted group" a real
    // change: without it the row already dropped out of `groups`, so the form
    // would look untouched and the save button would stay disabled.
    dangling: [...removedDangling.value].sort((a, b) => a - b),
    // Snapshot the live rows, not the response object: editing a group before it
    // has ever been saved only exists on the row.
    groups: visibleRows.value
      .filter((row) => !row.deleted)
      .map((row) => ({
        group_id: row.id,
        enabled: row.entry.enabled,
        probe_enabled: row.entry.enabled,
        probe: {
          primary_model: (row.entry.probe?.primary_model ?? '').trim(),
          interval_seconds: normalizeInterval(row.entry.probe?.interval_seconds),
        },
      }))
      .sort((a, b) => a.group_id - b.group_id),
  })
}

async function load() {
  loading.value = true
  try {
    const [config, groups] = await Promise.all([getV3Config(), listV3Groups()])
    draft.value = config
    candidates.value = groups
    removedDangling.value = new Set()
    // The value+unit pair is authoritative; fall back to the legacy days field.
    if (config.cache_average_window_value && config.cache_average_window_unit) {
      windowValue.value = config.cache_average_window_value
      windowUnit.value = config.cache_average_window_unit
    } else {
      windowValue.value = config.cache_average_window_days || 30
      windowUnit.value = 'day'
    }
    rows.value = buildRows(config, groups)
    original.value = serialize(config)
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('channelMonitorV3.admin.loadFailed')))
  } finally {
    loading.value = false
  }
}

async function save() {
  if (!draft.value) return
  if (!windowValid.value) {
    appStore.showError(t('channelMonitorV3.admin.windowInvalid', {
      max: windowMax.value,
      unit: windowUnitLabel.value,
    }))
    return
  }
  const missing = visibleRows.value.find(row =>
    !row.deleted && row.entry.enabled && !(row.entry.probe?.primary_model ?? '').trim(),
  )
  if (missing) {
    appStore.showError(t('channelMonitorV3.admin.groupProbeRequired', { group: missing.name }))
    return
  }
  const invalidInterval = visibleRows.value.find((row) => {
    if (row.deleted || !row.entry.enabled) return false
    const interval = Number(row.entry.probe?.interval_seconds)
    return !Number.isFinite(interval) || interval < 15 || interval > 3600
  })
  if (invalidInterval) {
    appStore.showError(t('channelMonitorV3.admin.groupIntervalInvalid', { group: invalidInterval.name }))
    return
  }
  saving.value = true
  try {
    const payload: ChannelMonitorV3ConfigPayload = {
      version: draft.value.version,
      enabled: draft.value.enabled,
      cache_average_window_days: draft.value.cache_average_window_days,
      // Only enabled groups belong in the stored config, and deleted entries are
      // dropped: they are shown so the operator can act on them, not to persist.
      // Each selected group submits only the two user-editable probe parameters.
      groups: visibleRows.value
        .filter((row) => !row.deleted && row.entry.enabled)
        .map((row) => ({
          group_id: row.id,
          enabled: true,
          // Backend keeps `probe_enabled` for compatibility; frontend enables it
          // automatically whenever the group's monitoring switch is on.
          probe_enabled: true,
          probe: {
            primary_model: (row.entry.probe?.primary_model ?? '').trim(),
            interval_seconds: normalizeInterval(row.entry.probe?.interval_seconds),
          },
        })),
      cache_average_window_value: windowValue.value,
      cache_average_window_unit: windowUnit.value,
    }
    const updated = await updateV3Config(payload)
    draft.value = updated
    removedDangling.value = new Set()
    if (updated.cache_average_window_value && updated.cache_average_window_unit) {
      windowValue.value = updated.cache_average_window_value
      windowUnit.value = updated.cache_average_window_unit
    }
    rows.value = buildRows(updated, candidates.value)
    original.value = serialize(updated)
    appStore.showSuccess(t('channelMonitorV3.admin.saveSuccess'))
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('channelMonitorV3.admin.saveFailed')))
  } finally {
    saving.value = false
  }
}

async function probeNow() {
  probing.value = true
  try {
    await probeV3Now()
    appStore.showSuccess(t('channelMonitorV3.admin.probeSuccess'))
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('channelMonitorV3.admin.probeFailed')))
  } finally {
    probing.value = false
  }
}

onMounted(load)
</script>
