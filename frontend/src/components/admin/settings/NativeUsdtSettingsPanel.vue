<template>
  <section class="card overflow-hidden" data-testid="native-usdt-settings">
    <header class="border-b border-gray-200 px-4 py-3 dark:border-dark-700 sm:px-6">
      <h3 class="font-semibold text-gray-900 dark:text-white">{{ t('admin.settings.payment.nativeUsdt.title') }}</h3>
      <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.payment.nativeUsdt.hint') }}</p>
    </header>
    <p v-if="loading" class="p-5 text-sm text-gray-500" role="status">{{ t('common.loading') }}</p>
    <div v-else-if="loadError" class="p-5">
      <p class="text-sm text-red-700 dark:text-red-300" role="alert">{{ t('admin.settings.payment.nativeUsdt.loadFailed') }}</p>
      <button class="btn btn-secondary mt-3" type="button" @click="loadSettings">{{ t('common.refresh') }}</button>
    </div>
    <fieldset v-else ref="settingsFields" :disabled="saving" class="min-w-0 space-y-5 p-4 sm:p-6" @keydown.enter="submitOnEnter">
      <legend class="sr-only">{{ t('admin.settings.payment.nativeUsdt.title') }}</legend>
      <p v-if="settingsError" class="text-sm text-red-700 dark:text-red-300" role="alert">{{ settingsError }}</p>
      <label class="flex min-h-10 items-center gap-3 text-sm font-medium text-gray-800 dark:text-gray-200">
        <input v-model="draft.enabled" type="checkbox" class="h-4 w-4 rounded border-gray-300" />
        {{ t('admin.settings.payment.nativeUsdt.enabled') }}
      </label>
      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <label v-for="field in numberFields" :key="field.key" class="block text-sm">
          <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.' + field.key) }}</span>
          <input v-model.number="draft[field.key]" type="number" :min="field.min" :max="'max' in field ? field.max : undefined" :step="field.step" required class="input mt-1 min-h-10" />
        </label>
      </div>
      <div class="grid gap-3 border-t border-gray-200 pt-4 dark:border-dark-700 sm:grid-cols-[minmax(0,1fr)_12rem]">
        <div>
          <h4 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.settings.payment.nativeUsdt.amountPolicy') }}</h4>
          <p id="native-usdt-amount-policy" class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.payment.nativeUsdt.amountPolicyHint') }}</p>
        </div>
        <label class="block text-sm">
          <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.maxTailCandidates') }}</span>
          <input v-model.number="draft.max_tail_steps" type="number" min="1" max="100" step="1" aria-describedby="native-usdt-amount-policy" required class="input mt-1 min-h-10" />
        </label>
      </div>
      <div class="border-t border-gray-200 pt-4 dark:border-dark-700">
        <h4 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.settings.payment.nativeUsdt.quoteSource') }}</h4>
        <p id="native-usdt-quote-policy" class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.payment.nativeUsdt.quotePolicyHint') }}</p>
        <div class="mt-3 grid gap-3 sm:grid-cols-[minmax(0,1fr)_12rem]">
          <label class="block min-w-0 text-sm">
            <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.quoteUrl') }}</span>
            <input v-model="quoteUrl" :disabled="clearQuoteUrl" type="password" class="input mt-1 min-h-10" :placeholder="quoteConfigured ? t('admin.settings.payment.nativeUsdt.urlConfigured') : ''" autocomplete="new-password" />
            <span class="mt-1 block text-xs text-gray-500">{{ quoteConfigured ? t('admin.settings.payment.nativeUsdt.configured') : t('admin.settings.payment.nativeUsdt.notConfigured') }}</span>
          </label>
          <label class="block text-sm">
            <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.quoteTtlSeconds') }}</span>
            <input v-model.number="draft.quote_ttl_seconds" type="number" min="1" max="86400" step="1" aria-describedby="native-usdt-quote-policy" required class="input mt-1 min-h-10" />
          </label>
          <label class="flex min-h-10 items-center gap-2 text-sm text-gray-700 dark:text-gray-300 sm:col-span-2">
            <input v-model="clearQuoteUrl" :disabled="!quoteConfigured" type="checkbox" class="h-4 w-4 rounded border-gray-300" />
            {{ t('admin.settings.payment.nativeUsdt.clearQuoteUrl') }}
          </label>
        </div>
      </div>
      <div class="border-t border-gray-200 pt-4 dark:border-dark-700">
        <h4 class="mb-3 text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.settings.payment.nativeUsdt.networks') }}</h4>
        <div class="space-y-4">
          <article
            v-for="network in draft.networks"
            :key="network.key"
            :data-network="network.key"
            :class="network.key === networkErrorKey ? 'border-red-600' : 'border-gray-200 dark:border-dark-700'"
            class="border-t pt-4 first:border-t-0 first:pt-0"
          >
            <div class="flex flex-wrap items-start justify-between gap-2">
              <h5 class="min-w-0 font-medium text-gray-900 dark:text-white">{{ network.display_name }}</h5>
              <label class="flex min-h-10 items-center gap-2 text-sm">
                <input v-model="network.enabled" type="checkbox" :disabled="!network.adapter_support" class="h-4 w-4 rounded border-gray-300" />
                {{ t('admin.settings.payment.nativeUsdt.networkEnabled') }}
              </label>
            </div>
            <p v-if="!network.adapter_support" class="mt-3 border-l-4 border-amber-500 bg-amber-50 px-3 py-2 text-xs text-amber-900 dark:bg-amber-900/20 dark:text-amber-100">{{ t('admin.settings.payment.nativeUsdt.adapterUnavailable') }}</p>
            <p v-else class="mt-2 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.settings.payment.nativeUsdt.status.' + network.status, network.status) }}</p>
            <p v-if="network.key === networkErrorKey" class="mt-2 text-sm text-red-700 dark:text-red-300" role="alert">{{ networkError }}</p>
            <div class="mt-3 grid gap-3 sm:grid-cols-2">
              <label class="block min-w-0 text-sm sm:col-span-2">
                <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.receiveAddress') }}</span>
                <input v-model="network.receive_address" :disabled="!network.adapter_support" type="text" class="input mt-1 min-h-10 font-mono text-xs" autocomplete="off" spellcheck="false" />
              </label>
              <label class="block text-sm">
                <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.confirmations') }}</span>
                <input v-model.number="network.min_confirmations" :data-testid="'native-usdt-confirmations-' + network.key" :disabled="!network.adapter_support" type="number" min="1" max="1000" step="1" required class="input mt-1 min-h-10" />
              </label>
              <label class="block min-w-0 text-sm">
                <span class="input-label">{{ t('admin.settings.payment.nativeUsdt.rpcUrl') }}</span>
                <input v-model="network.rpc_url" :disabled="!network.adapter_support || network.clear_rpc_url" type="password" class="input mt-1 min-h-10" :placeholder="network.rpc_url_configured ? t('admin.settings.payment.nativeUsdt.urlConfigured') : ''" autocomplete="new-password" />
                <span class="mt-1 block text-xs text-gray-500">{{ network.rpc_url_configured ? t('admin.settings.payment.nativeUsdt.configured') : t('admin.settings.payment.nativeUsdt.notConfigured') }}</span>
              </label>
              <label class="flex min-h-10 items-center gap-2 text-sm text-gray-700 dark:text-gray-300 sm:col-span-2">
                <input v-model="network.clear_rpc_url" :disabled="!network.adapter_support || !network.rpc_url_configured" type="checkbox" class="h-4 w-4 rounded border-gray-300" />
                {{ t('admin.settings.payment.nativeUsdt.clearRpcUrl') }}
              </label>
            </div>
          </article>
        </div>
      </div>
      <div class="flex flex-wrap items-center justify-between gap-3 border-t border-gray-200 pt-4 dark:border-dark-700">
        <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.settings.payment.nativeUsdt.version', { version: draft.networks_version }) }}</p>
        <div class="flex flex-wrap gap-2">
          <button v-if="canReload" type="button" class="btn btn-secondary min-h-10" @click="loadSettings">{{ t('common.refresh') }}</button>
          <button type="button" class="btn btn-primary min-h-10 min-w-28" :disabled="saving || canReload" data-testid="native-usdt-save-settings" @click="saveSettings">
            {{ saving ? t('common.processing') : t('admin.settings.payment.nativeUsdt.save') }}
          </button>
        </div>
      </div>
    </fieldset>
  </section>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores'
import { adminPaymentAPI, type UpdateNativeUsdtSettingsRequest } from '@/api/admin/payment'
import type { NativeUsdtAdminNetwork, NativeUsdtAdminSettings } from '@/types/payment'
import { extractApiErrorCode, extractApiErrorMetadata } from '@/utils/apiError'

interface NetworkDraft extends NativeUsdtAdminNetwork { rpc_url: string; clear_rpc_url: boolean }
interface SettingsDraft extends Omit<NativeUsdtAdminSettings, 'networks' | 'step'> { networks: NetworkDraft[] }
const { t } = useI18n()
const appStore = useAppStore()
const numberFields = [
  { key: 'balance_multiplier', min: '0', step: 'any' }, { key: 'fee_rate', min: '0', max: '100', step: 'any' },
  { key: 'min_amount', min: '0', step: '0.01' }, { key: 'max_amount', min: '0', step: '0.01' },
  { key: 'daily_limit', min: '0', step: 'any' }, { key: 'grace_minutes', min: '0', max: '1440', step: '1' },
  { key: 'cooldown_minutes', min: '0', max: '1440', step: '1' },
] as const
const loading = ref(true)
const saving = ref(false)
const loadError = ref(false)
const settingsError = ref('')
const networkErrorKey = ref('')
const networkError = ref('')
const canReload = ref(false)
const settingsFields = ref<HTMLFieldSetElement | null>(null)
const quoteUrl = ref('')
const clearQuoteUrl = ref(false)
const quoteConfigured = ref(false)
const original = ref<SettingsDraft | null>(null)
const draft = ref<SettingsDraft>({
  enabled: false,
  balance_multiplier: 1,
  fee_rate: 0,
  min_amount: 0,
  max_amount: 0,
  daily_limit: 0,
  grace_minutes: 0,
  max_tail_steps: 0,
  cooldown_minutes: 0,
  quote_url_configured: false,
  quote_ttl_seconds: 0,
  networks_version: 0,
  networks: [],
})

function mapSettings(value: NativeUsdtAdminSettings): SettingsDraft {
  return {
    ...value,
    networks: value.networks.map(network => ({
      ...network,
      receive_address: network.receive_address || '',
      rpc_url: '',
      clear_rpc_url: false,
    })),
  }
}

async function loadSettings() {
  loading.value = true
  loadError.value = false
  try {
    const response = await adminPaymentAPI.getNativeUsdtSettings()
    applySettings(response.data)
    settingsError.value = ''
    networkErrorKey.value = ''
    canReload.value = false
  } catch {
    loadError.value = true
  } finally {
    loading.value = false
  }
}
function buildUpdate(): UpdateNativeUsdtSettingsRequest {
  const networks: UpdateNativeUsdtSettingsRequest['networks'] = {}
  for (const network of draft.value.networks) {
    const previous = original.value?.networks.find(item => item.key === network.key)
    const update: NonNullable<UpdateNativeUsdtSettingsRequest['networks'][string]> = {}
    if (!previous || network.enabled !== previous.enabled) update.enabled = network.enabled
    if (!previous || network.receive_address !== previous.receive_address) update.receive_address = network.receive_address
    if (!previous || network.min_confirmations !== previous.min_confirmations) update.min_confirmations = network.min_confirmations
    if (network.clear_rpc_url) update.clear_rpc_url = true
    else if (network.rpc_url.trim()) update.rpc_url = network.rpc_url.trim()
    if (Object.keys(update).length > 0) networks[network.key] = update
  }
  const request: UpdateNativeUsdtSettingsRequest = { expected_version: draft.value.networks_version, networks }
  const previous = original.value
  if (!previous) return request
  for (const { key } of numberFields) {
    if (draft.value[key] !== previous[key]) request[key] = draft.value[key]
  }
  if (draft.value.enabled !== previous.enabled) request.enabled = draft.value.enabled
  if (draft.value.max_tail_steps !== previous.max_tail_steps) request.max_tail_steps = draft.value.max_tail_steps
  if (draft.value.quote_ttl_seconds !== previous.quote_ttl_seconds) request.quote_ttl_seconds = draft.value.quote_ttl_seconds
  if (clearQuoteUrl.value) request.clear_quote_url = true
  else if (quoteUrl.value.trim()) request.quote_url = quoteUrl.value.trim()
  return request
}
async function saveSettings() {
  if (saving.value || canReload.value) return
  for (const input of settingsFields.value?.querySelectorAll('input') ?? []) {
    if (!input.reportValidity()) return
  }
  settingsError.value = ''
  networkErrorKey.value = ''
  canReload.value = false
  const request = buildUpdate()
  if (Object.keys(request).length === 2 && Object.keys(request.networks).length === 0) return
  saving.value = true
  try {
    const response = await adminPaymentAPI.updateNativeUsdtSettings(request)
    applySettings(response.data)
    appStore.showSuccess(t('admin.settings.payment.nativeUsdt.saved'))
  } catch (error: unknown) {
    const code = extractApiErrorCode(error)
    const network = extractApiErrorMetadata(error)?.network
    const key = 'admin.settings.payment.nativeUsdt.errors.' + code
    const message = t(key, t('admin.settings.payment.nativeUsdt.saveFailed'))
    if (typeof network === 'string' && draft.value.networks.some(item => item.key === network)) {
      networkErrorKey.value = network
      networkError.value = message
    } else {
      settingsError.value = message
    }
    canReload.value = code === 'NATIVE_USDT_VERSION_CONFLICT'
  } finally {
    saving.value = false
  }
}

function submitOnEnter(event: KeyboardEvent) {
  if (!(event.target instanceof HTMLInputElement) || event.target.type === 'checkbox') return
  event.preventDefault()
  void saveSettings()
}
function applySettings(value: NativeUsdtAdminSettings) {
  draft.value = mapSettings(value)
  original.value = mapSettings(value)
  quoteConfigured.value = value.quote_url_configured
  quoteUrl.value = ''
  clearQuoteUrl.value = false
}
void loadSettings()
</script>
