import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import ModelPlazaContent from '../ModelPlazaContent.vue'
import PlazaFilterBar from '../PlazaFilterBar.vue'
import { i18n } from '@/i18n'
import type { ModelPlazaResponse } from '@/api/modelPlaza'

i18n.global.locale.value = 'zh'

const response = {
  description: '',
  groups: [
    {
      id: 1,
      name: 'Qwen 真上游',
      description: '',
      platform: 'qwen',
      subscription_type: 'standard',
      rate_multiplier: 1,
      peak_rate_enabled: false,
      peak_start: '',
      peak_end: '',
      peak_rate_multiplier: 1,
      is_exclusive: false,
      image_rate_independent: false,
      image_rate_multiplier: 1,
      video_rate_independent: false,
      video_rate_multiplier: 1,
      models: [],
    },
    {
      id: 2,
      name: 'Anthropic 组',
      description: '',
      platform: 'anthropic',
      subscription_type: 'standard',
      rate_multiplier: 1,
      peak_rate_enabled: false,
      peak_start: '',
      peak_end: '',
      peak_rate_multiplier: 1,
      is_exclusive: false,
      image_rate_independent: false,
      image_rate_multiplier: 1,
      video_rate_independent: false,
      video_rate_multiplier: 1,
      models: [],
    },
  ],
} as unknown as ModelPlazaResponse

function mountContent() {
  return mount(ModelPlazaContent, {
    props: { response, loading: false, embedded: true },
    global: {
      plugins: [i18n, createPinia()],
      stubs: {
        Icon: true,
        PlazaGroupSection: {
          props: ['group'],
          template: '<div class="group-stub" :data-platform="group.platform">{{ group.name }}</div>',
        },
      },
    },
  })
}

describe('ModelPlazaContent platform filter with two platforms', () => {
  it('shows both groups before filtering and keeps raw ids for non-Qwen platforms', () => {
    const wrapper = mountContent()
    const groups = wrapper.findAll('.group-stub')
    expect(groups.map((g) => g.attributes('data-platform')).sort()).toEqual(['anthropic', 'qwen'])

    const labels = wrapper.findAll('button').map((button) => button.text())
    expect(labels).toContain('Qwen')
    expect(labels).toContain('anthropic')
    expect(labels).not.toContain('qwen')
  })

  it('keeps only the Qwen group after clicking the Qwen chip and emits the raw id', async () => {
    const wrapper = mountContent()
    const qwenChip = wrapper.findAll('button').find((button) => button.text().includes('Qwen'))
    expect(qwenChip).toBeTruthy()

    await qwenChip!.trigger('click')

    const groups = wrapper.findAll('.group-stub')
    expect(groups).toHaveLength(1)
    expect(groups[0].attributes('data-platform')).toBe('qwen')
    expect(wrapper.findComponent(PlazaFilterBar).props('platform')).toBe('qwen')
  })
})
