import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import PlazaFilterBar from '../PlazaFilterBar.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key }),
}))

function mountBar(platforms: string[]) {
  return mount(PlazaFilterBar, {
    props: {
      platforms,
      groups: platforms.map((platform, index) => ({
        id: index + 1,
        name: `${platform}-group`,
        platform,
        rate: 1,
      })),
      rates: [1],
      platform: 'all',
      groupId: 'all',
      rate: 'all',
      search: '',
    },
  })
}

describe('PlazaFilterBar platform chips', () => {
  it('renders the Qwen display name instead of the raw platform id', () => {
    const wrapper = mountBar(['qwen'])
    const labels = wrapper.findAll('button').map((button) => button.text())
    expect(labels).toContain('Qwen')
    expect(labels).not.toContain('qwen')
  })

  it('keeps the existing raw id for other platforms', () => {
    const wrapper = mountBar(['anthropic'])
    const labels = wrapper.findAll('button').map((button) => button.text())
    expect(labels).toContain('anthropic')
    expect(labels).not.toContain('Anthropic')
  })
})
