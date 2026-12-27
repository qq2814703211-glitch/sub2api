<template>
  <section class="card overflow-hidden" data-testid="native-usdt-checkout">
    <div class="border-b border-gray-200 px-4 py-3 dark:border-dark-700 sm:px-6">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <h2 class="font-semibold text-gray-900 dark:text-white">{{ t('payment.nativeUsdt.checkoutTitle') }}</h2>
        <OrderStatusBadge v-if="order" :status="order.status" />
      </div>
      <p v-if="order" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.orderNumber', { id: order.id }) }}</p>
    </div>

    <div v-if="loading && !order" class="px-5 py-10 text-center text-sm text-gray-500" aria-live="polite">{{ t('common.loading') }}</div>
    <div v-else-if="loadError && !order" class="px-5 py-5">
      <p class="text-sm text-red-700 dark:text-red-300">{{ t('payment.nativeUsdt.readFailed') }}</p>
      <button class="btn btn-secondary mt-3" type="button" @click="loadOrder">{{ t('common.refresh') }}</button>
    </div>
    <div v-else-if="order?.native_usdt" class="grid gap-5 p-4 sm:p-6" :class="canPay ? 'sm:grid-cols-[minmax(0,1fr)_180px]' : ''">
      <div class="min-w-0 space-y-4">
        <div v-if="canPay" class="border-l-4 border-amber-600 bg-amber-50 px-3 py-2 text-sm text-amber-950 dark:bg-amber-900/20 dark:text-amber-100">
          {{ t('payment.nativeUsdt.networkCaution') }}
        </div>

        <dl class="space-y-3 text-sm">
          <div class="flex flex-wrap justify-between gap-2 border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.network') }}</dt>
            <dd class="font-medium text-gray-900 dark:text-white">{{ order.native_usdt.network_display_name }} · {{ order.native_usdt.chain_identity }}</dd>
          </div>
          <div v-if="canPay" class="space-y-1">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.asset') }}</dt>
            <dd class="break-all font-mono text-xs text-gray-800 dark:text-gray-200">{{ order.native_usdt.asset_contract }}</dd>
          </div>
          <div class="flex flex-wrap justify-between gap-2 border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.payable') }}</dt>
            <dd class="font-mono text-lg font-semibold text-gray-900 dark:text-white" data-testid="native-usdt-payable">{{ order.native_usdt.payable_usdt }} USDT</dd>
          </div>
          <div v-if="canPay" class="flex flex-wrap gap-2">
            <button type="button" class="btn btn-secondary min-h-10 w-full sm:w-auto" data-testid="native-usdt-copy-amount" @click="copyToClipboard(order.native_usdt.payable_usdt)">{{ t('payment.nativeUsdt.copyAmount') }}</button>
          </div>
          <div class="flex flex-wrap justify-between gap-2 border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.creditAmount') }}</dt>
            <dd class="font-medium">${{ order.native_usdt.credit_amount }}</dd>
          </div>
          <div v-if="canPay" class="space-y-2">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.receiveAddress') }}</dt>
            <dd class="break-all rounded bg-gray-50 p-2 font-mono text-xs text-gray-800 dark:bg-dark-800 dark:text-gray-200">{{ order.native_usdt.receive_address }}</dd>
            <button type="button" class="btn btn-secondary min-h-10 w-full sm:w-auto" @click="copyToClipboard(order.native_usdt.receive_address)">{{ t('payment.nativeUsdt.copyAddress') }}</button>
          </div>
          <div class="flex flex-wrap justify-between gap-2 border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.deadline') }}</dt>
            <dd>{{ formatDate(order.native_usdt.payment_deadline) }}</dd>
          </div>
          <div class="flex flex-wrap justify-between gap-2">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.confirmations') }}</dt>
            <dd>{{ observedConfirmations }} / {{ order.native_usdt.required_confirmations }}</dd>
          </div>
        </dl>

        <div class="border-t border-gray-200 pt-4 dark:border-dark-700">
          <p class="text-sm font-medium text-gray-900 dark:text-white" role="status">{{ statusCopy }}</p>
          <p v-if="loadError" class="mt-1 text-sm text-amber-800 dark:text-amber-300" role="status">{{ t('payment.nativeUsdt.staleRead') }}</p>
          <p v-if="lastReason && !credited" class="mt-1 text-sm text-amber-800 dark:text-amber-300" aria-live="polite">{{ reasonText }}</p>
          <form v-if="canLookup" class="mt-3 flex flex-col gap-2 sm:flex-row" data-testid="native-usdt-lookup" @submit.prevent="verifyTx">
            <input v-model="txHash" class="input min-h-11 min-w-0 flex-1 font-mono text-sm" :placeholder="t('payment.nativeUsdt.txHashPlaceholder')" :aria-label="t('payment.nativeUsdt.txHashLabel')" maxlength="128" autocomplete="off" spellcheck="false" :aria-invalid="hashInvalid || undefined" />
            <button type="submit" class="btn btn-primary min-h-11 sm:shrink-0" :disabled="!canVerify">{{ verifying ? t('common.processing') : t('payment.nativeUsdt.verifyTx') }}</button>
          </form>
          <p v-if="verifyError" class="mt-1 text-sm text-red-700 dark:text-red-300" role="status">{{ verifyError }}</p>
          <p v-if="hashInvalid" class="mt-1 text-xs text-red-700 dark:text-red-300">{{ t('payment.nativeUsdt.invalidHash') }}</p>
          <p v-if="canLookup" class="mt-2 text-xs text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.lookupHint') }}</p>
          <p v-if="credited && balance !== null" class="mt-2 text-sm" data-testid="native-usdt-wallet-balance">{{ t('payment.currentBalance') }}: {{ balance }}</p>
          <button type="button" class="mt-3 min-h-10 text-sm font-medium text-primary-700 underline dark:text-primary-300" :disabled="loading" @click="loadOrder">{{ loading ? t('common.processing') : t('payment.nativeUsdt.refreshOrder') }}</button>
        </div>
      </div>

      <div v-if="canPay" class="flex flex-col items-center gap-2 self-start border-t border-gray-200 pt-4 sm:border-l sm:border-t-0 sm:pl-5 sm:pt-0 dark:border-dark-700">
        <img v-if="qrSrc" :src="qrSrc" width="176" height="176" class="h-40 w-40 max-w-full bg-white" data-testid="native-usdt-qr" :alt="t('payment.nativeUsdt.qrLabel')" />
        <p v-else-if="qrError" class="text-center text-xs text-amber-800 dark:text-amber-300" role="status">{{ t('payment.nativeUsdt.qrFailed') }}</p>
        <span class="text-center text-xs text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.qrAddressOnly') }}</span>
      </div>
    </div>
    <div v-else class="px-5 py-6 text-sm text-red-700 dark:text-red-300">{{ t('payment.nativeUsdt.instructionMissing') }}</div>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import QRCode from 'qrcode'
import { useI18n } from 'vue-i18n'
import { useClipboard } from '@/composables/useClipboard'
import { useAuthStore } from '@/stores/auth'
import { paymentAPI } from '@/api/payment'
import type { NativeUsdtVerifyResult, PaymentOrder } from '@/types/payment'
import { extractI18nErrorMessage } from '@/utils/apiError'
import OrderStatusBadge from './OrderStatusBadge.vue'
import { isNativeUsdtCredited, isValidNativeUsdtTxHash, normalizeNativeUsdtTxHash } from './nativeUsdtTx'

const props = defineProps<{ orderId: number }>()
const emit = defineEmits<{ updated: [order: PaymentOrder]; completed: [order: PaymentOrder] }>()
const { t, te, locale } = useI18n()
const authStore = useAuthStore()
const { copyToClipboard } = useClipboard()
const order = ref<PaymentOrder | null>(null)
const loading = ref(false)
const loadError = ref(false)
const verifying = ref(false)
const txHash = ref('')
const verifyError = ref('')
const lastResult = ref<NativeUsdtVerifyResult | null>(null)
const qrSrc = ref('')
const qrError = ref(false)
const walletAmount = ref<number | null>(null)
const now = ref(Date.now())
let pollTimer: ReturnType<typeof setTimeout> | undefined
let deadlineTimer: ReturnType<typeof setTimeout> | undefined
let readRequest = 0
let orderGeneration = 0
let completionEmitted = false
let disposed = false
let consecutiveFailures = 0

const instruction = computed(() => order.value?.native_usdt)
const credited = computed(() => isNativeUsdtCredited(order.value?.status))
const paymentDeadline = computed(() => Date.parse(instruction.value?.payment_deadline || ''))
const canLookup = computed(() => !!instruction.value && (order.value?.status === 'PENDING' || order.value?.status === 'EXPIRED'))
const observingTransfer = computed(() => lastResult.value?.reason === 'awaiting_confirmation' || lastResult.value?.reason === 'awaiting_finality')
const canPay = computed(() => order.value?.status === 'PENDING' && !!instruction.value?.receive_address
  && !loadError.value && paymentDeadline.value > now.value
  && order.value?.native_usdt_intent_status !== 'needs_review'
  && order.value?.native_usdt_intent_status !== 'awaiting_confirmation'
  && !lastResult.value?.matched && !observingTransfer.value)
const hashInvalid = computed(() => !!txHash.value.trim() && !isValidNativeUsdtTxHash(instruction.value?.network || '', txHash.value))
const canVerify = computed(() => canLookup.value && !!txHash.value.trim() && !hashInvalid.value && !verifying.value)
const lastReason = computed(() => lastResult.value?.reason || '')
const reasonText = computed(() => {
  const key = 'payment.nativeUsdt.reason.' + lastReason.value
  return te?.(key) ? t(key) : t('payment.nativeUsdt.lookupRejected', { reason: lastReason.value })
})
const observedConfirmations = computed(() => Math.max(order.value?.native_usdt_confirmations ?? 0, lastResult.value?.confirmations ?? 0))
const balance = computed(() => {
  const value = walletAmount.value
  return typeof value === 'number' ? new Intl.NumberFormat(locale?.value, { maximumFractionDigits: 8 }).format(value) : null
})
const statusCopy = computed(() => {
  if (credited.value) return t('payment.nativeUsdt.credited')
  if (order.value?.status === 'CANCELLED') return t('payment.nativeUsdt.cancelled')
  if (order.value?.status === 'EXPIRED') return t('payment.nativeUsdt.expired')
  if (order.value?.native_usdt_intent_status === 'rejected') return t('payment.nativeUsdt.manualReviewRejected')
  if (order.value?.native_usdt_intent_status === 'needs_review') return t('payment.nativeUsdt.manualReviewPending')
  if (order.value?.status === 'PAID' || order.value?.status === 'RECHARGING') return t('payment.nativeUsdt.fulfillmentPending')
  if (order.value?.status === 'FAILED') return t('payment.nativeUsdt.failed')
  if (order.value?.status !== 'PENDING') return t('payment.nativeUsdt.instructionClosed')
  if (observingTransfer.value || order.value?.native_usdt_intent_status === 'awaiting_confirmation') {
    return t('payment.nativeUsdt.confirmationProgress', { done: observedConfirmations.value, required: instruction.value?.required_confirmations ?? 0 })
  }
  if (paymentDeadline.value <= now.value) return t('payment.nativeUsdt.deadlinePassed')
  return t('payment.nativeUsdt.pending')
})

function formatDate(value: string): string {
  const date = new Date(value)
  return Number.isFinite(date.getTime()) ? date.toLocaleString(locale?.value) : value
}

function schedulePoll() {
  clearTimeout(pollTimer)
  if (disposed || !order.value || !['PENDING', 'PAID', 'RECHARGING'].includes(order.value.status)) return
  const delay = consecutiveFailures ? Math.min(3500 * 2 ** consecutiveFailures, 30000) : 3500
  pollTimer = setTimeout(() => { void loadOrder() }, delay)
}

async function loadOrder() {
  clearTimeout(pollTimer)
  const request = ++readRequest
  const orderId = props.orderId
  loading.value = true
  try {
    const { data } = await paymentAPI.getOrder(orderId)
    if (disposed || request !== readRequest || orderId !== props.orderId) return
    order.value = data.id === orderId && data.payment_type === 'native_usdt' ? data : null
    loadError.value = false
    consecutiveFailures = 0
    if (!order.value) return
    emit('updated', order.value)
    if (credited.value && !completionEmitted) {
      completionEmitted = true
      const generation = orderGeneration
      void authStore.refreshUser().then(profile => {
        if (!disposed && generation === orderGeneration) walletAmount.value = profile.balance
      }).catch(() => {})
      emit('completed', order.value)
    }
  } catch {
    if (disposed || request !== readRequest) return
    loadError.value = true
    consecutiveFailures += 1
  } finally {
    if (!disposed && request === readRequest) {
      loading.value = false
      schedulePoll()
    }
  }
}

async function verifyTx() {
  const current = order.value
  const network = instruction.value?.network
  if (!current || !network || !canVerify.value) return
  const generation = orderGeneration
  verifying.value = true
  verifyError.value = ''
  try {
    const { data } = await paymentAPI.verifyNativeUsdtTx(current.id, normalizeNativeUsdtTxHash(network, txHash.value))
    if (disposed || generation !== orderGeneration || data.order_id !== current.id) return
    lastResult.value = data
    await loadOrder()
  } catch (error: unknown) {
    if (disposed || generation !== orderGeneration) return
    verifyError.value = extractI18nErrorMessage(error, t, 'payment.errors', t('payment.nativeUsdt.lookupFailed'))
  } finally {
    if (generation === orderGeneration) verifying.value = false
  }
}

watch([canPay, () => instruction.value?.receive_address], async ([payable, address], _previous, onCleanup) => {
  let current = true
  onCleanup(() => { current = false })
  qrSrc.value = ''
  qrError.value = false
  if (!payable || !address) return
  try {
    const source = await QRCode.toDataURL(address, { width: 176, margin: 4, errorCorrectionLevel: 'M' })
    if (current) qrSrc.value = source
  } catch {
    if (current) qrError.value = true
  }
})

watch(paymentDeadline, deadline => {
  clearTimeout(deadlineTimer)
  now.value = Date.now()
  if (deadline > now.value) {
    deadlineTimer = setTimeout(() => { now.value = Date.now() }, Math.min(deadline - now.value + 1, 2 ** 31 - 1))
  }
})

watch(() => props.orderId, () => {
  orderGeneration += 1
  order.value = null
  txHash.value = ''
  walletAmount.value = null
  lastResult.value = null
  verifyError.value = ''
  loadError.value = false
  verifying.value = false
  completionEmitted = false
  consecutiveFailures = 0
  void loadOrder()
}, { immediate: true })

onBeforeUnmount(() => {
  disposed = true
  clearTimeout(pollTimer)
  clearTimeout(deadlineTimer)
})
</script>
