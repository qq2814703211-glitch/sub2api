import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import Select from '@/components/common/Select.vue'
import MonitorFiltersBar from '../MonitorFiltersBar.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key }),
}))

describe('MonitorFiltersBar provider filter', () => {
  it('offers qwen alongside the existing providers', () => {
    const wrapper = mount(MonitorFiltersBar, {
      props: { loading: false, search: '', provider: '', enabled: '' },
    })
    const providerSelect = wrapper
      .findAllComponents(Select)
      .find((select) => (select.props('options') as Array<{ value: string }>).some((option) => option.value === 'qwen'))!
    expect(providerSelect).toBeTruthy()
    const values = (providerSelect.props('options') as Array<{ value: string }>).map((option) => option.value)
    expect(values).toContain('qwen')
    expect(values).toContain('anthropic')
    expect(values[0]).toBe('')
  })
})
