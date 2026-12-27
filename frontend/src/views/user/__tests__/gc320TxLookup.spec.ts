import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import type { NativeUsdtOrderEvidence, NativeUsdtVerifyResult, PaymentManualReview, PaymentOrder } from '@/types/payment'

const mocks = vi.hoisted(() => ({
  getOrder: vi.fn(), verifyTx: vi.fn(), pollOrder: vi.fn(), rechargeHistory: vi.fn(), profile: vi.fn(),
  resolve: vi.fn(), legacyVerify: vi.fn(), publicVerify: vi.fn(),
  listAdminOrders: vi.fn(), adminDetail: vi.fn(), evidence: vi.fn(), manualReviews: vi.fn(),
  approve: vi.fn(), reject: vi.fn(), retry: vi.fn(), showSuccess: vi.fn(), showError: vi.fn(),
  route: { query: {} as Record<string, string> },
}))
vi.mock('@/api/payment', () => ({ paymentAPI: {
  getOrder: mocks.getOrder, verifyNativeUsdtTx: mocks.verifyTx, getMyOrders: mocks.rechargeHistory,
  resolveOrderPublicByResumeToken: mocks.resolve, verifyOrder: mocks.legacyVerify, verifyOrderPublic: mocks.publicVerify,
} }))
vi.mock('@/api/admin/payment', () => {
  const adminPaymentAPI = {
    getOrders: mocks.listAdminOrders, getOrder: mocks.adminDetail, getNativeUsdtEvidence: mocks.evidence,
    getManualReviews: mocks.manualReviews, approveManualReview: mocks.approve, rejectManualReview: mocks.reject,
    retryNativeUsdtFulfillment: mocks.retry,
  }
  return { adminPaymentAPI, default: adminPaymentAPI }
})
vi.mock('@/stores/payment', () => ({ usePaymentStore: () => ({ pollOrderStatus: mocks.pollOrder }) }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ refreshUser: mocks.profile }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess: mocks.showSuccess, showError: mocks.showError }) }))
vi.mock('@/stores/subscriptions', () => ({ useSubscriptionStore: () => ({ fetchActiveSubscriptions: vi.fn() }) }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard: vi.fn() }) }))
vi.mock('qrcode', () => ({ default: { toDataURL: vi.fn().mockResolvedValue('data:image/png;base64,dGVzdA==') } }))
vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, te: () => true }),
}))
vi.mock('vue-router', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-router')>(),
  useRoute: () => mocks.route,
  useRouter: () => ({ push: vi.fn() }),
}))

import NativeUsdtCheckout from '@/components/payment/NativeUsdtCheckout.vue'
import PaymentResultView from '../PaymentResultView.vue'
import AdminOrdersView from '@/views/admin/orders/AdminOrdersView.vue'

const solanaSignature = 'AbCdEfGhJk'.repeat(8)
const finalHash = '0x' + 'ab'.repeat(32)
const order = (status: PaymentOrder['status'], id = 42, network = 'tron'): PaymentOrder => ({
  id, user_id: 7, amount: 105, pay_amount: 70, currency: 'CNY', fee_rate: 0, payment_type: 'native_usdt',
  out_trade_no: 'fixture-' + id, status, order_type: 'balance', created_at: '2026-12-27T00:00:00Z',
  expires_at: '2099-01-02T00:00:00Z', refund_amount: 0,
  paid_at: status === 'PAID' || status === 'COMPLETED' ? '2026-12-27T00:00:01Z' : undefined,
  native_usdt: {
    intent_id: 33, network, network_display_name: network, chain_identity: network + ':mainnet', asset: 'USDT',
    asset_contract: 'fixture', asset_decimals: 6, receive_address: 'fixture-address', currency: 'CNY',
    base_amount: '70.00', payable_usdt: '10.000100', payable_raw_units: '10000100', credit_amount: '105.00000000',
    required_confirmations: 3, quote_source: 'fixture', quote_expires_at: '2026-12-27T00:05:00Z',
    payment_deadline: '2099-01-02T00:00:00Z', config_version: 4,
  },
})
const lookup = (reason: string, overrides: Partial<NativeUsdtVerifyResult> = {}): NativeUsdtVerifyResult => ({
  order_id: 42, out_trade_no: 'fixture-42', tx_hash: solanaSignature, network: 'solana', status: 'PENDING',
  intent_status: 'awaiting_confirmation', matched: false, credited: false, already_credited: false, confirmations: 1,
  required_confirmations: 3, reason, payable_usdt: '10.000100', credit_amount: '105.00000000',
  payment_deadline: '2099-01-02T00:00:00Z', ...overrides,
})
const evidence = (status: string, id = 42): NativeUsdtOrderEvidence => ({
  order_id: id, out_trade_no: 'fixture-' + id, order_status: status, payment_type: 'native_usdt', network: 'tron',
  chain_identity: 'tron:mainnet', receive_address: 'fixture-address', payable_usdt: '10.000100', payable_raw_units: '10000100',
  expected_credit: '105.00000000', required_confirmations: 3, intent_status: 'needs_review', payment_deadline: '2099-01-02T00:00:00Z',
  review_reason: 'out_of_window', claims: [],
  events: [{ tx_hash: finalHash, event_index: 0, finality: 'final', amount_raw_units: '10000100', confirmations: 7, block_number: 3, source: 'test' }],
})
const review: PaymentManualReview = {
  order_id: 42, out_trade_no: 'fixture-42', user_id: 7, status: 'PENDING', amount: 105, pay_amount: 70,
  currency: 'CNY', requested_network: 'binance', network_display_name: 'BSC', trade_no: finalHash,
  detail: 'out_of_window', operator: 'fixture', created_at: '2026-12-27T00:00:00Z',
}

enableAutoUnmount(afterEach)
beforeEach(() => {
  vi.resetAllMocks()
  mocks.route.query = {}
  mocks.profile.mockResolvedValue({ balance: 248.5 })
  mocks.rechargeHistory.mockResolvedValue({ data: { items: [] } })
  mocks.listAdminOrders.mockResolvedValue({ data: { items: [], total: 0 } })
  mocks.manualReviews.mockResolvedValue({ data: { items: [], total: 0 } })
  localStorage.clear()
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

async function openCashier(network = 'solana') {
  mocks.getOrder.mockResolvedValue({ data: order('PENDING', 42, network) })
  const wrapper = mount(NativeUsdtCheckout, { props: { orderId: 42 } })
  await flushPromises()
  return wrapper
}

async function openAdmin() {
  const wrapper = mount(AdminOrdersView, { global: { stubs: {
    AppLayout: { template: '<main><slot /></main>' }, BaseDialog: { props: ['show'], template: '<dialog v-if="show" open><slot/></dialog>' },
    OrderTable: { props: ['orders', 'loading', 'showUser'], template: '<div><div v-for="row in orders" :key="row.id"><slot name="actions" :row="row" /></div></div>' },
    AdminRefundDialog: true, Icon: true, Select: true, Pagination: true,
  } } })
  await flushPromises()
  return wrapper
}

describe('W01 authenticated hash lookup', () => {
  it('keeps the Solana signature case and blocks invalid or concurrent submissions', async () => {
    const wrapper = await openCashier()
    const form = wrapper.get('[data-testid="native-usdt-lookup"]')
    await form.get('input').setValue('invalid-hash')
    await form.trigger('submit')
    expect(mocks.verifyTx).not.toHaveBeenCalled()
    let finish: (value: { data: NativeUsdtVerifyResult }) => void = () => {}
    mocks.verifyTx.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    await form.get('input').setValue(' ' + solanaSignature + ' ')
    await form.trigger('submit')
    await form.trigger('submit')
    expect(mocks.verifyTx).toHaveBeenCalledTimes(1)
    expect(mocks.verifyTx).toHaveBeenCalledWith(42, solanaSignature)
    finish({ data: lookup('awaiting_confirmation') })
    await flushPromises()
    expect(wrapper.text()).toContain('payment.nativeUsdt.confirmationProgress')
    expect(wrapper.find('[data-testid="native-usdt-wallet-balance"]').exists()).toBe(false)
    expect(mocks.profile).not.toHaveBeenCalled()
  })

  it('normalizes TRON tx IDs and displays partial versus rejected matches without crediting', async () => {
    const wrapper = await openCashier('tron')
    const form = wrapper.get('[data-testid="native-usdt-lookup"]')
    await form.get('input').setValue('0x' + 'AB'.repeat(32))
    mocks.verifyTx.mockResolvedValueOnce({ data: lookup('under_amount') })
    await form.trigger('submit')
    await flushPromises()
    expect(mocks.verifyTx).toHaveBeenLastCalledWith(42, 'ab'.repeat(32))
    expect(wrapper.text()).toContain('payment.nativeUsdt.reason.under_amount')
    mocks.verifyTx.mockResolvedValueOnce({ data: lookup('wrong_recipient') })
    await form.trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('payment.nativeUsdt.reason.wrong_recipient')
    expect(mocks.profile).not.toHaveBeenCalled()
  })
})

describe('W02 server-completed balance and result', () => {
  it('waits for COMPLETED even when verify reports credited and the read says PAID', async () => {
    vi.useFakeTimers()
    const wrapper = await openCashier()
    mocks.verifyTx.mockResolvedValueOnce({ data: lookup('matched_unique', { credited: true, matched: true, status: 'PAID' }) })
    mocks.getOrder.mockResolvedValueOnce({ data: order('PAID', 42, 'solana') }).mockResolvedValueOnce({ data: order('COMPLETED', 42, 'solana') })
    const form = wrapper.get('[data-testid="native-usdt-lookup"]')
    await form.get('input').setValue(solanaSignature)
    await form.trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('payment.nativeUsdt.fulfillmentPending')
    expect(mocks.profile).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(3500)
    await flushPromises()
    expect(mocks.profile).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="native-usdt-wallet-balance"]').text()).toContain('248.5')
  })

  it('polls the native result and reads the wallet and completed recharge history after COMPLETED', async () => {
    vi.useFakeTimers()
    mocks.route.query = { order_id: '42', native_usdt: '1', status: 'success', out_trade_no: 'untrusted' }
    mocks.pollOrder.mockResolvedValueOnce(order('RECHARGING')).mockResolvedValueOnce(order('COMPLETED'))
    mocks.rechargeHistory.mockResolvedValue({ data: { items: [order('COMPLETED')] } })
    const wrapper = mount(PaymentResultView)
    await flushPromises()
    expect(wrapper.text()).toContain('payment.result.processing')
    expect(wrapper.text()).not.toContain('payment.result.success')
    expect(mocks.profile).not.toHaveBeenCalled()
    expect(mocks.rechargeHistory).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(wrapper.text()).toContain('payment.result.success')
    expect(wrapper.text()).toContain('10.000100 USDT')
    expect(mocks.pollOrder).toHaveBeenCalledTimes(2)
    expect(mocks.profile).toHaveBeenCalledTimes(1)
    expect(mocks.rechargeHistory).toHaveBeenCalledWith({ page: 1, page_size: 10, status: 'COMPLETED' })
    expect(wrapper.get('[data-testid="native-usdt-result-wallet"]').text()).toContain('248.5')
    expect(wrapper.get('[data-testid="native-usdt-result-record"]').exists()).toBe(true)
    expect(mocks.legacyVerify).not.toHaveBeenCalled()
    expect(mocks.publicVerify).not.toHaveBeenCalled()
  })

  it('can retry the authenticated order after the first result read fails', async () => {
    mocks.route.query = { order_id: '42', native_usdt: '1' }
    mocks.pollOrder.mockResolvedValueOnce(null).mockResolvedValueOnce(order('PAID'))
    const wrapper = mount(PaymentResultView)
    await flushPromises()
    expect(wrapper.text()).toContain('payment.nativeUsdt.readFailed')
    await wrapper.findAll('button').find(button => button.text() === 'payment.nativeUsdt.orderReadRetry')!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('payment.result.processing')
    expect(mocks.profile).not.toHaveBeenCalled()
  })
})

describe('W03 official admin evidence and review', () => {
  it('loads exact evidence and reads back after native fulfillment retry', async () => {
    const paid = order('PAID')
    const completed = order('COMPLETED')
    delete paid.native_usdt
    delete completed.native_usdt
    const receiveAddress = '0x1234567890abcdef1234567890abcdef12345678'
    const contract = '0x1111111111111111111111111111111111111111'
    const mint = 'Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB'
    const chain = 'evm:56'
    const paidEvidence = evidence('PAID')
    const bscEvidence = {
      ...paidEvidence, network: 'binance',
      chain_identity: chain, receive_address: receiveAddress,
      events: [{ ...paidEvidence.events[0], asset_contract: contract }],
    }
    const auditLog = {
      id: 1, action: 'ORDER_PAID', operator: 'fixture', created_at: paid.created_at,
      detail: JSON.stringify({
        network: 'binance', chainIdentity: chain, asset_contract: contract, mint,
        blockTransactionID: 'fixture-audit-transaction', eventIndex: 8, amountRaw: '10000100',
        receive_address: receiveAddress, note: 'manual evidence retained',
      }),
    }
    mocks.listAdminOrders.mockResolvedValue({ data: { items: [paid], total: 1 } })
    mocks.adminDetail.mockResolvedValueOnce({ data: { order: paid, auditLogs: [auditLog] } }).mockResolvedValueOnce({ data: { order: completed, auditLogs: [] } })
    mocks.evidence.mockResolvedValueOnce({ data: { ...bscEvidence, network_display_name: 'BSC' } })
      .mockResolvedValueOnce({ data: { ...bscEvidence, order_status: 'COMPLETED' } })
    mocks.retry.mockResolvedValue({})
    const wrapper = await openAdmin()
    await wrapper.findAll('button').find(button => button.text() === 'common.view')!.trigger('click')
    await flushPromises()
    const panel = wrapper.get('[data-testid="native-usdt-evidence"]')
    expect(panel.text()).toContain('10.000100 USDT')
    expect(panel.text()).toContain(finalHash)
    expect(panel.text()).toContain(receiveAddress)
    expect(panel.text()).not.toContain(chain)
    expect(panel.text()).not.toContain(contract)
    expect(panel.findAll('dd').map(item => item.text())).toContain('BSC')
    const detail = wrapper.get('dialog').text()
    for (const raw of ['binance', chain, contract, mint]) expect(detail).not.toContain(raw)
    expect(detail).toContain(JSON.stringify({
      blockTransactionID: 'fixture-audit-transaction', eventIndex: 8, amountRaw: '10000100',
      receive_address: receiveAddress, note: 'manual evidence retained',
    }))
    await panel.get('[data-testid="native-usdt-retry"]').trigger('click')
    await flushPromises()
    expect(mocks.retry).toHaveBeenCalledTimes(1)
    expect(mocks.retry).toHaveBeenCalledWith(42)
    expect(mocks.evidence).toHaveBeenCalledTimes(2)
    expect(panel.text()).toContain('COMPLETED')
    expect(panel.findAll('dd').map(item => item.text())).toContain('—')
    expect(panel.text()).not.toContain('binance')
    expect(panel.text()).not.toContain(chain)
    expect(panel.find('[data-testid="native-usdt-retry"]').exists()).toBe(false)
  })

  it.each([true, false])('loads review evidence and refreshes its order after a decision (approved=%s)', async approve => {
    const queueItem = approve ? review : { ...review, network_display_name: undefined, requested_network: 'evm:56' }
    mocks.manualReviews.mockResolvedValueOnce({ data: { items: [queueItem], total: 1 } }).mockResolvedValueOnce({ data: { items: [], total: 0 } })
    mocks.adminDetail.mockResolvedValueOnce({ data: { order: order('PENDING') } }).mockResolvedValueOnce({ data: { order: order(approve ? 'COMPLETED' : 'FAILED') } })
    mocks.evidence.mockResolvedValueOnce({ data: evidence('PENDING') }).mockResolvedValueOnce({ data: evidence(approve ? 'COMPLETED' : 'FAILED') })
    vi.spyOn(window, 'prompt').mockReturnValue('verified in local test')
    const wrapper = await openAdmin()
    const queueCard = wrapper.get('[data-testid="manual-review-item"]')
    const amount = queueCard.findAll('span')[1]
    expect(amount.text()).toBe(approve ? '70.00 CNY · BSC' : '70.00 CNY')
    expect(queueCard.text()).not.toContain(queueItem.requested_network)
    await queueCard.findAll('button').find(button => button.text() === 'common.view')!.trigger('click')
    await flushPromises()
    const panel = wrapper.get('[data-testid="native-usdt-evidence"]')
    await panel.get(approve ? '[data-testid="native-usdt-approve"]' : '[data-testid="native-usdt-reject"]').trigger('click')
    await flushPromises()
    expect(approve ? mocks.approve : mocks.reject).toHaveBeenCalledTimes(1)
    expect(approve ? mocks.approve : mocks.reject).toHaveBeenCalledWith(42, 'verified in local test')
    expect(mocks.evidence).toHaveBeenCalledTimes(2)
    expect(panel.text()).toContain(approve ? 'COMPLETED' : 'FAILED')
    expect(wrapper.find('[data-testid="manual-review-item"]').exists()).toBe(false)
  })
})
