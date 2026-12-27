import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import PaymentView from '../PaymentView.vue'
import { PAYMENT_RECOVERY_STORAGE_KEY } from '@/components/payment/paymentFlow'
import { formatPaymentAmount } from '@/components/payment/currency'
import AmountInput from '@/components/payment/AmountInput.vue'
import SubscriptionPlanCard from '@/components/payment/SubscriptionPlanCard.vue'
import PaymentMethodSelector from '@/components/payment/PaymentMethodSelector.vue'
import NativeUsdtCheckout from '@/components/payment/NativeUsdtCheckout.vue'
import en from '@/i18n/locales/en'
import zh from '@/i18n/locales/zh'
import type { CheckoutInfoResponse, MethodLimit, SubscriptionPlan } from '@/types/payment'

const routeState = vi.hoisted(() => ({
  path: '/purchase',
  query: {} as Record<string, unknown>,
}))

const routerReplace = vi.hoisted(() => vi.fn())
const routerPush = vi.hoisted(() => vi.fn())
const routerResolve = vi.hoisted(() => vi.fn(() => ({ href: '/payment/stripe?mock=1' })))
const createOrder = vi.hoisted(() => vi.fn())
const refreshUser = vi.hoisted(() => vi.fn())
const fetchActiveSubscriptions = vi.hoisted(() => vi.fn().mockResolvedValue(undefined))
const showError = vi.hoisted(() => vi.fn())
const showInfo = vi.hoisted(() => vi.fn())
const showWarning = vi.hoisted(() => vi.fn())
const getCheckoutInfo = vi.hoisted(() => vi.fn())
const getEpusdtRate = vi.hoisted(() => vi.fn())
const bridgeInvoke = vi.hoisted(() => vi.fn())
const translate = vi.hoisted(() => vi.fn((key: string) => key))
// Public settings live in a reactive holder so tests can flip feature flags after mount
// and exercise the watchers that react to them.
const appStoreState = vi.hoisted(() => ({
  setPublicSettings: (_value: Record<string, unknown> | undefined) => {},
}))

vi.mock('vue-router', async () => {
  const actual = await vi.importActual<typeof import('vue-router')>('vue-router')
  return {
    ...actual,
    useRoute: () => routeState,
    useRouter: () => ({
      replace: routerReplace,
      push: routerPush,
      resolve: routerResolve,
    }),
  }
})

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: translate,
    }),
  }
})

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    user: {
      username: 'demo-user',
      balance: 0,
    },
    refreshUser,
  }),
}))

vi.mock('@/stores/payment', () => ({
  usePaymentStore: () => ({
    createOrder,
  }),
}))

vi.mock('@/stores/subscriptions', () => ({
  useSubscriptionStore: () => ({
    activeSubscriptions: [],
    fetchActiveSubscriptions,
  }),
}))

vi.mock('@/stores', async () => {
  const { reactive } = await import('vue')
  const state = reactive({ cachedPublicSettings: undefined as Record<string, unknown> | undefined })
  appStoreState.setPublicSettings = (value) => {
    state.cachedPublicSettings = value
  }
  return {
    useAppStore: () => ({
      showError,
      showInfo,
      showWarning,
      get cachedPublicSettings() {
        return state.cachedPublicSettings
      },
    }),
  }
})

vi.mock('@/api/payment', () => ({
  paymentAPI: {
    getCheckoutInfo,
    getEpusdtRate,
  },
}))

vi.mock('@/utils/device', () => ({
  isMobileDevice: () => true,
}))

function checkoutInfoFixture(overrides: Partial<CheckoutInfoResponse> = {}) {
  const wxpayMethod: MethodLimit = {
    daily_limit: 0,
    daily_used: 0,
    daily_remaining: 0,
    single_min: 0,
    single_max: 0,
    fee_rate: 0,
    available: true,
  }
  const data: CheckoutInfoResponse = {
    methods: {
      wxpay: wxpayMethod,
    },
    global_min: 0,
    global_max: 0,
    plans: [],
    balance_disabled: false,
    balance_recharge_multiplier: 1,
    subscription_usd_to_cny_rate: 0,
    recharge_fee_rate: 0,
    help_text: '',
    help_image_url: '',
    stripe_publishable_key: '',
  }

  return {
    data: { ...data, ...overrides },
  }
}

function checkoutInfoWithPlansFixture(options: {
  checkout?: Partial<CheckoutInfoResponse>
  method?: Partial<MethodLimit>
  plan?: Partial<SubscriptionPlan>
} = {}) {
  const base = checkoutInfoFixture(options.checkout).data
  const plan: SubscriptionPlan = {
    id: 7,
    group_id: 3,
    name: 'Starter',
    description: '',
    price: 128,
    original_price: 0,
    validity_days: 30,
    validity_unit: 'day',
    rate_multiplier: 1,
    daily_limit_usd: null,
    weekly_limit_usd: null,
    monthly_limit_usd: null,
    features: [],
    group_platform: 'openai',
    sort_order: 1,
    for_sale: true,
    group_name: 'OpenAI',
    ...options.plan,
  }

  return {
    data: {
      ...base,
      methods: {
        ...base.methods,
        wxpay: {
          ...base.methods.wxpay,
          ...options.method,
        },
      },
      plans: [plan],
    },
  }
}

function jsapiOrderFixture(resumeToken: string) {
  return {
    order_id: 123,
    amount: 88,
    pay_amount: 88,
    fee_rate: 0,
    expires_at: '2099-01-01T00:10:00.000Z',
    payment_type: 'wxpay',
    out_trade_no: 'sub2_jsapi_123',
    result_type: 'jsapi_ready' as const,
    resume_token: resumeToken,
    jsapi: {
      appId: 'wx123',
      timeStamp: '1712345678',
      nonceStr: 'nonce',
      package: 'prepay_id=wx123',
      signType: 'RSA',
      paySign: 'signed',
    },
  }
}

function oauthOrderFixture() {
  return {
    order_id: 456,
    amount: 128,
    pay_amount: 128,
    fee_rate: 0,
    expires_at: '2099-01-01T00:10:00.000Z',
    payment_type: 'wxpay',
    result_type: 'oauth_required' as const,
    oauth: {
      authorize_url: '/api/v1/auth/oauth/wechat/payment/start?payment_type=wxpay&redirect=%2Fpurchase%3Ffrom%3Dwechat',
      appid: 'wx123',
      scope: 'snsapi_base',
      redirect_url: '/auth/wechat/payment/callback',
    },
  }
}

async function mountSubscriptionConfirm(options: Parameters<typeof checkoutInfoWithPlansFixture>[0] = {}) {
  vi.useRealTimers()
  routeState.path = '/purchase'
  routeState.query = {
    tab: 'subscription',
    group: '3',
  }
  routerReplace.mockReset().mockResolvedValue(undefined)
  routerPush.mockReset().mockResolvedValue(undefined)
  routerResolve.mockClear()
  createOrder.mockReset()
  refreshUser.mockReset()
  fetchActiveSubscriptions.mockReset().mockResolvedValue(undefined)
  showError.mockReset()
  showInfo.mockReset()
  showWarning.mockReset()
  getCheckoutInfo.mockReset().mockResolvedValue(checkoutInfoWithPlansFixture(options))
  bridgeInvoke.mockReset()
  window.localStorage.clear()
  ;(window as Window & { WeixinJSBridge?: { invoke: typeof bridgeInvoke } }).WeixinJSBridge = undefined

  const wrapper = shallowMount(PaymentView, {
    global: {
      stubs: {
        AppLayout: {
          template: '<div><slot /></div>',
        },
        Teleport: true,
        Transition: false,
      },
    },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

async function mountSubscriptionPlanList(planCount: number) {
  vi.useRealTimers()
  routeState.path = '/purchase'
  routeState.query = { tab: 'subscription' }
  routerReplace.mockReset().mockResolvedValue(undefined)
  routerPush.mockReset().mockResolvedValue(undefined)
  routerResolve.mockClear()
  createOrder.mockReset()
  refreshUser.mockReset()
  fetchActiveSubscriptions.mockReset().mockResolvedValue(undefined)
  showError.mockReset()
  showInfo.mockReset()
  showWarning.mockReset()
  const basePlan = checkoutInfoWithPlansFixture().data.plans[0]
  const plans = Array.from({ length: planCount }, (_, index) => ({
    ...basePlan,
    id: index + 1,
    name: `Plan ${index + 1}`,
  }))
  getCheckoutInfo.mockReset().mockResolvedValue(checkoutInfoFixture({ plans }))
  bridgeInvoke.mockReset()
  window.localStorage.clear()
  ;(window as Window & { WeixinJSBridge?: { invoke: typeof bridgeInvoke } }).WeixinJSBridge = undefined

  const wrapper = shallowMount(PaymentView, {
    global: {
      stubs: {
        AppLayout: {
          template: '<div><slot /></div>',
        },
        Teleport: true,
        Transition: false,
      },
    },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

describe('PaymentView help text', () => {
  beforeEach(() => {
    vi.useRealTimers()
    routeState.path = '/purchase'
    routeState.query = {}
    createOrder.mockReset()
    window.localStorage.clear()
  })

  async function mountHelp(help_text: string, help_image_url = '') {
    getCheckoutInfo.mockReset().mockResolvedValue(checkoutInfoFixture({ help_text, help_image_url }))
    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    return wrapper
  }

  it('renders headings, emphasis, links, and lists in payment help without starting checkout', async () => {
    const wrapper = await mountHelp('## Recharge help\n\n**Read first**\n\n- [Contact support](https://example.com/help)')
    const help = wrapper.get('.markdown-body')
    expect(help.get('h2').text()).toBe('Recharge help')
    expect(help.get('strong').text()).toBe('Read first')
    expect(help.get('li a').attributes('href')).toBe('https://example.com/help')
    expect(createOrder).not.toHaveBeenCalled()
  })

  it('removes scripts, event handlers, and unsafe URLs from rendered help', async () => {
    const wrapper = await mountHelp([
      '<script>alert(1)</script>',
      '<img src="https://example.com/help.png" onerror="alert(1)">',
      '[Unsafe](javascript:alert%281%29)',
      '[Support](https://example.com/help)',
    ].join('\n\n'))
    const help = wrapper.get('.markdown-body')
    expect(help.find('script').exists()).toBe(false)
    expect(help.get('img').attributes('onerror')).toBeUndefined()
    expect(help.findAll('a').map(link => link.attributes('href'))).toEqual([undefined, 'https://example.com/help'])
  })

  it('keeps plain-text soft line breaks and the separate help image preview', async () => {
    const wrapper = await mountHelp('First line\nSecond line', 'https://example.com/help.png')
    const help = wrapper.get('.markdown-body')
    expect(help.get('p').text()).toBe('First line\nSecond line')
    expect(help.find('br').exists()).toBe(false)
    await wrapper.get('img').trigger('click')
    expect(wrapper.findAll('img')).toHaveLength(2)
    expect(wrapper.findAll('img')[1].attributes('src')).toBe('https://example.com/help.png')
  })

  it('keeps image-only help without an empty Markdown container', async () => {
    const wrapper = await mountHelp('', 'https://example.com/help.png')
    expect(wrapper.find('.markdown-body').exists()).toBe(false)
    expect(wrapper.get('img').attributes('src')).toBe('https://example.com/help.png')
  })
})

describe('PaymentView subscription plan grid', () => {
  it.each([3, 4, 6])('keeps %i plans on the existing mobile/tablet/desktop grid', async (planCount) => {
    const wrapper = await mountSubscriptionPlanList(planCount)
    const cards = wrapper.findAllComponents(SubscriptionPlanCard)

    expect(cards).toHaveLength(planCount)
    expect([...(cards[0].element.parentElement?.classList ?? [])]).toEqual(expect.arrayContaining([
      'grid',
      'grid-cols-1',
      'sm:grid-cols-2',
      'lg:grid-cols-3',
    ]))
  })
})

describe('PaymentView recharge rate preview', () => {
  it('uses the selected payment method currency in both locale templates', async () => {
    translate.mockClear()
    routeState.path = '/purchase'
    routeState.query = {}
    getCheckoutInfo.mockReset().mockResolvedValue(checkoutInfoFixture({
      balance_recharge_multiplier: 0.5,
      methods: {
        stripe: {
          ...checkoutInfoFixture().data.methods.wxpay,
          currency: 'USD',
        },
      },
    }))

    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 10)
    await flushPromises()

    expect(translate).toHaveBeenCalledWith('payment.rechargeRatePreview', {
      currency: 'USD',
      usd: '0.50',
    })
    expect(en.payment.rechargeRatePreview).toBe('Current rate: 1 {currency} = {usd} USD')
    expect(zh.payment.rechargeRatePreview).toBe('当前倍率：1 {currency} = {usd} USD')
  })
})

describe('PaymentView subscription confirmation amounts', () => {
  it('shows converted CNY pay amount using the subscription rate, not the balance multiplier', async () => {
    const wrapper = await mountSubscriptionConfirm({
      checkout: {
        balance_recharge_multiplier: 0.14,
        subscription_usd_to_cny_rate: 7.15,
      },
      method: {
        currency: 'CNY',
      },
      plan: {
        price: 9.99,
        original_price: 12.99,
      },
    })

    const text = wrapper.text()
    const convertedPrice = formatPaymentAmount(71.43, 'CNY')
    const convertedOriginalPrice = formatPaymentAmount(92.88, 'CNY')

    expect(text).toContain(convertedPrice)
    expect(text).toContain(convertedOriginalPrice)
    expect(text).not.toContain(formatPaymentAmount(9.99, 'CNY'))
    // 换算必须使用订阅汇率（×7.15），而不是余额倍率（÷0.14 = 71.36）
    expect(text).not.toContain(formatPaymentAmount(71.36, 'CNY'))
    expect(wrapper.findAll('button').some(button => button.text().includes(convertedPrice))).toBe(true)
  })

  it('keeps plan price when the subscription rate is not configured or payment currency is not CNY', async () => {
    // opt-in 回归锁：即使余额倍率已配置，未配置订阅汇率时 CNY 订阅仍按 price 直付
    const cnyWrapper = await mountSubscriptionConfirm({
      checkout: {
        balance_recharge_multiplier: 0.14,
        subscription_usd_to_cny_rate: 0,
      },
      method: {
        currency: 'CNY',
      },
      plan: {
        price: 7.99,
      },
    })

    expect(cnyWrapper.text()).toContain(formatPaymentAmount(7.99, 'CNY'))
    expect(cnyWrapper.text()).not.toContain(formatPaymentAmount(57.07, 'CNY'))
    expect(cnyWrapper.text()).not.toContain(formatPaymentAmount(57.13, 'CNY'))

    const usdWrapper = await mountSubscriptionConfirm({
      checkout: {
        subscription_usd_to_cny_rate: 7.15,
      },
      method: {
        currency: 'USD',
      },
      plan: {
        price: 7.99,
        original_price: 9.99,
      },
    })

    expect(usdWrapper.text()).toContain(formatPaymentAmount(7.99, 'USD'))
    expect(usdWrapper.text()).toContain(formatPaymentAmount(9.99, 'USD'))
  })

  it('adds fee rate after CNY rate conversion to match backend pay_amount', async () => {
    const wrapper = await mountSubscriptionConfirm({
      checkout: {
        subscription_usd_to_cny_rate: 7.15,
        recharge_fee_rate: 2.5,
      },
      method: {
        currency: 'CNY',
      },
      plan: {
        price: 9.99,
      },
    })

    const text = wrapper.text()
    const convertedPrice = formatPaymentAmount(71.43, 'CNY')
    const fee = formatPaymentAmount(1.79, 'CNY')
    const total = formatPaymentAmount(73.22, 'CNY')

    expect(text).toContain(convertedPrice)
    expect(text).toContain(fee)
    expect(text).toContain(total)
    expect(wrapper.findAll('button').some(button => button.text().includes(total))).toBe(true)
  })
})

describe('PaymentView payment recovery', () => {
  beforeEach(() => {
    vi.useRealTimers()
    routeState.path = '/purchase'
    routeState.query = {}
    routerReplace.mockReset().mockResolvedValue(undefined)
    routerPush.mockReset().mockResolvedValue(undefined)
    routerResolve.mockClear()
    createOrder.mockReset()
    refreshUser.mockReset()
    fetchActiveSubscriptions.mockReset().mockResolvedValue(undefined)
    showError.mockReset()
    showInfo.mockReset()
    showWarning.mockReset()
    bridgeInvoke.mockReset()
    window.localStorage.clear()
    ;(window as Window & { WeixinJSBridge?: { invoke: typeof bridgeInvoke } }).WeixinJSBridge = undefined
  })

  it('restores a custom EasyPay method as the selected payment method', async () => {
    getCheckoutInfo.mockResolvedValue(checkoutInfoFixture({
      methods: {
        wxpay: checkoutInfoFixture().data.methods.wxpay,
        ldc: {
          daily_limit: 0,
          daily_used: 0,
          daily_remaining: 0,
          single_min: 0,
          single_max: 0,
          fee_rate: 0,
          available: true,
          display_name: 'LDC Pay',
        },
      },
    }))
    window.localStorage.setItem(PAYMENT_RECOVERY_STORAGE_KEY, JSON.stringify({
      orderId: 888,
      amount: 66,
      qrCode: 'ldc-qr',
      expiresAt: '2099-01-01T00:10:00.000Z',
      paymentType: 'ldc',
      payUrl: 'https://pay.example.com/ldc',
      outTradeNo: 'sub2_ldc_888',
      clientSecret: '',
      intentId: '',
      currency: '',
      countryCode: '',
      paymentEnv: '',
      payAmount: 66,
      orderType: 'balance',
      paymentMode: 'popup',
      resumeToken: '',
      createdAt: Date.now(),
    }))

    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          AppLayout: {
            template: '<div><slot /></div>',
          },
          PaymentStatusPanel: {
            template: '<button data-test="payment-done" @click="$emit(\'done\')" />',
          },
          PaymentMethodSelector: {
            props: ['selected'],
            template: '<div data-test="method-selector">{{ selected }}</div>',
          },
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    await flushPromises()
    await wrapper.find('[data-test="payment-done"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-test="method-selector"]').text()).toBe('ldc')
  })
})

describe('PaymentView WeChat JSAPI flow', () => {
  beforeEach(() => {
    routeState.path = '/purchase'
    routeState.query = {
      wechat_resume: '1',
      wechat_resume_token: 'resume-token-123',
    }
    routerReplace.mockReset().mockResolvedValue(undefined)
    routerPush.mockReset().mockResolvedValue(undefined)
    routerResolve.mockClear()
    createOrder.mockReset()
    refreshUser.mockReset()
    fetchActiveSubscriptions.mockReset().mockResolvedValue(undefined)
    showError.mockReset()
    showInfo.mockReset()
    showWarning.mockReset()
    getCheckoutInfo.mockReset().mockResolvedValue(checkoutInfoFixture())
    bridgeInvoke.mockReset()
    window.localStorage.clear()
    ;(window as Window & { WeixinJSBridge?: { invoke: typeof bridgeInvoke } }).WeixinJSBridge = {
      invoke: bridgeInvoke,
    }
  })

  it('resets payment state and redirects to /payment/result after JSAPI reports success', async () => {
    createOrder.mockResolvedValue(jsapiOrderFixture('resume-token-123'))
    bridgeInvoke.mockImplementation((_action, _payload, callback) => {
      callback({ err_msg: 'get_brand_wcpay_request:ok' })
    })

    shallowMount(PaymentView, {
      global: {
        stubs: {
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    await flushPromises()

    expect(routerReplace).toHaveBeenCalledWith({ path: '/purchase', query: {} })
    expect(routerPush).toHaveBeenCalledWith({
      path: '/payment/result',
      query: {
        order_id: '123',
        out_trade_no: 'sub2_jsapi_123',
        resume_token: 'resume-token-123',
      },
    })
    expect(window.localStorage.getItem(PAYMENT_RECOVERY_STORAGE_KEY)).toBeNull()
  })

  it('resets payment state when JSAPI reports cancellation', async () => {
    createOrder.mockResolvedValue(jsapiOrderFixture('resume-token-cancel'))
    bridgeInvoke.mockImplementation((_action, _payload, callback) => {
      callback({ err_msg: 'get_brand_wcpay_request:cancel' })
    })

    shallowMount(PaymentView, {
      global: {
        stubs: {
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    await flushPromises()

    expect(showInfo).toHaveBeenCalledWith('payment.qr.cancelled')
    expect(routerPush).not.toHaveBeenCalled()
    expect(window.localStorage.getItem(PAYMENT_RECOVERY_STORAGE_KEY)).toBeNull()
  })

  it('clears stale recovery state when JSAPI never becomes available', async () => {
    vi.useFakeTimers()
    createOrder.mockResolvedValue(jsapiOrderFixture('resume-token-missing-bridge'))
    ;(window as Window & { WeixinJSBridge?: { invoke: typeof bridgeInvoke } }).WeixinJSBridge = undefined

    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          Teleport: true,
          Transition: false,
        },
      },
    })

    await flushPromises()
    await vi.advanceTimersByTimeAsync(4000)
    await flushPromises()
    await flushPromises()

    expect(showError).toHaveBeenCalledWith(
      'payment.errors.wechatJsapiUnavailable payment.errors.wechatOpenInWeChatHint',
    )
    expect(routerPush).not.toHaveBeenCalled()
    expect(window.localStorage.getItem(PAYMENT_RECOVERY_STORAGE_KEY)).toBeNull()
    expect(wrapper.html()).not.toContain('payment-status-panel-stub')
  })

  it('clears a stale recovery snapshot before handling wechat resume callback params', async () => {
    createOrder.mockRejectedValueOnce(new Error('resume failed'))
    window.localStorage.setItem(PAYMENT_RECOVERY_STORAGE_KEY, JSON.stringify({
      orderId: 999,
      amount: 66,
      qrCode: 'stale-qr',
      expiresAt: '2099-01-01T00:10:00.000Z',
      paymentType: 'alipay',
      payUrl: 'https://pay.example.com/stale',
      outTradeNo: 'stale-out-trade-no',
      clientSecret: '',
      intentId: '',
      currency: '',
      countryCode: '',
      paymentEnv: '',
      payAmount: 66,
      orderType: 'balance',
      paymentMode: 'popup',
      resumeToken: '',
      createdAt: Date.UTC(2099, 0, 1, 0, 0, 0),
    }))

    shallowMount(PaymentView, {
      global: {
        stubs: {
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    await flushPromises()

    expect(createOrder).toHaveBeenCalledWith(expect.objectContaining({
      wechat_resume_token: 'resume-token-123',
    }))
    expect(window.localStorage.getItem(PAYMENT_RECOVERY_STORAGE_KEY)).toBeNull()
  })

  it('keeps subscription resume context for token-only WeChat callbacks', async () => {
    routeState.query = {
      wechat_resume: '1',
      wechat_resume_token: 'resume-subscription-7',
      payment_type: 'wxpay_direct',
      order_type: 'subscription',
      plan_id: '7',
    }
    getCheckoutInfo.mockResolvedValue(checkoutInfoWithPlansFixture())
    createOrder.mockResolvedValue(oauthOrderFixture())

    const originalLocation = window.location
    const locationState = {
      href: 'http://localhost/purchase',
      origin: 'http://localhost',
    }
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: locationState,
    })

    shallowMount(PaymentView, {
      global: {
        stubs: {
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    await flushPromises()

    expect(routerReplace).toHaveBeenCalledWith({ path: '/purchase', query: {} })
    expect(createOrder).toHaveBeenCalledWith(expect.objectContaining({
      payment_type: 'wxpay',
      order_type: 'subscription',
      plan_id: 7,
      wechat_resume_token: 'resume-subscription-7',
    }))
    expect(locationState.href).toContain('/api/v1/auth/oauth/wechat/payment/start?')
    expect(new URL(locationState.href, 'http://localhost').searchParams.get('redirect')).toBe(
      '/purchase?from=wechat&payment_type=wxpay&order_type=subscription&plan_id=7',
    )

    Object.defineProperty(window, 'location', {
      configurable: true,
      value: originalLocation,
    })
  })

  it('falls back to QR flow when mobile WeChat payment is unavailable', async () => {
    routeState.query = {
      wechat_resume: '1',
      wechat_resume_token: 'resume-token-h5',
      payment_type: 'wxpay_direct',
    }
    createOrder
      .mockRejectedValueOnce({ reason: 'WECHAT_H5_NOT_AUTHORIZED' })
      .mockResolvedValueOnce({
        order_id: 778,
        amount: 88,
        pay_amount: 88,
        fee_rate: 0,
        expires_at: '2099-01-01T00:10:00.000Z',
        payment_type: 'wxpay',
        qr_code: 'weixin://wxpay/bizpayurl?pr=fallback-native',
        out_trade_no: 'sub2_qr_778',
      })

    shallowMount(PaymentView, {
      global: {
        stubs: {
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()
    await flushPromises()

    expect(createOrder).toHaveBeenNthCalledWith(1, expect.objectContaining({
      payment_type: 'wxpay',
      is_mobile: true,
      wechat_resume_token: 'resume-token-h5',
    }))
    expect(createOrder).toHaveBeenNthCalledWith(2, expect.objectContaining({
      payment_type: 'wxpay',
      is_mobile: false,
      payment_source: 'hosted_redirect',
    }))
    expect(showWarning).toHaveBeenCalledWith('payment.errors.mobilePaymentFallbackToQr')
    expect(showError).not.toHaveBeenCalled()
    expect(window.localStorage.getItem(PAYMENT_RECOVERY_STORAGE_KEY)).toContain('weixin://wxpay/bizpayurl?pr=fallback-native')
  })
})

describe('PaymentView subscription feature flag', () => {
  afterEach(() => {
    appStoreState.setPublicSettings(undefined)
  })

  function tabLabels(wrapper: Awaited<ReturnType<typeof mountSubscriptionPlanList>>) {
    return wrapper
      .findAll('button')
      .map((button) => button.text())
      .filter((text) => text === 'payment.tabTopUp' || text === 'payment.tabSubscribe')
  }

  it('keeps the top-up / subscribe switcher when subscription_enabled is absent (opt-out default)', async () => {
    const wrapper = await mountSubscriptionPlanList(2)

    expect(tabLabels(wrapper)).toEqual(['payment.tabTopUp', 'payment.tabSubscribe'])
    expect(wrapper.findAllComponents(SubscriptionPlanCard)).toHaveLength(2)
  })

  it('drops the subscribe tab, hides the switcher and ignores ?tab=subscription when subscriptions are disabled', async () => {
    appStoreState.setPublicSettings({ subscription_enabled: false })
    const wrapper = await mountSubscriptionPlanList(2)

    expect(tabLabels(wrapper)).toEqual([])
    expect(wrapper.findAllComponents(SubscriptionPlanCard)).toHaveLength(0)
    expect(wrapper.text()).toContain('payment.rechargeAccount')
  })

  it('shows an unavailable notice instead of a doomed top-up form when balance recharge is disabled too', async () => {
    appStoreState.setPublicSettings({ subscription_enabled: false })
    const wrapper = await mountSubscriptionConfirm({ checkout: { balance_disabled: true } })

    expect(tabLabels(wrapper)).toEqual([])
    expect(wrapper.findAllComponents(SubscriptionPlanCard)).toHaveLength(0)
    expect(wrapper.text()).not.toContain('payment.confirmSubscription')
    expect(wrapper.text()).not.toContain('payment.rechargeAccount')
    expect(wrapper.text()).toContain('payment.billingUnavailable')
    wrapper.unmount()
  })

  it('falls back from the subscribe tab to top-up when the flag flips off after mount', async () => {
    const wrapper = await mountSubscriptionPlanList(2)
    expect(wrapper.findAllComponents(SubscriptionPlanCard)).toHaveLength(2)

    appStoreState.setPublicSettings({ subscription_enabled: false })
    await flushPromises()

    expect(tabLabels(wrapper)).toEqual([])
    expect(wrapper.findAllComponents(SubscriptionPlanCard)).toHaveLength(0)
    expect(wrapper.text()).toContain('payment.rechargeAccount')
    wrapper.unmount()
  })

  it('enters the subscribe tab when a subscription-only site turns subscriptions back on', async () => {
    appStoreState.setPublicSettings({ subscription_enabled: false })
    const wrapper = await mountSubscriptionConfirm({ checkout: { balance_disabled: true } })
    expect(wrapper.text()).toContain('payment.billingUnavailable')

    appStoreState.setPublicSettings({ subscription_enabled: true })
    await flushPromises()

    expect(wrapper.text()).not.toContain('payment.billingUnavailable')
    expect(wrapper.text()).not.toContain('payment.rechargeAccount')
    expect(wrapper.findAllComponents(SubscriptionPlanCard).length).toBeGreaterThan(0)
    wrapper.unmount()
  })
})

describe('PaymentView unified EPUSDT checkout', () => {
  const mounted: ReturnType<typeof shallowMount>[] = []
  const originalLocation = window.location

  beforeEach(() => {
    vi.useRealTimers()
    routeState.path = '/purchase'
    routeState.query = {}
    appStoreState.setPublicSettings({ payment_enabled: true, subscription_enabled: true })
    routerReplace.mockReset().mockResolvedValue(undefined)
    routerPush.mockReset().mockResolvedValue(undefined)
    createOrder.mockReset().mockResolvedValue({
      order_id: 321,
      amount: 20,
      pay_amount: 20,
      fee_rate: 0,
      expires_at: '2099-01-01T00:10:00.000Z',
      payment_type: 'epusdt',
      payment_mode: 'redirect',
      pay_url: 'https://gateway.example.test/pay/321',
      out_trade_no: 'sub2_epusdt_321',
    })
    showError.mockReset()
    getEpusdtRate.mockReset()
    fetchActiveSubscriptions.mockReset().mockResolvedValue(undefined)
    window.localStorage.clear()
    Object.defineProperty(window, 'location', { configurable: true, value: { origin: 'http://localhost', href: 'http://localhost/purchase' } })
    vi.spyOn(window, 'open').mockReturnValue({ closed: false } as Window)
  })

  afterEach(() => {
    mounted.splice(0).forEach(wrapper => wrapper.unmount())
    Object.defineProperty(window, 'location', { configurable: true, value: originalLocation })
    appStoreState.setPublicSettings(undefined)
    window.localStorage.clear()
    vi.mocked(window.open).mockRestore()
  })

  async function mountEpusdt(networks: string[], includeWxpay = true) {
    const fixture = checkoutInfoWithPlansFixture()
    fixture.data.methods = {
      ...(includeWxpay ? fixture.data.methods : {}),
      epusdt: { ...fixture.data.methods.wxpay, currency: 'USD', networks },
    }
    getCheckoutInfo.mockReset().mockResolvedValue({ data: { ...fixture.data, epusdt_enabled: true } })
    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          Teleport: true,
          Transition: false,
        },
      },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 20)
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'epusdt')
    await flushPromises()
    return wrapper
  }

  function paymentButton(wrapper: ReturnType<typeof shallowMount>) {
    const button = wrapper.findAll('button').find(item => item.text().includes('payment.createOrder'))
    expect(button).toBeDefined()
    return button!
  }

  it('renders the CNY total and estimates 67 CNY as 10 USDT at the backend rate', async () => {
    const fixture = checkoutInfoWithPlansFixture()
    getEpusdtRate.mockReset().mockResolvedValue({ data: {
      currency: 'CNY',
      asset: 'USDT',
      usdt_per_unit: 1 / 6.7,
      source: 'binance-p2p',
      fetched_at: '2099-01-01T00:00:00.000Z',
      expires_at: '2099-01-01T00:05:00.000Z',
      trade_type: 'BUY',
    } })
    getCheckoutInfo.mockReset().mockResolvedValue({ data: {
      ...fixture.data,
      methods: { epusdt: { ...fixture.data.methods.wxpay, currency: 'CNY', networks: ['tron'] } },
      epusdt_enabled: true,
      epusdt_fee_rate: 0,
      epusdt_balance_multiplier: 1,
    } })

    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 67)
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'epusdt')
    await flushPromises()

    expect(getEpusdtRate).toHaveBeenCalledTimes(1)
    expect(wrapper.getComponent(AmountInput).props('currency')).toBe('CNY')
    expect(wrapper.text()).toContain('10.00 USDT')
    expect(wrapper.text()).toContain('payment.epusdtEstimatedHint')
    expect(translate).toHaveBeenCalledWith('payment.epusdtRateSourceBinanceP2P')
    expect(translate).toHaveBeenCalledWith('payment.epusdtRateSource', { source: 'payment.epusdtRateSourceBinanceP2P' })
  })

  it('estimates USDT from the fee-inclusive CNY total', async () => {
    const fixture = checkoutInfoWithPlansFixture()
    getEpusdtRate.mockResolvedValue({ data: {
      currency: 'CNY',
      asset: 'USDT',
      usdt_per_unit: 1 / 6.7,
      source: 'binance-p2p',
      fetched_at: '2099-01-01T00:00:00.000Z',
      expires_at: '2099-01-01T00:05:00.000Z',
      trade_type: 'BUY',
    } })
    getCheckoutInfo.mockResolvedValue({ data: {
      ...fixture.data,
      methods: { epusdt: { ...fixture.data.methods.wxpay, currency: 'CNY', networks: ['tron'] } },
      epusdt_enabled: true,
      epusdt_fee_rate: 2,
    } })

    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 67)
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'epusdt')
    await flushPromises()

    expect(wrapper.text()).toContain(formatPaymentAmount(68.34, 'CNY'))
    expect(wrapper.text()).toContain('10.20 USDT')
  })

  it('disables only CNY EPUSDT when its rate request fails', async () => {
    const fixture = checkoutInfoWithPlansFixture()
    getEpusdtRate.mockRejectedValue(new Error('rate unavailable'))
    getCheckoutInfo.mockResolvedValue({ data: {
      ...fixture.data,
      methods: {
        wxpay: fixture.data.methods.wxpay,
        epusdt: { ...fixture.data.methods.wxpay, currency: 'CNY', networks: ['tron'] },
      },
      epusdt_enabled: true,
    } })

    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 67)
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'epusdt')
    await flushPromises()

    expect(paymentButton(wrapper).element.disabled).toBe(true)
    expect(wrapper.find('[data-testid="epusdt-rate-status"]').text()).toContain('payment.epusdtRateError')
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'wxpay')
    await flushPromises()
    expect(paymentButton(wrapper).element.disabled).toBe(false)
  })

  it('rejects an already expired CNY quote before checkout', async () => {
    const fixture = checkoutInfoWithPlansFixture()
    getEpusdtRate.mockResolvedValue({ data: {
      currency: 'CNY',
      asset: 'USDT',
      usdt_per_unit: 1 / 6.7,
      source: 'binance-p2p',
      fetched_at: '2020-01-01T00:00:00.000Z',
      expires_at: '2020-01-01T00:05:00.000Z',
      trade_type: 'BUY',
    } })
    getCheckoutInfo.mockResolvedValue({ data: {
      ...fixture.data,
      methods: { epusdt: { ...fixture.data.methods.wxpay, currency: 'CNY', networks: ['tron'] } },
      epusdt_enabled: true,
    } })

    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 67)
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'epusdt')
    await flushPromises()

    expect(paymentButton(wrapper).element.disabled).toBe(true)
    expect(wrapper.find('[data-testid="epusdt-rate-status"]').text()).toContain('payment.epusdtRateError')
  })

  it('rechecks quote expiry when a suspended tab submits before its timer runs', async () => {
    const now = Date.now()
    const fixture = checkoutInfoWithPlansFixture()
    getEpusdtRate.mockResolvedValueOnce({ data: {
      currency: 'CNY', asset: 'USDT', usdt_per_unit: 1 / 6.7,
      source: 'binance-p2p', trade_type: 'BUY',
      fetched_at: new Date(now).toISOString(),
      expires_at: new Date(now + 60_000).toISOString(),
    } }).mockRejectedValue(new Error('refresh unavailable'))
    getCheckoutInfo.mockResolvedValue({ data: {
      ...fixture.data,
      methods: { epusdt: { ...fixture.data.methods.wxpay, currency: 'CNY', networks: ['tron'] } },
      epusdt_enabled: true,
    } })
    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 67)
    await flushPromises()
    expect(paymentButton(wrapper).element.disabled).toBe(false)
    const clock = vi.spyOn(Date, 'now').mockReturnValue(now + 60_001)
    try {
      await paymentButton(wrapper).trigger('click')
      await flushPromises()
      expect(createOrder).not.toHaveBeenCalled()
      expect(getEpusdtRate).toHaveBeenCalledTimes(2)
      expect(paymentButton(wrapper).element.disabled).toBe(true)
    } finally {
      clock.mockRestore()
    }
  })

  it('uses independent USD pricing without global bonuses or discounts', async () => {
    const fixture = checkoutInfoWithPlansFixture()
    getCheckoutInfo.mockReset().mockResolvedValue({ data: {
      ...fixture.data,
      methods: { epusdt: { ...fixture.data.methods.wxpay, currency: 'USD', networks: ['tron'] } },
      epusdt_enabled: true, epusdt_balance_multiplier: 1.5, epusdt_fee_rate: 2,
      epusdt_help_text: 'Contact support for network review.',
      balance_recharge_multiplier: 0.14, recharge_fee_rate: 9,
      recharge_bonus_tiers: [{ min_amount: 10, bonus_percent: 50 }], recharge_bonus_mode: 'discount', recharge_bonus_notice: 'CNY campaign only',
    } })
    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 20)
    await flushPromises()
    const input = wrapper.getComponent(AmountInput)
    expect(input.props('multiplier')).toBe(1.5)
    expect(input.props('bonusTiers')).toEqual([])
    expect(wrapper.find('[data-testid="recharge-discount-row"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="recharge-bonus-notice"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="recharge-credited-row"]').text()).toContain('$30.00')
    expect(paymentButton(wrapper).text()).toContain(formatPaymentAmount(20.4, 'USD'))
    expect(wrapper.text()).toContain('Contact support for network review.')
  })

  it.each([false, undefined])('hides USDT unless the independent switch is enabled (%s)', async (enabled) => {
    const fixture = checkoutInfoFixture()
    getCheckoutInfo.mockReset().mockResolvedValue({ data: {
      ...fixture.data,
      epusdt_enabled: enabled,
      methods: { epusdt: { ...fixture.data.methods.wxpay, currency: 'USD', networks: ['tron'] } },
    } })
    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    mounted.push(wrapper)
    await flushPromises()
    expect(wrapper.find('[data-testid="epusdt-network-select"]').exists()).toBe(false)
    expect(wrapper.findComponent(AmountInput).exists()).toBe(false)
    expect(createOrder).not.toHaveBeenCalled()
  })

  it('shows one USDT entry and leaves network selection to the gateway', async () => {
    const wrapper = await mountEpusdt(['tron', 'bsc'])
    expect(wrapper.find('[data-testid="epusdt-network-select"]').exists()).toBe(false)
    expect(paymentButton(wrapper).element.disabled).toBe(false)
    expect(wrapper.text()).toContain('payment.epusdtNetworkHint')
  })

  it('creates a unified USDT checkout without a requested network', async () => {
    const wrapper = await mountEpusdt(['tron', 'bsc'])
    expect(paymentButton(wrapper).element.disabled).toBe(false)
    await paymentButton(wrapper).trigger('click')
    await flushPromises()
    expect(createOrder).toHaveBeenCalledTimes(1)
    expect(createOrder).toHaveBeenCalledWith(expect.objectContaining({
      amount: 20,
      payment_type: 'epusdt',
      order_type: 'balance',
    }))
  })

  it('does not require Sub2API to duplicate the gateway network list', async () => {
    const wrapper = await mountEpusdt([])
    expect(paymentButton(wrapper).element.disabled).toBe(false)
    await paymentButton(wrapper).trigger('click')
    await flushPromises()
    expect(createOrder).toHaveBeenCalledTimes(1)
    expect(createOrder.mock.calls[0][0]).not.toHaveProperty('requested_network')
  })

  it('switches away from USDT when opening a subscription', async () => {
    const wrapper = await mountEpusdt(['tron', 'bsc'])
    const tab = wrapper.findAll('button').find(item => item.text() === 'payment.tabSubscribe')!
    await tab.trigger('click')
    wrapper.getComponent(SubscriptionPlanCard).vm.$emit('select', checkoutInfoWithPlansFixture().data.plans[0])
    await flushPromises()
    const selector = wrapper.getComponent(PaymentMethodSelector)
    expect(selector.props('methods').some((method: { type: string }) => method.type === 'epusdt')).toBe(false)
    expect(selector.props('selected')).toBe('wxpay')
    await paymentButton(wrapper).trigger('click')
    await flushPromises()
    expect(createOrder).toHaveBeenCalledWith(expect.objectContaining({ payment_type: 'wxpay', order_type: 'subscription' }))
    expect(createOrder.mock.calls[0][0]).not.toHaveProperty('requested_network')
  })

  it('cannot submit a subscription when USDT is the only payment method', async () => {
    const wrapper = await mountEpusdt(['tron'], false)
    const tab = wrapper.findAll('button').find(item => item.text() === 'payment.tabSubscribe')!
    await tab.trigger('click')
    wrapper.getComponent(SubscriptionPlanCard).vm.$emit('select', checkoutInfoWithPlansFixture().data.plans[0])
    await flushPromises()
    expect(paymentButton(wrapper).element.disabled).toBe(true)
    await paymentButton(wrapper).trigger('click')
    expect(createOrder).not.toHaveBeenCalled()
  })
})

describe('PaymentView external card purchase', () => {
  beforeEach(() => {
    routeState.path = '/purchase'
    routeState.query = {}
    createOrder.mockReset()
    routerPush.mockReset().mockResolvedValue(undefined)
    window.localStorage.clear()
  })

  afterEach(() => {
    appStoreState.setPublicSettings(undefined)
  })

  it('shows only the external shop when internal payments are disabled', async () => {
    appStoreState.setPublicSettings({
      payment_enabled: false,
      external_card_purchase_enabled: true,
      external_card_purchase_url: 'https://catfk.com/shop/GloryCode',
    })
    getCheckoutInfo.mockReset().mockResolvedValue(checkoutInfoFixture())

    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()

    expect(getCheckoutInfo).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="external-card-shop-frame"]').attributes('src')).toBe('https://catfk.com/shop/GloryCode')
    expect(wrapper.get('[data-testid="external-card-shop-new-window"]').attributes('target')).toBe('_blank')
    expect(wrapper.get('[data-testid="external-card-shop-frame"]').attributes('referrerpolicy')).toBe('no-referrer')
    expect(wrapper.get('[data-testid="external-card-shop-new-window"]').attributes('referrerpolicy')).toBe('no-referrer')
    await wrapper.get('[data-testid="external-card-shop-redeem"]').trigger('click')
    expect(routerPush).toHaveBeenCalledWith('/redeem')
    expect(wrapper.text()).toContain('payment.externalCardPurchase.redeemHint')
    expect(createOrder).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('uses the configured external shop name, description, and new-window display mode', async () => {
    appStoreState.setPublicSettings({
      payment_enabled: false,
      external_card_purchase_enabled: true,
      external_card_purchase_url: 'https://catfk.com/shop/GloryCode',
      external_card_purchase_name: '余额码商城',
      external_card_purchase_description: '购买余额码后回本站兑换。',
      external_card_purchase_display_mode: 'new_window',
    })

    const wrapper = shallowMount(PaymentView, {
      global: {
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          Teleport: true,
          Transition: false,
        },
      },
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="external-card-shop-frame"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="external-card-shop-new-window"]').attributes('href')).toBe('https://catfk.com/shop/GloryCode')
    expect(wrapper.text()).toContain('余额码商城')
    expect(wrapper.text()).toContain('购买余额码后回本站兑换。')
    wrapper.unmount()
  })

  it('does not let a stale internal recovery snapshot hide the external shop', async () => {
    appStoreState.setPublicSettings({ payment_enabled: false, external_card_purchase_enabled: true, external_card_purchase_url: 'https://shop.example.test/cards' })
    window.localStorage.setItem(PAYMENT_RECOVERY_STORAGE_KEY, JSON.stringify({
      orderId: 997, amount: 20, qrCode: '', expiresAt: '2099-01-01T00:10:00.000Z',
      paymentType: 'epusdt', payUrl: 'https://gateway.example.test/pay/997', outTradeNo: 'sub2_epusdt_997',
      clientSecret: '', intentId: '', currency: 'USD', countryCode: '', paymentEnv: '',
      payAmount: 20, orderType: 'balance', paymentMode: 'redirect', resumeToken: '', createdAt: Date.now(),
    }))
    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="external-card-shop"]').exists()).toBe(true)
    expect(wrapper.find('payment-status-panel-stub').exists()).toBe(false)
    expect(createOrder).not.toHaveBeenCalled()
    wrapper.unmount()
    window.localStorage.clear()
  })

  it('keeps a new-window fallback even when the configured mode is embed', async () => {
    appStoreState.setPublicSettings({
      payment_enabled: false,
      external_card_purchase_enabled: true,
      external_card_purchase_url: 'https://shop.example.test/cards',
      external_card_purchase_display_mode: 'embed',
    })
    const wrapper = shallowMount(PaymentView, {
      global: { stubs: { AppLayout: { template: '<div><slot /></div>' }, Teleport: true, Transition: false } },
    })
    await flushPromises()
    expect(wrapper.get('[data-testid="external-card-shop-frame"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="external-card-shop-new-window"]').attributes('href')).toBe('https://shop.example.test/cards')
    await wrapper.get('[data-testid="external-card-shop-frame"]').trigger('error')
    expect(wrapper.get('[data-testid="external-card-shop-new-window"]').exists()).toBe(true)
    wrapper.unmount()
  })
})

describe('V02 native USDT payment entry', () => {
  const network = (key: string, displayName: string, chainIdentity: string, assetAddress: string) => ({
    key, display_name: displayName, chain_identity: chainIdentity, family: key === 'tron' ? 'tron' : 'evm',
    asset_contract: assetAddress, asset_decimals: 6, min_confirmations: 3, step: '0.0001',
  })
  const networks = [
    network('binance', 'BSC', 'evm:56', '0x2222222222222222222222222222222222222222'),
    network('tron', 'TRON', 'tron:mainnet', 'TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t'),
  ]
  const mounted: Array<ReturnType<typeof shallowMount>> = []

  beforeEach(() => {
    window.localStorage.clear()
    window.sessionStorage.clear()
    routeState.query = {}
    routerPush.mockReset()
    createOrder.mockReset()
    getCheckoutInfo.mockReset()
    getEpusdtRate.mockReset()
    fetchActiveSubscriptions.mockReset().mockResolvedValue(undefined)
    appStoreState.setPublicSettings(undefined)
  })
  afterEach(() => {
    mounted.splice(0).forEach(wrapper => wrapper.unmount())
    vi.restoreAllMocks()
    window.localStorage.clear()
    window.sessionStorage.clear()
  })

  function setCheckout(networks: NonNullable<CheckoutInfoResponse['native_usdt_networks']>) {
    const { data } = checkoutInfoWithPlansFixture()
    const method = { ...data.methods.wxpay, currency: 'CNY' }
    getCheckoutInfo.mockResolvedValue({ data: {
      ...data, methods: { ...data.methods, alipay: { ...method }, epusdt: { ...method }, native_usdt: { ...method, display_name: 'USDT' } },
      epusdt_enabled: true, native_usdt_enabled: true, native_usdt_networks: networks, native_usdt_balance_multiplier: 1.5,
    } })
  }

  async function mountCheckout() {
    const wrapper = shallowMount(PaymentView, { global: { stubs: { AppLayout: { template: '<main><slot /></main>' }, Teleport: true } } })
    mounted.push(wrapper)
    await flushPromises()
    return wrapper
  }

  it('shows only one USDT method, preserves fiat methods and requires choosing an available network', async () => {
    setCheckout(networks)
    const wrapper = await mountCheckout()
    const selector = wrapper.getComponent(PaymentMethodSelector)
    expect(selector.props('methods').map(method => method.type)).toEqual(['wxpay', 'alipay', 'native_usdt'])
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 70)
    selector.vm.$emit('select', 'native_usdt')
    await flushPromises()
    expect(wrapper.getComponent(AmountInput).props('multiplier')).toBe(1.5)
    const options = wrapper.findAll('#native-usdt-network option')
    expect(options.map(option => option.element.value)).toEqual(['', 'binance', 'tron'])
    expect.soft(options.slice(1).map(option => option.text())).toEqual(['BSC', 'TRON'])
    const button = () => wrapper.findAll('button').find(item => item.text().includes('payment.createOrder'))!
    expect(button().attributes('disabled')).toBeDefined()
    await wrapper.get('#native-usdt-network').setValue('tron')
    expect(button().attributes('disabled')).toBeUndefined()
    const text = wrapper.text()
    for (const network of networks) {
      expect.soft(text).not.toContain(network.chain_identity)
      expect.soft(text).not.toContain(network.asset_contract)
    }
    createOrder.mockResolvedValue({ order_id: 42, payment_type: 'native_usdt', native_usdt: { payable_usdt: '10.0001' } })
    const open = vi.spyOn(window, 'open')
    await button().trigger('click')
    await flushPromises()
    expect(createOrder).toHaveBeenCalledTimes(1)
    expect(createOrder).toHaveBeenCalledWith({ amount: 70, order_type: 'balance', payment_type: 'native_usdt', network: 'tron', idempotency_key: expect.any(String) })
    expect(open).not.toHaveBeenCalled()
    expect(getEpusdtRate).not.toHaveBeenCalled()
    expect(wrapper.getComponent(NativeUsdtCheckout).props('orderId')).toBe(42)
    const restored = await mountCheckout()
    expect(restored.getComponent(NativeUsdtCheckout).props('orderId')).toBe(42)
  })

  it('leaves a disabled remembered network unselected and reuses an idempotency key after timeout', async () => {
    window.localStorage.setItem('glorycode.native-usdt.network.current', 'tron')
    setCheckout([networks[0]])
    const wrapper = await mountCheckout()
    wrapper.getComponent(AmountInput).vm.$emit('update:modelValue', 70)
    wrapper.getComponent(PaymentMethodSelector).vm.$emit('select', 'native_usdt')
    await flushPromises()
    const button = () => wrapper.findAll('button').find(item => item.text().includes('payment.createOrder'))!
    expect(button().attributes('disabled')).toBeDefined()
    await wrapper.get('#native-usdt-network').setValue('binance')
    createOrder.mockRejectedValueOnce({ status: 0, code: 'ECONNABORTED' })
    createOrder.mockResolvedValueOnce({ order_id: 43, payment_type: 'native_usdt', native_usdt: { payable_usdt: '10.0002' } })
    await button().trigger('click')
    await flushPromises()
    expect(wrapper.find('native-usdt-checkout-stub').exists()).toBe(false)
    const resumed = await mountCheckout()
    expect(resumed.get('#native-usdt-network').element.value).toBe('binance')
    expect(resumed.getComponent(AmountInput).props('modelValue')).toBe(70)
    await resumed.findAll('button').find(item => item.text().includes('payment.createOrder'))!.trigger('click')
    await flushPromises()
    expect(createOrder).toHaveBeenCalledTimes(2)
    expect(createOrder.mock.calls[1][0]).toEqual(createOrder.mock.calls[0][0])
    expect(resumed.getComponent(NativeUsdtCheckout).props('orderId')).toBe(43)
  })
})
