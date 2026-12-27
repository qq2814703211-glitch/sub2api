<template>
  <AppLayout>
    <div class="space-y-4">
      <!-- Filters -->
      <div class="card p-4">
        <div class="flex flex-wrap items-center gap-3">
          <div class="flex-1 sm:max-w-64">
            <input v-model="orderSearch" type="text" :placeholder="t('payment.admin.searchOrders')" class="input" @input="debounceLoadOrders" />
          </div>
          <Select v-model="orderFilters.status" :options="statusFilterOptions" class="w-36" @change="loadOrders" />
          <Select v-model="orderFilters.payment_type" :options="paymentTypeFilterOptions" class="w-40" @change="loadOrders" />
          <Select v-model="orderFilters.order_type" :options="orderTypeFilterOptions" class="w-36" @change="loadOrders" />
          <div class="flex flex-1 flex-wrap items-center justify-end gap-2">
            <button @click="loadOrders" :disabled="ordersLoading" class="btn btn-secondary" :title="t('common.refresh')">
              <Icon name="refresh" size="md" :class="ordersLoading ? 'animate-spin' : ''" />
            </button>
          </div>
        </div>
      </div>
      <div v-if="manualReviews.length > 0" class="card border border-amber-200 p-4 dark:border-amber-900/50" data-testid="manual-review-queue">
        <div class="mb-3 flex items-center justify-between">
          <div>
            <h2 class="font-semibold text-amber-800 dark:text-amber-300">{{ t('payment.admin.manualReviewTitle') }}</h2>
            <p class="text-xs text-amber-700 dark:text-amber-400">{{ t('payment.admin.manualReviewHint') }}</p>
          </div>
          <button class="btn btn-secondary text-xs" :disabled="manualReviewsLoading" @click="loadManualReviews">{{ t('common.refresh') }}</button>
        </div>
        <div class="space-y-2">
          <div v-for="review in manualReviews" :key="review.order_id" class="rounded-lg border border-amber-100 p-3 dark:border-amber-900/40" data-testid="manual-review-item">
            <div class="flex flex-wrap items-center justify-between gap-2 text-sm">
              <span class="font-mono">#{{ review.order_id }} · {{ review.out_trade_no }}</span>
              <span>{{ review.pay_amount.toFixed(2) }} {{ review.currency }}<template v-if="review.network_display_name"> · {{ review.network_display_name }}</template></span>
            </div>
            <div class="mt-1 text-xs text-gray-500">{{ t('payment.admin.manualReviewTrade') }}: {{ review.trade_no || '—' }}</div>
            <div class="mt-2 flex flex-wrap gap-2">
              <button class="btn btn-secondary text-xs" type="button" @click="showReviewEvidence(review)">{{ t('common.view') }}</button>
              <button class="btn btn-primary text-xs" type="button" :disabled="reviewInFlight.has(review.order_id)" @click="decideManualReview(review.order_id, true)">{{ t('payment.admin.manualReviewApprove') }}</button>
              <button class="btn btn-secondary text-xs" type="button" :disabled="reviewInFlight.has(review.order_id)" @click="decideManualReview(review.order_id, false)">{{ t('payment.admin.manualReviewReject') }}</button>
            </div>
          </div>
        </div>
      </div>

      <!-- Table -->
      <OrderTable :orders="orders" :loading="ordersLoading" show-user>
        <template #actions="{ row }">
          <div class="flex items-center gap-1">
            <button @click="showOrderDetail(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-gray-600 hover:bg-gray-100 dark:text-gray-400 dark:hover:bg-dark-600">
              <Icon name="eye" size="sm" />
              {{ t('common.view') }}
            </button>
            <button v-if="row.status === 'PENDING'" @click="handleCancelOrder(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-yellow-600 hover:bg-yellow-50 dark:text-yellow-400 dark:hover:bg-yellow-900/20">
              <Icon name="x" size="sm" />
              {{ t('payment.orders.cancel') }}
            </button>
            <button v-if="row.status === 'FAILED' && row.payment_type !== 'native_usdt'" @click="handleRetryOrder(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-blue-600 hover:bg-blue-50 dark:text-blue-400 dark:hover:bg-blue-900/20">
              <Icon name="refresh" size="sm" />
              {{ t('payment.admin.retry') }}
            </button>
            <span v-if="needsOfflineRefund(row)" class="max-w-44 whitespace-normal px-2 text-xs text-gray-600 dark:text-gray-300">{{ t('payment.admin.usdtRefundOffline') }}</span>
            <template v-else-if="row.status === 'REFUND_REQUESTED'">
              <span v-if="row.refund_amount" class="rounded-full bg-purple-100 px-1.5 py-0.5 text-xs font-medium text-purple-700 dark:bg-purple-900/30 dark:text-purple-300">{{ creditedAmountSymbol }}{{ row.refund_amount.toFixed(2) }}</span>
              <button @click="openRefundDialog(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-purple-600 hover:bg-purple-50 dark:text-purple-400 dark:hover:bg-purple-900/20">
                <Icon name="check" size="sm" />
                {{ t('payment.admin.approveRefund') }}
              </button>
            </template>
            <button v-else-if="row.status === 'REFUND_FAILED'" @click="openRefundDialog(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-purple-600 hover:bg-purple-50 dark:text-purple-400 dark:hover:bg-purple-900/20">
              <Icon name="refresh" size="sm" />
              {{ t('payment.admin.retryRefund') }}
            </button>
            <button v-else-if="row.status === 'REFUND_PENDING'" :disabled="refundQueryingIds.has(row.id)" @click="handleQueryRefund(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-orange-600 hover:bg-orange-50 disabled:opacity-60 dark:text-orange-400 dark:hover:bg-orange-900/20">
              <Icon name="refresh" size="sm" :class="refundQueryingIds.has(row.id) ? 'animate-spin' : ''" />
              {{ t('payment.admin.queryRefundStatus') }}
            </button>
            <button v-else-if="row.status === 'COMPLETED' || row.status === 'PARTIALLY_REFUNDED'" @click="openRefundDialog(row)" class="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-900/20">
              <Icon name="dollar" size="sm" />
              {{ t('payment.admin.refund') }}
            </button>
          </div>
        </template>
      </OrderTable>
      <Pagination v-if="orderPagination.total > 0" :page="orderPagination.page" :total="orderPagination.total" :page-size="orderPagination.page_size" @update:page="handleOrderPageChange" @update:pageSize="handleOrderPageSizeChange" />
    </div>

    <!-- Order Detail Dialog -->
    <BaseDialog :show="showDetailDialog" :title="t('payment.admin.orderDetail')" width="wide" @close="closeOrderDetail">
      <div v-if="selectedOrder" class="space-y-4">
        <div class="grid grid-cols-2 gap-4">
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.orderId') }}</p><p class="font-mono text-sm font-medium text-gray-900 dark:text-white">#{{ selectedOrder.id }}</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.orderNo') }}</p><p class="text-sm font-medium text-gray-900 dark:text-white">{{ selectedOrder.out_trade_no }}</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.status') }}</p><OrderStatusBadge :status="selectedOrder.status" /></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.amount') }}</p><p class="text-sm font-medium text-gray-900 dark:text-white">{{ creditedAmountSymbol }}{{ selectedOrder.amount.toFixed(2) }}</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.payAmount') }}</p><p class="text-sm font-medium text-gray-900 dark:text-white">{{ paymentAmountSymbol(selectedOrder) }}{{ selectedOrder.pay_amount.toFixed(2) }}</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.paymentMethod') }}</p><p class="text-sm text-gray-700 dark:text-gray-300">{{ t('payment.methods.' + selectedOrder.payment_type, selectedOrder.payment_type) }}</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.feeRate') }}</p><p class="text-sm text-gray-700 dark:text-gray-300">{{ selectedOrder.fee_rate }}%</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.orders.createdAt') }}</p><p class="text-sm text-gray-700 dark:text-gray-300">{{ formatDateTime(selectedOrder.created_at) }}</p></div>
          <div><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.expiresAt') }}</p><p class="text-sm text-gray-700 dark:text-gray-300">{{ formatDateTime(selectedOrder.expires_at) }}</p></div>
          <div v-if="selectedOrder.paid_at"><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.paidAt') }}</p><p class="text-sm text-gray-700 dark:text-gray-300">{{ formatDateTime(selectedOrder.paid_at) }}</p></div>
          <div v-if="selectedOrder.refund_amount"><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.refundAmount') }}</p><p class="text-sm font-medium text-red-600 dark:text-red-400">{{ creditedAmountSymbol }}{{ selectedOrder.refund_amount.toFixed(2) }}</p></div>
          <div v-if="selectedOrder.refund_reason" class="col-span-2"><p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.refundReason') }}</p><p class="text-sm text-gray-700 dark:text-gray-300">{{ selectedOrder.refund_reason }}</p></div>
          <p v-if="needsOfflineRefund(selectedOrder)" class="col-span-2 text-sm text-gray-600 dark:text-gray-300">{{ t('payment.admin.usdtRefundOffline') }}</p>
          <!-- Refund request info -->
          <div v-if="selectedOrder.refund_requested_at" class="col-span-2 border-t border-gray-200 pt-3 dark:border-dark-600">
            <p class="mb-2 text-xs font-medium text-purple-600 dark:text-purple-400">{{ t('payment.admin.refundRequestInfo') }}</p>
            <div class="grid grid-cols-2 gap-4">
              <div>
                <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.refundRequestedAt') }}</p>
                <p class="text-sm text-gray-700 dark:text-gray-300">{{ formatDateTime(selectedOrder.refund_requested_at) }}</p>
              </div>
              <div>
                <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.refundRequestedBy') }}</p>
                <p class="text-sm text-gray-700 dark:text-gray-300">#{{ selectedOrder.refund_requested_by }}</p>
              </div>
              <div class="col-span-2">
                <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.admin.refundRequestReason') }}</p>
                <p class="text-sm text-gray-700 dark:text-gray-300">{{ selectedOrder.refund_request_reason }}</p>
              </div>
            </div>
          </div>
        </div>
        <section v-if="selectedOrder.payment_type === 'native_usdt'" class="border-t border-gray-200 pt-4 dark:border-dark-600" data-testid="native-usdt-evidence">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h3 class="font-semibold text-gray-900 dark:text-white">{{ t('payment.nativeUsdt.adminEvidence') }}</h3>
            <button v-if="nativeEvidence && selectedOrder.paid_at && ['PAID', 'RECHARGING', 'FAILED'].includes(nativeEvidence.order_status)" type="button" class="btn btn-secondary min-h-10" :disabled="retryingOrders.has(selectedOrder.id)" data-testid="native-usdt-retry" @click="retryNativeUsdtFulfillment">{{ retryingOrders.has(selectedOrder.id) ? t('common.processing') : t('payment.nativeUsdt.adminRetry') }}</button>
          </div>
          <p v-if="nativeEvidenceLoading && !nativeEvidence" class="mt-3 text-sm text-gray-500" role="status">{{ t('common.loading') }}</p>
          <div v-if="nativeEvidenceError" class="mt-3 flex flex-wrap items-center gap-2" role="alert">
            <p class="text-sm text-red-700 dark:text-red-300">{{ nativeEvidenceError }}</p><button type="button" class="btn btn-secondary min-h-10" @click="loadNativeUsdtEvidence(selectedOrder.id, detailGeneration)">{{ t('common.refresh') }}</button>
          </div>
          <template v-if="nativeEvidence">
            <dl class="mt-3 grid gap-3 text-sm sm:grid-cols-2">
              <div>
                <dt class="text-xs text-gray-500">{{ t('payment.nativeUsdt.network') }}</dt>
                <dd>{{ nativeEvidence.network_display_name || '—' }}</dd>
              </div>
              <div>
                <dt class="text-xs text-gray-500">{{ t('payment.orders.status') }}</dt>
                <dd>{{ nativeEvidence.order_status }} · {{ nativeEvidence.intent_status }}</dd>
              </div>
              <div>
                <dt class="text-xs text-gray-500">{{ t('payment.nativeUsdt.payable') }}</dt>
                <dd class="font-mono">{{ nativeEvidence.payable_usdt }} USDT</dd>
              </div>
              <div>
                <dt class="text-xs text-gray-500">{{ t('payment.nativeUsdt.creditAmount') }}</dt>
                <dd>{{ creditedAmountSymbol }}{{ nativeEvidence.expected_credit }}</dd>
              </div>
              <div class="sm:col-span-2">
                <dt class="text-xs text-gray-500">{{ t('payment.nativeUsdt.receiveAddress') }}</dt>
                <dd class="break-all font-mono">{{ nativeEvidence.receive_address }}</dd>
              </div>
              <div v-if="nativeEvidence.review_reason" class="sm:col-span-2">
                <dt class="text-xs text-gray-500">{{ t('payment.nativeUsdt.reviewReason') }}</dt>
                <dd class="break-words">{{ nativeEvidence.review_reason }}</dd>
              </div>
            </dl>
            <div class="mt-4 space-y-2">
              <p class="text-xs font-medium text-gray-500">{{ t('payment.nativeUsdt.chainEvents') }}</p>
              <p v-if="nativeEvidenceLoading" class="text-sm text-gray-500">{{ t('common.loading') }}</p>
              <p v-else-if="nativeEvidence.events.length === 0" class="text-sm text-gray-500">{{ t('payment.nativeUsdt.noEvidence') }}</p>
              <div v-for="event in nativeEvidence.events" :key="event.tx_hash + ':' + event.event_index" class="break-all border-l-2 border-gray-300 pl-3 text-xs dark:border-dark-500">
                <p class="font-mono text-gray-900 dark:text-white">{{ event.tx_hash }}</p>
                <p class="mt-1 text-gray-500">
                  {{ event.finality }} · {{ event.confirmations }} / {{ nativeEvidence.required_confirmations }} ·
                  {{ t('payment.nativeUsdt.rawUnits', { units: event.amount_raw_units }) }} · #{{ event.event_index }}
                </p>
              </div>
            </div>
            <div v-if="nativeEvidence.claims.length" class="mt-4 space-y-1 text-xs text-gray-500">
              <p>{{ t('payment.nativeUsdt.claims') }}</p>
              <p v-for="claim in nativeEvidence.claims" :key="claim.tx_hash + ':' + claim.event_index" class="break-all font-mono">
                {{ claim.status }} · {{ claim.tx_hash }} · #{{ claim.event_index }}
              </p>
            </div>
            <div v-if="selectedReview" class="mt-4 flex flex-wrap gap-2">
              <button type="button" class="btn btn-primary min-h-10" :disabled="reviewInFlight.has(selectedOrder.id)" data-testid="native-usdt-approve" @click="decideManualReview(selectedOrder.id, true)">{{ t('payment.admin.manualReviewApprove') }}</button>
              <button type="button" class="btn btn-secondary min-h-10" :disabled="reviewInFlight.has(selectedOrder.id)" data-testid="native-usdt-reject" @click="decideManualReview(selectedOrder.id, false)">{{ t('payment.admin.manualReviewReject') }}</button>
            </div>
          </template>
        </section>
        <!-- Audit Logs -->
        <div v-if="orderAuditLogs.length > 0" class="border-t border-gray-200 pt-4 dark:border-dark-600">
          <p class="mb-2 text-xs font-medium text-gray-500 dark:text-gray-400">{{ t('payment.admin.auditLogs') }}</p>
          <div class="max-h-48 space-y-2 overflow-y-auto">
            <div v-for="log in orderAuditLogs" :key="log.id" class="rounded-lg border border-gray-100 bg-gray-50 p-2.5 dark:border-dark-600 dark:bg-dark-800">
              <div class="flex items-center justify-between">
                <span class="text-xs font-medium text-gray-700 dark:text-gray-300">{{ log.action }}</span>
                <span class="text-xs text-gray-500">{{ formatDateTime(log.created_at) }}</span>
              </div>
              <div v-if="log.detail" class="mt-1 break-all text-xs text-gray-500 dark:text-gray-400">{{ log.detail }}</div>
              <div v-if="log.operator" class="mt-1 text-xs text-gray-500">{{ t('payment.admin.operator') }}: {{ log.operator }}</div>
            </div>
          </div>
        </div>
      </div>
    </BaseDialog>

    <AdminRefundDialog :show="showRefundDialog" :order="selectedOrder" :submitting="refundSubmitting" :require-force="refundRequireForce" :warning="refundWarning" @confirm="handleRefund" @cancel="closeRefundDialog" />
  </AppLayout>
</template>

<script setup lang="ts">
import { ref, reactive, computed, onMounted } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { adminPaymentAPI } from '@/api/admin/payment'
import { extractI18nErrorMessage } from '@/utils/apiError'
import { formatOrderDateTime } from '@/components/payment/orderUtils'
import type { NativeUsdtOrderEvidence, PaymentManualReview, PaymentOrder, PaymentOrderAuditLog } from '@/types/payment'
import AppLayout from '@/components/layout/AppLayout.vue'
import Pagination from '@/components/common/Pagination.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Select from '@/components/common/Select.vue'
import Icon from '@/components/icons/Icon.vue'
import AdminRefundDialog from '@/components/admin/payment/AdminRefundDialog.vue'
import OrderStatusBadge from '@/components/payment/OrderStatusBadge.vue'
import OrderTable from '@/components/payment/OrderTable.vue'
import { currencySymbol } from '@/components/payment/currency'

const { t } = useI18n()
const appStore = useAppStore()

const ordersLoading = ref(false)
const orders = ref<PaymentOrder[]>([])
const orderSearch = ref('')
const orderFilters = reactive({ status: '', payment_type: '', order_type: '' })
const orderPagination = reactive({ page: 1, page_size: 20, total: 0 })
const selectedOrder = ref<PaymentOrder | null>(null)
const showDetailDialog = ref(false)
const showRefundDialog = ref(false)
const refundSubmitting = ref(false)
const refundRequireForce = ref(false)
const refundWarning = ref('')
const refundQueryingIds = ref(new Set<number>())
const orderAuditLogs = ref<PaymentOrderAuditLog[]>([])
const nativeEvidence = ref<NativeUsdtOrderEvidence | null>(null)
const nativeEvidenceLoading = ref(false)
const nativeEvidenceError = ref('')
const retryingOrders = ref(new Set<number>())
const reviewInFlight = ref(new Set<number>())
let detailGeneration = 0
const manualReviews = ref<PaymentManualReview[]>([])
const manualReviewsLoading = ref(false)
const selectedReview = computed(() => manualReviews.value.find(review => review.order_id === selectedOrder.value?.id))
const creditedAmountSymbol = currencySymbol('USD')
const usdtAuditDisplayFields = new Set([
  'network', 'networkkey', 'chainidentity', 'chainid', 'requestednetwork', 'settlednetwork', 'configurednetworks',
  'assetcontract', 'contractaddress', 'mint', 'mintaddress',
])

function formatOrderAuditDetail(detail: string | null, paymentType: string | undefined): string | null {
  if (!detail || (paymentType !== 'native_usdt' && paymentType !== 'epusdt')) return detail
  try {
    let changed = false
    const formatted = JSON.stringify(JSON.parse(detail), (key: string, value: unknown) => {
      if (!usdtAuditDisplayFields.has(key.replace(/_/g, '').toLowerCase())) return value
      changed = true
      return undefined
    })
    return changed ? formatted : detail
  } catch {
    return detail
  }
}

function needsOfflineRefund(order: PaymentOrder): boolean {
  return ['native_usdt', 'epusdt'].includes(order.payment_type) &&
    ['COMPLETED', 'PARTIALLY_REFUNDED', 'REFUND_REQUESTED', 'REFUND_FAILED', 'REFUND_PENDING'].includes(order.status)
}

function paymentAmountSymbol(order: PaymentOrder | null | undefined): string {
  return currencySymbol(order?.currency)
}

let debounceTimer: ReturnType<typeof setTimeout> | null = null
function debounceLoadOrders() {
  if (debounceTimer) clearTimeout(debounceTimer)
  debounceTimer = setTimeout(() => loadOrders(), 300)
}

async function loadOrders() {
  ordersLoading.value = true
  try {
    const res = await adminPaymentAPI.getOrders({
      page: orderPagination.page, page_size: orderPagination.page_size,
      keyword: orderSearch.value || undefined, status: orderFilters.status || undefined,
      payment_type: orderFilters.payment_type || undefined, order_type: orderFilters.order_type || undefined,
    })
    orders.value = res.data.items || []
    orderPagination.total = res.data.total || 0
  } catch (err: unknown) {
    appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error')))
  } finally { ordersLoading.value = false }
}

async function loadManualReviews() {
  manualReviewsLoading.value = true
  try {
    const res = await adminPaymentAPI.getManualReviews({ page: 1, page_size: 50 })
    manualReviews.value = res.data.items || []
  } catch (err: unknown) {
    appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error')))
  } finally { manualReviewsLoading.value = false }
}

async function decideManualReview(orderId: number, approve: boolean) {
  if (reviewInFlight.value.has(orderId)) return
  const note = window.prompt(t(approve ? 'payment.admin.manualReviewApprovePrompt' : 'payment.admin.manualReviewRejectPrompt'))?.trim()
  if (!note) return
  reviewInFlight.value.add(orderId)
  try {
    if (approve) await adminPaymentAPI.approveManualReview(orderId, note)
    else await adminPaymentAPI.rejectManualReview(orderId, note)
    await Promise.all([loadManualReviews(), loadOrders(), refreshOpenDetail(orderId)])
    appStore.showSuccess(t(approve ? 'payment.admin.manualReviewApproved' : 'payment.admin.manualReviewRejected'))
  } catch (err: unknown) {
    appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error')))
  } finally {
    reviewInFlight.value.delete(orderId)
  }
}


function handleOrderPageChange(page: number) { orderPagination.page = page; loadOrders() }
function handleOrderPageSizeChange(size: number) { orderPagination.page_size = size; orderPagination.page = 1; loadOrders() }

const statusFilterOptions = computed(() => [
  { value: '', label: t('payment.admin.allStatuses') },
  { value: 'PENDING', label: t('payment.status.pending') },
  { value: 'PAID', label: t('payment.status.paid') },
  { value: 'COMPLETED', label: t('payment.status.completed') },
  { value: 'EXPIRED', label: t('payment.status.expired') },
  { value: 'CANCELLED', label: t('payment.status.cancelled') },
  { value: 'FAILED', label: t('payment.status.failed') },
  { value: 'REFUNDED', label: t('payment.status.refunded') },
  { value: 'REFUND_REQUESTED', label: t('payment.status.refund_requested') },
  { value: 'REFUND_PENDING', label: t('payment.status.refund_pending') },
  { value: 'REFUND_FAILED', label: t('payment.status.refund_failed') },
])

const paymentTypeFilterOptions = computed(() => [
  { value: '', label: t('payment.admin.allPaymentTypes') },
  { value: 'alipay', label: t('payment.methods.alipay') },
  { value: 'wxpay', label: t('payment.methods.wxpay') },
  { value: 'stripe', label: t('payment.methods.stripe') },
  { value: 'airwallex', label: t('payment.methods.airwallex') },
  { value: 'native_usdt', label: t('payment.methods.native_usdt') },
])

const orderTypeFilterOptions = computed(() => [
  { value: '', label: t('payment.admin.allOrderTypes') },
  { value: 'balance', label: t('payment.admin.balanceOrder') },
  { value: 'subscription', label: t('payment.admin.subscriptionOrder') },
])

function showOrderDetail(order: PaymentOrder) {
  openOrderDetail(order.id, order)
}

function showReviewEvidence(review: PaymentManualReview) {
  openOrderDetail(review.order_id, orders.value.find(order => order.id === review.order_id) ?? null)
}

function openOrderDetail(orderId: number, order: PaymentOrder | null) {
  const generation = ++detailGeneration
  selectedOrder.value = order
  orderAuditLogs.value = []
  nativeEvidence.value = null
  nativeEvidenceLoading.value = false
  nativeEvidenceError.value = ''
  showDetailDialog.value = true
  void readOrderDetail(orderId, generation)
}

function closeOrderDetail() {
  detailGeneration += 1
  showDetailDialog.value = false
}

async function readOrderDetail(orderId: number, generation: number) {
  try {
    const res = await adminPaymentAPI.getOrder(orderId)
    if (generation !== detailGeneration) return
    if (res.data.order?.id === orderId) selectedOrder.value = res.data.order
    orderAuditLogs.value = (res.data.auditLogs ?? res.data.audit_logs ?? []).map(log => ({
      ...log,
      detail: formatOrderAuditDetail(log.detail, selectedOrder.value?.payment_type),
    }))
  } catch (error: unknown) {
    if (generation === detailGeneration) appStore.showError(extractI18nErrorMessage(error, t, 'payment.errors', t('common.error')))
  }
  if (generation === detailGeneration && selectedOrder.value?.payment_type === 'native_usdt') {
    await loadNativeUsdtEvidence(orderId, generation)
  }
}

async function refreshOpenDetail(orderId: number) {
  if (showDetailDialog.value && selectedOrder.value?.id === orderId) {
    await readOrderDetail(orderId, ++detailGeneration)
  }
}

async function loadNativeUsdtEvidence(orderId: number, generation: number) {
  nativeEvidenceLoading.value = true
  nativeEvidenceError.value = ''
  try {
    const { data } = await adminPaymentAPI.getNativeUsdtEvidence(orderId)
    if (generation === detailGeneration && data.order_id === orderId) nativeEvidence.value = data
  } catch (error: unknown) {
    if (generation === detailGeneration) nativeEvidenceError.value = extractI18nErrorMessage(error, t, 'payment.errors', t('payment.nativeUsdt.evidenceReadFailed'))
  } finally {
    if (generation === detailGeneration) nativeEvidenceLoading.value = false
  }
}

async function retryNativeUsdtFulfillment() {
  const orderId = selectedOrder.value?.id
  if (!orderId || retryingOrders.value.has(orderId)) return
  retryingOrders.value.add(orderId)
  try {
    await adminPaymentAPI.retryNativeUsdtFulfillment(orderId)
    await Promise.all([refreshOpenDetail(orderId), loadOrders(), loadManualReviews()])
    appStore.showSuccess(t('payment.nativeUsdt.retrySubmitted'))
  } catch (error: unknown) {
    appStore.showError(extractI18nErrorMessage(error, t, 'payment.errors', t('common.error')))
  } finally {
    retryingOrders.value.delete(orderId)
  }
}

async function handleCancelOrder(order: PaymentOrder) {
  try { await adminPaymentAPI.cancelOrder(order.id); appStore.showSuccess(t('payment.admin.orderCancelled')); loadOrders() }
  catch (err: unknown) { appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error'))) }
}

async function handleRetryOrder(order: PaymentOrder) {
  try { await adminPaymentAPI.retryRecharge(order.id); appStore.showSuccess(t('payment.admin.retrySuccess')); loadOrders() }
  catch (err: unknown) { appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error'))) }
}

function openRefundDialog(order: PaymentOrder) {
  selectedOrder.value = order
  refundRequireForce.value = false
  refundWarning.value = ''
  showRefundDialog.value = true
}

function closeRefundDialog() {
  showRefundDialog.value = false
  refundRequireForce.value = false
  refundWarning.value = ''
}

function isRefundPendingWarning(warning: string | undefined): boolean {
  return /pending|处理中|待/.test(String(warning || '').toLowerCase())
}

async function handleRefund(data: { amount: number; reason: string; deduct_balance: boolean; force: boolean }) {
  if (!selectedOrder.value) return
  refundSubmitting.value = true
  try {
    const res = await adminPaymentAPI.refundOrder(selectedOrder.value.id, { amount: data.amount, reason: data.reason, deduct_balance: data.deduct_balance, force: data.force })
    if (res.data.success) {
      appStore.showSuccess(t('payment.admin.refundSuccess'))
      closeRefundDialog()
      loadOrders()
      return
    }
    if (isRefundPendingWarning(res.data.warning)) {
      appStore.showSuccess(t('payment.admin.refundPending'))
      closeRefundDialog()
      loadOrders()
      return
    }
    if (res.data.require_force) {
      // Backend needs an explicit force confirmation (e.g. the user spent their
      // balance after requesting the refund). Keep the dialog open and surface
      // the force checkbox instead of dropping the admin back to the list.
      refundRequireForce.value = true
      refundWarning.value = res.data.warning || ''
      return
    }
    appStore.showError(res.data.warning || t('common.error'))
  } catch (err: unknown) { appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error'))) }
  finally { refundSubmitting.value = false }
}

async function handleQueryRefund(order: PaymentOrder) {
  refundQueryingIds.value = new Set(refundQueryingIds.value).add(order.id)
  try {
    const res = await adminPaymentAPI.queryRefund(order.id)
    if (res.data.success) {
      appStore.showSuccess(t('payment.admin.refundSuccess'))
    } else if (isRefundPendingWarning(res.data.warning)) {
      appStore.showSuccess(t('payment.admin.refundPending'))
    } else {
      appStore.showError(res.data.warning || t('common.error'))
    }
    loadOrders()
  } catch (err: unknown) {
    appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error')))
  } finally {
    const next = new Set(refundQueryingIds.value)
    next.delete(order.id)
    refundQueryingIds.value = next
  }
}

function formatDateTime(dateStr: string): string { return formatOrderDateTime(dateStr) }

onMounted(() => { loadOrders(); loadManualReviews() })
</script>
