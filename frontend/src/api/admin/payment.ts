/**
 * Admin Payment API endpoints
 * Handles payment management operations for administrators
 */

import { apiClient } from '../client'
import type {
  DashboardStats,
  PaymentOrder,
  PaymentChannel,
  SubscriptionPlan,
  ProviderInstance
} from '@/types/payment'
import type { BasePaginationResponse } from '@/types'
import type { PaymentManualReview, PaymentOrderAuditLog } from '@/types/payment'
import type { NativeUsdtAdminSettings, NativeUsdtOrderEvidence } from '@/types/payment'

export interface UpdateNativeUsdtSettingsRequest {
  expected_version: number
  enabled?: boolean
  balance_multiplier?: number
  fee_rate?: number
  min_amount?: number
  max_amount?: number
  daily_limit?: number
  grace_minutes?: number
  step?: string
  max_tail_steps?: number
  cooldown_minutes?: number
  quote_url?: string
  clear_quote_url?: boolean
  quote_ttl_seconds?: number
  networks: Record<string, { enabled?: boolean; receive_address?: string; min_confirmations?: number; rpc_url?: string; clear_rpc_url?: boolean }>
}

/** Admin-facing payment config returned by GET /admin/payment/config */
export interface AdminPaymentConfig {
  enabled: boolean
  min_amount: number
  max_amount: number
  daily_limit: number
  order_timeout_minutes: number
  max_pending_orders: number
  enabled_payment_types: string[]
  balance_disabled: boolean
  balance_recharge_multiplier: number
  subscription_usd_to_cny_rate: number
  recharge_fee_rate: number
  epusdt_enabled: boolean
  epusdt_balance_multiplier: number
  epusdt_fee_rate: number
  epusdt_min_amount: number
  epusdt_max_amount: number
  epusdt_daily_limit: number
  epusdt_grace_minutes: number
  epusdt_help_text: string
  load_balance_strategy: string
  product_name_prefix: string
  product_name_suffix: string
  help_image_url: string
  help_text: string
}

/** Fields accepted by PUT /admin/payment/config (all optional via pointer semantics) */
export interface UpdatePaymentConfigRequest {
  enabled?: boolean
  min_amount?: number
  max_amount?: number
  daily_limit?: number
  order_timeout_minutes?: number
  max_pending_orders?: number
  enabled_payment_types?: string[]
  balance_disabled?: boolean
  balance_recharge_multiplier?: number
  subscription_usd_to_cny_rate?: number
  recharge_fee_rate?: number
  epusdt_enabled?: boolean
  epusdt_balance_multiplier?: number
  epusdt_fee_rate?: number
  epusdt_min_amount?: number
  epusdt_max_amount?: number
  epusdt_daily_limit?: number
  epusdt_grace_minutes?: number
  epusdt_help_text?: string
  load_balance_strategy?: string
  product_name_prefix?: string
  product_name_suffix?: string
  help_image_url?: string
  help_text?: string
}

export interface RefundResult {
  success: boolean
  warning?: string
  require_force?: boolean
  balance_deducted?: number
  subscription_days_deducted?: number
}

export const adminPaymentAPI = {
  getNativeUsdtSettings() {
    return apiClient.get<NativeUsdtAdminSettings>('/admin/settings/native-usdt')
  },
  updateNativeUsdtSettings(data: UpdateNativeUsdtSettingsRequest) {
    return apiClient.put<NativeUsdtAdminSettings>('/admin/settings/native-usdt', data)
  },
  getNativeUsdtEvidence(id: number) {
    return apiClient.get<NativeUsdtOrderEvidence>(`/admin/payment/native-usdt/orders/${id}/evidence`)
  },
  retryNativeUsdtFulfillment(id: number) {
    return apiClient.post(`/admin/payment/native-usdt/orders/${id}/retry`)
  },
  // ==================== Config ====================

  /** Get payment configuration (admin view) */
  getConfig() {
    return apiClient.get<AdminPaymentConfig>('/admin/payment/config')
  },

  /** Update payment configuration */
  updateConfig(data: UpdatePaymentConfigRequest) {
    return apiClient.put('/admin/payment/config', data)
  },

  // ==================== Dashboard ====================

  /** Get payment dashboard statistics */
  getDashboard(days?: number) {
    return apiClient.get<DashboardStats>('/admin/payment/dashboard', {
      params: days ? { days } : undefined
    })
  },

  // ==================== Orders ====================

  /** Get all orders (paginated, with filters) */
  getOrders(params?: {
    page?: number
    page_size?: number
    status?: string
    payment_type?: string
    user_id?: number
    keyword?: string
    start_date?: string
    end_date?: string
    order_type?: string
  }) {
    return apiClient.get<BasePaginationResponse<PaymentOrder>>('/admin/payment/orders', { params })
  },

  /** Get a specific order by ID */
  getOrder(id: number) {
    return apiClient.get<{ order: PaymentOrder; auditLogs?: PaymentOrderAuditLog[]; audit_logs?: PaymentOrderAuditLog[] }>(`/admin/payment/orders/${id}`)
  },


  getManualReviews(params?: { page?: number; page_size?: number }) {
    return apiClient.get<BasePaginationResponse<PaymentManualReview>>('/admin/payment/orders/manual-reviews', { params })
  },

  approveManualReview(id: number, note: string) {
    return apiClient.post(`/admin/payment/orders/${id}/manual-review/approve`, { note })
  },

  rejectManualReview(id: number, note: string) {
    return apiClient.post(`/admin/payment/orders/${id}/manual-review/reject`, { note })
  },

  /** Cancel an order (admin) */
  cancelOrder(id: number) {
    return apiClient.post(`/admin/payment/orders/${id}/cancel`)
  },

  /** Retry recharge for a failed order */
  retryRecharge(id: number) {
    return apiClient.post(`/admin/payment/orders/${id}/retry`)
  },

  /** Process a refund */
  refundOrder(id: number, data: { amount: number; reason: string; deduct_balance?: boolean; force?: boolean }) {
    return apiClient.post<RefundResult>(`/admin/payment/orders/${id}/refund`, data)
  },

  /** Query and finalize a pending refund */
  queryRefund(id: number) {
    return apiClient.post<RefundResult>(`/admin/payment/orders/${id}/refund/query`)
  },

  // ==================== Channels ====================

  /** Get all payment channels */
  getChannels() {
    return apiClient.get<PaymentChannel[]>('/admin/payment/channels')
  },

  /** Create a payment channel */
  createChannel(data: Partial<PaymentChannel>) {
    return apiClient.post<PaymentChannel>('/admin/payment/channels', data)
  },

  /** Update a payment channel */
  updateChannel(id: number, data: Partial<PaymentChannel>) {
    return apiClient.put<PaymentChannel>(`/admin/payment/channels/${id}`, data)
  },

  /** Delete a payment channel */
  deleteChannel(id: number) {
    return apiClient.delete(`/admin/payment/channels/${id}`)
  },

  // ==================== Subscription Plans ====================

  /** Get all subscription plans */
  getPlans() {
    return apiClient.get<SubscriptionPlan[]>('/admin/payment/plans')
  },

  /** Create a subscription plan */
  createPlan(data: Record<string, unknown>) {
    return apiClient.post<SubscriptionPlan>('/admin/payment/plans', data)
  },

  /** Update a subscription plan */
  updatePlan(id: number, data: Record<string, unknown>) {
    return apiClient.put<SubscriptionPlan>(`/admin/payment/plans/${id}`, data)
  },

  /** Delete a subscription plan */
  deletePlan(id: number) {
    return apiClient.delete(`/admin/payment/plans/${id}`)
  },

  // ==================== Provider Instances ====================

  /** Get all provider instances */
  getProviders() {
    return apiClient.get<ProviderInstance[]>('/admin/payment/providers')
  },

  /** Create a provider instance */
  createProvider(data: Partial<ProviderInstance>) {
    return apiClient.post<ProviderInstance>('/admin/payment/providers', data)
  },

  /** Update a provider instance */
  updateProvider(id: number, data: Partial<ProviderInstance>) {
    return apiClient.put<ProviderInstance>(`/admin/payment/providers/${id}`, data)
  },

  /** Delete a provider instance */
  deleteProvider(id: number) {
    return apiClient.delete(`/admin/payment/providers/${id}`)
  }
}

export default adminPaymentAPI
