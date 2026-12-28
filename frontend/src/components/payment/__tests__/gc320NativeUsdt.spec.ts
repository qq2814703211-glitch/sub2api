import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import QRCode from 'qrcode'
import jsQR from 'jsqr'
import type { NativeUsdtAdminSettings, PaymentOrder } from '@/types/payment'

const mocks = vi.hoisted(() => ({
  getOrder: vi.fn(), verifyTx: vi.fn(), getSettings: vi.fn(), saveSettings: vi.fn(),
  copy: vi.fn(), profile: vi.fn(), showSuccess: vi.fn(), showError: vi.fn(),
}))
vi.mock('@/api/payment', () => ({ paymentAPI: { getOrder: mocks.getOrder, verifyNativeUsdtTx: mocks.verifyTx } }))
vi.mock('@/api/admin/payment', () => ({ adminPaymentAPI: { getNativeUsdtSettings: mocks.getSettings, updateNativeUsdtSettings: mocks.saveSettings } }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ refreshUser: mocks.profile, user: { balance: 248.5 } }) }))
vi.mock('@/stores', () => ({ useAppStore: () => ({ showSuccess: mocks.showSuccess, showError: mocks.showError }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess: mocks.showSuccess, showError: mocks.showError }) }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard: mocks.copy }) }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
vi.mock('qrcode', async (importOriginal) => {
  const actual = await importOriginal<typeof import('qrcode')>()
  return { default: { create: actual.default.create, toDataURL: vi.fn(), toCanvas: vi.fn() } }
})

import NativeUsdtCheckout from '../NativeUsdtCheckout.vue'
import NativeUsdtSettingsPanel from '@/components/admin/settings/NativeUsdtSettingsPanel.vue'

const address = '0x1234567890abcdef1234567890abcdef12345678'
const contract = '0x1111111111111111111111111111111111111111'
const solanaAddress = '7YttLkHDoNj9wyDur5c3rhthAauz7MFR8DX7mG5LgTFt'
const solanaMint = 'Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB'
const exact = '10.000100000000000001'
const fixture = (status: PaymentOrder['status'] = 'PENDING', id = 42): PaymentOrder => ({
  id, user_id: 7, amount: 105, pay_amount: 70, fee_rate: 0, currency: 'CNY', payment_type: 'native_usdt',
  out_trade_no: 'test-native-order-' + id, status, order_type: 'balance', created_at: '2026-12-27T00:00:00Z',
  expires_at: '2099-01-02T00:00:00Z', refund_amount: 0,
  native_usdt: {
    intent_id: 33, network: 'binance', network_display_name: 'BNB Smart Chain', chain_identity: 'evm:56',
    asset: 'USDT', asset_contract: contract, asset_decimals: 18,
    receive_address: address, currency: 'CNY', base_amount: '70.00', payable_usdt: exact,
    payable_raw_units: '10000100000000000001', credit_amount: '105.00000000', required_confirmations: 3,
    quote_source: 'test', quote_expires_at: '2026-12-27T00:05:00Z', payment_deadline: '2099-01-02T00:00:00Z', config_version: 4,
  },
})

function decodeAddress(payload: string) {
  const qr = QRCode.create(payload)
  const quietZone = 4
  const scale = 5
  const width = (qr.modules.size + quietZone * 2) * scale
  const pixels = new Uint8ClampedArray(width * width * 4).fill(255)
  for (let y = 0; y < qr.modules.size; y++) {
    for (let x = 0; x < qr.modules.size; x++) {
      if (!qr.modules.get(y, x)) continue
      for (let dy = 0; dy < scale; dy++) {
        for (let dx = 0; dx < scale; dx++) {
          const offset = ((y + quietZone) * scale + dy) * width * 4 + ((x + quietZone) * scale + dx) * 4
          pixels.fill(0, offset, offset + 3)
        }
      }
    }
  }
  return jsQR(pixels, width, width)?.data
}

function settingsFixture(): NativeUsdtAdminSettings {
  const network = fixture().native_usdt!
  return {
    enabled: true, balance_multiplier: 1.5, fee_rate: 0, min_amount: 1, max_amount: 0, daily_limit: 0,
    grace_minutes: 5, step: '0.0001', max_tail_steps: 20, cooldown_minutes: 10,
    quote_url_configured: true, quote_ttl_seconds: 120, networks_version: 7,
    networks: [{ key: network.network, display_name: network.network_display_name, family: 'evm', chain_identity: network.chain_identity,
      asset_contract: network.asset_contract, asset_decimals: 18, status: 'available', adapter_support: true, configured: true,
      enabled: true, address_ok: true, receive_address: address, min_confirmations: 3, rpc_url_configured: true }],
  }
}

describe('GC320 native USDT cashier', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    mocks.getOrder.mockResolvedValue({ data: fixture() })
    mocks.profile.mockResolvedValue({ balance: 248.5 })
    mocks.getSettings.mockResolvedValue({ data: settingsFixture() })
    mocks.saveSettings.mockResolvedValue({ data: { ...settingsFixture(), networks_version: 8 } })
    vi.mocked(QRCode.toDataURL).mockResolvedValue('data:image/png;base64,dGVzdA==' as never)
  })
  afterEach(() => vi.useRealTimers())

  it('V01 patches only edited settings and omits redacted endpoint fields', async () => {
    const wrapper = mount(NativeUsdtSettingsPanel)
    await flushPromises()
    const network = settingsFixture().networks[0]
    const panel = wrapper.get('[data-network="binance"]')
    expect(panel.get('h5').text()).toBe(network.display_name)
    expect(panel.text()).not.toContain(network.chain_identity)
    expect(panel.text()).not.toContain(network.asset_contract)
    expect(panel.get('input[type="text"]').element.value).toBe(address)
    await wrapper.get('[data-testid="native-usdt-confirmations-binance"]').setValue(5)
    await wrapper.get('[data-testid="native-usdt-save-settings"]').trigger('click')
    await flushPromises()
    expect(mocks.saveSettings).toHaveBeenCalledWith({ expected_version: 7, networks: { binance: { min_confirmations: 5 } } })
    expect(wrapper.get('[data-testid="native-usdt-settings"]').text()).toContain('admin.settings.payment.nativeUsdt.configured')
    wrapper.unmount()
  })

  it('V01 sets and clears masked endpoints through the declared settings fields', async () => {
    const wrapper = mount(NativeUsdtSettingsPanel)
    await flushPromises()
    const inputs = wrapper.findAll('input[type="password"]')
    expect(inputs.map(input => input.element.value)).toEqual(['', ''])
    await inputs[0].setValue('https://quote.example.test/fixture')
    await inputs[1].setValue('https://rpc.example.test/fixture')
    await wrapper.get('[data-testid="native-usdt-save-settings"]').trigger('click')
    await flushPromises()
    expect(mocks.saveSettings).toHaveBeenLastCalledWith({ expected_version: 7, quote_url: 'https://quote.example.test/fixture', networks: { binance: { rpc_url: 'https://rpc.example.test/fixture' } } })
    expect(wrapper.findAll('input[type="password"]').map(input => input.element.value)).toEqual(['', ''])
    const clearRPC = wrapper.get('[data-network="binance"]').findAll('input[type="checkbox"]').at(-1)!
    await clearRPC.setValue(true)
    await wrapper.get('[data-testid="native-usdt-save-settings"]').trigger('click')
    await flushPromises()
    expect(mocks.saveSettings).toHaveBeenLastCalledWith({ expected_version: 8, networks: { binance: { clear_rpc_url: true } } })
    wrapper.unmount()
  })

  it('V01 explains automatic quotes and fixed payment precision without exposing the old step field', async () => {
    const wrapper = mount(NativeUsdtSettingsPanel)
    await flushPromises()
    expect(wrapper.text()).toContain('admin.settings.payment.nativeUsdt.amountPolicyHint')
    expect(wrapper.text()).toContain('admin.settings.payment.nativeUsdt.quoteSource')
    expect(wrapper.text()).toContain('admin.settings.payment.nativeUsdt.quotePolicyHint')
    expect(wrapper.find('input[inputmode="decimal"]').exists()).toBe(false)

    const candidates = wrapper.get('input[aria-describedby="native-usdt-amount-policy"]')
    const save = wrapper.get('[data-testid="native-usdt-save-settings"]')
    for (const invalid of [0, 1.5, 101]) {
      await candidates.setValue(invalid)
      await save.trigger('click')
    }
    expect(mocks.saveSettings).not.toHaveBeenCalled()

    await candidates.setValue(100)
    await save.trigger('click')
    await flushPromises()
    expect(mocks.saveSettings).toHaveBeenCalledWith({ expected_version: 7, max_tail_steps: 100, networks: {} })
    wrapper.unmount()
  })

  it('V01 points out a network validation error and reloads after a version conflict', async () => {
    const wrapper = mount(NativeUsdtSettingsPanel)
    await flushPromises()
    const save = wrapper.get('[data-testid="native-usdt-save-settings"]')
    await wrapper.get('[data-network="binance"] input[type="text"]').setValue('invalid-address')
    mocks.saveSettings.mockRejectedValueOnce({ reason: 'INVALID_USDT_ADDRESS', metadata: { network: 'binance' } })
    await save.trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-network="binance"] [role="alert"]').text()).toContain('INVALID_USDT_ADDRESS')
    mocks.saveSettings.mockRejectedValueOnce({ reason: 'NATIVE_USDT_VERSION_CONFLICT' })
    await save.trigger('click')
    await flushPromises()
    expect(save.attributes('disabled')).toBeDefined()
    await wrapper.findAll('button').find(button => button.text() === 'common.refresh')!.trigger('click')
    await flushPromises()
    expect(mocks.getSettings).toHaveBeenCalledTimes(2)
    expect(wrapper.get('[data-network="binance"] input[type="text"]').element.value).toBe(address)
    wrapper.unmount()
  })

  it.each([
    { network: 'binance', name: 'BSC', chain: 'evm:56', assetAddress: contract, receiveAddress: address, payable: exact, rawUnits: '10000100000000000001', decimals: 18 },
    { network: 'binance', name: 'BSC', chain: 'evm:56', assetAddress: contract, receiveAddress: address, payable: '10.20', rawUnits: '10200000000000000000', decimals: 18 },
    { network: 'solana', name: 'Solana', chain: 'solana:mainnet-beta', assetAddress: solanaMint, receiveAddress: solanaAddress, payable: '10.000001', rawUnits: '10000001', decimals: 6 },
  ])('V03 shows only the $name network name and preserves the $payable USDT amount and receiving address', async ({ network, name, chain, assetAddress, receiveAddress, payable, rawUnits, decimals }) => {
    const order = fixture()
    Object.assign(order.native_usdt!, {
      network, network_display_name: name, chain_identity: chain, asset_contract: assetAddress, receive_address: receiveAddress,
      asset_decimals: decimals, payable_usdt: payable, payable_raw_units: rawUnits,
    })
    mocks.getOrder.mockResolvedValue({ data: order })
    const wrapper = mount(NativeUsdtCheckout, { props: { orderId: 42 } })
    try {
      await flushPromises()
      expect(wrapper.get('[data-testid="native-usdt-payable"]').text()).toBe(payable + ' USDT')
      await wrapper.get('[data-testid="native-usdt-copy-amount"]').trigger('click')
      expect(mocks.copy).toHaveBeenLastCalledWith(payable)
      expect(wrapper.findAll('dd').map(item => item.text())).toContain(receiveAddress)
      const copyAddress = wrapper.findAll('button').find(button => button.text() === 'payment.nativeUsdt.copyAddress')
      expect(copyAddress).toBeDefined()
      await copyAddress!.trigger('click')
      expect(mocks.copy).toHaveBeenLastCalledWith(receiveAddress)
      expect(wrapper.get('[data-testid="native-usdt-qr"]').attributes('src')).toBe('data:image/png;base64,dGVzdA==')
      const payload = vi.mocked(QRCode.toDataURL).mock.calls[0]?.[0]
      expect(payload).toBe(receiveAddress)
      expect(decodeAddress(payload as string)).toBe(receiveAddress)
      const text = wrapper.text()
      expect.soft(text).not.toContain(assetAddress)
      expect.soft(wrapper.findAll('dt').map(item => item.text())).not.toContain('payment.nativeUsdt.asset')
      expect.soft(text).not.toContain(chain)
      expect(wrapper.findAll('dd').map(item => item.text())).toContain(name)
    } finally {
      wrapper.unmount()
    }
  })

  it.each(['EXPIRED', 'CANCELLED', 'COMPLETED'] as const)('V04 hides actionable payment instructions for a %s order', async status => {
    mocks.getOrder.mockResolvedValue({ data: fixture(status) })
    const wrapper = mount(NativeUsdtCheckout, { props: { orderId: 42 } })
    await flushPromises()
    expect(wrapper.find('[data-testid="native-usdt-copy-amount"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="native-usdt-qr"]').exists()).toBe(false)
    expect(mocks.profile).toHaveBeenCalledTimes(status === 'COMPLETED' ? 1 : 0)
    wrapper.unmount()
  })

  it('V04 ignores a pending response for a previous order', async () => {
    let finish: (value: { data: PaymentOrder }) => void = () => {}
    mocks.getOrder.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    mocks.getOrder.mockResolvedValueOnce({ data: fixture('EXPIRED', 43) })
    const wrapper = mount(NativeUsdtCheckout, { props: { orderId: 42 } })
    await wrapper.setProps({ orderId: 43 })
    await flushPromises()
    finish({ data: fixture() })
    await flushPromises()
    expect(wrapper.text()).toContain('payment.nativeUsdt.expired')
    expect(wrapper.find('[data-testid="native-usdt-qr"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('V04 hides a cached QR during failed reads and after the deadline', async () => {
    vi.useFakeTimers()
    const pending = fixture()
    pending.native_usdt!.payment_deadline = new Date(Date.now() + 5000).toISOString()
    mocks.getOrder.mockResolvedValueOnce({ data: pending }).mockRejectedValueOnce({ status: 503 })
      .mockResolvedValue({ data: pending })
    const wrapper = mount(NativeUsdtCheckout, { props: { orderId: 42 } })
    await flushPromises()
    expect(wrapper.get('[data-testid="native-usdt-qr"]').exists()).toBe(true)
    await vi.advanceTimersByTimeAsync(3500)
    expect(wrapper.find('[data-testid="native-usdt-qr"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('payment.nativeUsdt.staleRead')
    await vi.advanceTimersByTimeAsync(7000)
    expect(wrapper.find('[data-testid="native-usdt-qr"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('payment.nativeUsdt.deadlinePassed')
    wrapper.unmount()
  })
})
