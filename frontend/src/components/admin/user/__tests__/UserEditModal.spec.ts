import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import UserEditModal from '../UserEditModal.vue'

const { update, settleUserCredit, updateUserAttributeValues, showSuccess, showError } = vi.hoisted(() => ({
  update: vi.fn(),
  settleUserCredit: vi.fn(),
  updateUserAttributeValues: vi.fn(),
  showSuccess: vi.fn(),
  showError: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    users: { update, settleUserCredit },
    userAttributes: { updateUserAttributeValues }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess, showError })
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({ copyToClipboard: vi.fn() })
}))

// useStepUp pulls in the API client, which needs the real i18n instance.
vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({
    t: (key: string, params?: Record<string, unknown>) =>
      params ? `${key}:${JSON.stringify(params)}` : key
  })
}))

const mountModal = (userOverrides: Record<string, unknown> | number = {}) => {
  const overrides = typeof userOverrides === 'number' ? { concurrency: userOverrides } : userOverrides
  return mount(UserEditModal, {
    props: {
      show: true,
      user: {
        id: 7,
        email: 'user@example.test',
        username: 'user',
        notes: '',
        role: 'user',
        concurrency: 1,
        rpm_limit: 0,
        balance: 10,
        credit_enabled: false,
        credit_limit: 0,
        ...overrides
      } as never
    },
    global: {
      stubs: {
        BaseDialog: {
          props: ['show', 'title'],
          template: '<div v-if="show"><slot /><slot name="footer" /></div>'
        },
        Select: true,
        Icon: true,
        UserAttributeForm: true,
        TotpStepUpDialog: true
      }
    }
  })
}

describe('UserEditModal concurrency', () => {
  beforeEach(() => {
    update.mockReset()
    settleUserCredit.mockReset()
    updateUserAttributeValues.mockReset()
    showSuccess.mockReset()
    showError.mockReset()
    update.mockResolvedValue({})
  })

  // Regression coverage for issue #5977: the gateway treats concurrency <= 0 as
  // unlimited (AcquireUserSlot) and both the batch limits endpoint and the bulk
  // edit modal accept 0, so this dialog must not be the only place that rejects
  // it — doing so blocked every other edit on such a user.
  it('saves an unlimited (0) concurrency instead of blocking the whole form', async () => {
    const wrapper = mountModal(0)

    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(showError).not.toHaveBeenCalled()
    expect(update).toHaveBeenCalledWith(7, expect.objectContaining({ concurrency: 0 }))
    expect(wrapper.emitted('success')).toBeTruthy()
  })

  it('still rejects a negative concurrency', async () => {
    const wrapper = mountModal(3)

    await wrapper.get('[data-test="concurrency-input"]').setValue('-1')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith('admin.users.concurrencyNonNegative')
    expect(update).not.toHaveBeenCalled()
  })
})

describe('UserEditModal credit', () => {
  beforeEach(() => {
    update.mockReset()
    settleUserCredit.mockReset()
    updateUserAttributeValues.mockReset()
    showSuccess.mockReset()
    showError.mockReset()
    update.mockResolvedValue({})
  })

  it('backfills credit_enabled and credit_limit when opened', () => {
    const wrapper = mountModal({ credit_enabled: true, credit_limit: 50.5 })

    expect(wrapper.get('[data-test="credit-enabled-toggle"]').attributes('aria-checked')).toBe('true')
    expect((wrapper.get('[data-test="credit-limit-input"]').element as HTMLInputElement).value).toBe('50.5')
  })

  it('submits credit fields with the update payload', async () => {
    const wrapper = mountModal()

    await wrapper.get('[data-test="credit-enabled-toggle"]').trigger('click')
    await wrapper.get('[data-test="credit-limit-input"]').setValue('100')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(showError).not.toHaveBeenCalled()
    expect(update).toHaveBeenCalledWith(
      7,
      expect.objectContaining({ credit_enabled: true, credit_limit: 100 })
    )
  })

  it('rejects a negative credit limit', async () => {
    const wrapper = mountModal()

    await wrapper.get('[data-test="credit-limit-input"]').setValue('-1')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith('admin.users.credit.limitNonNegative')
    expect(update).not.toHaveBeenCalled()
  })

  it('rejects an empty credit limit', async () => {
    const wrapper = mountModal()

    await wrapper.get('[data-test="credit-limit-input"]').setValue('')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith('admin.users.credit.limitInvalid')
    expect(update).not.toHaveBeenCalled()
  })

  it('disables settlement and shows the no-debt hint when balance is not negative', () => {
    const wrapper = mountModal({ balance: 0 })

    expect(wrapper.get('[data-test="settle-credit"]').attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-test="settle-no-debt"]').text()).toBe('admin.users.credit.noDebt')
  })

  it('settles credit after confirmation and disables the button afterwards', async () => {
    settleUserCredit.mockResolvedValue({ id: 7, balance: 0, credit_enabled: true, credit_limit: 100 })
    const wrapper = mountModal({ balance: -20, credit_enabled: true, credit_limit: 100 })

    const settleButton = wrapper.get('[data-test="settle-credit"]')
    expect(settleButton.attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-test="settle-no-debt"]').exists()).toBe(false)

    await settleButton.trigger('click')
    expect(settleUserCredit).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.users.credit.settleConfirmMessage')

    const confirmButton = wrapper
      .findAll('button')
      .find((button) => button.text() === 'admin.users.credit.settleConfirmAction')
    expect(confirmButton).toBeTruthy()
    await confirmButton!.trigger('click')
    await flushPromises()

    expect(settleUserCredit).toHaveBeenCalledWith(7)
    expect(showSuccess).toHaveBeenCalledWith('admin.users.credit.settleSuccess')
    expect(wrapper.emitted('success')).toBeTruthy()
    expect(wrapper.get('[data-test="settle-credit"]').attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-test="settle-no-debt"]').text()).toBe('admin.users.credit.noDebt')
  })

  it('shows the backend error and keeps the button enabled when settlement fails', async () => {
    settleUserCredit.mockRejectedValue(new Error('当前无欠款'))
    const wrapper = mountModal({ balance: -20 })

    await wrapper.get('[data-test="settle-credit"]').trigger('click')
    const confirmButton = wrapper
      .findAll('button')
      .find((button) => button.text() === 'admin.users.credit.settleConfirmAction')
    await confirmButton!.trigger('click')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith('当前无欠款')
    expect(showSuccess).not.toHaveBeenCalled()
    expect(wrapper.emitted('success')).toBeFalsy()
    expect(wrapper.get('[data-test="settle-credit"]').attributes('disabled')).toBeUndefined()
  })
})
