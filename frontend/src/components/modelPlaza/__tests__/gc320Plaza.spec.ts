import { beforeAll, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import ModelPlazaContent from '../ModelPlazaContent.vue'
import PlazaModelPricingTable from '../PlazaModelPricingTable.vue'
import type { PlazaModel } from '@/api/modelPlaza'
import { i18n, loadLocaleMessages } from '@/i18n'

beforeAll(async () => {
  await loadLocaleMessages('zh')
  await loadLocaleMessages('en')
  i18n.global.locale.value = 'zh'
})

const paragraphs = [
  '充值比例：1 RMB = 1 USD 余额',
  '海外模型：按官方美元价计费。标注 0.07x 表示按官方价格的 0.07 倍扣减余额；叠加 1 RMB = 1 USD 充值比例后，实际折合官方原价约 0.01x（约官方 1%）。',
  '国内模型：基准价与官方人民币价数值一致，仅计价单位显示为 USD（因充值比例为 1 RMB = 1 USD）。例如 DeepSeek 官 Key 标注 0.3x，实际即为直接充值官方 API 的 3 折（而非 0.4 折）。'
]

it.each([false, true])('MA01 renders exact pricing copy before custom Markdown once (embedded=%s)', embedded => {
  const wrapper = mount(ModelPlazaContent, {
    props: {
      embedded, loading: false,
      response: { description: `**${paragraphs[1]}**\n\n**保留自定义说明**`, groups: [] }
    },
    global: { plugins: [i18n, createPinia()] }
  })
  const text = wrapper.text()
  for (const paragraph of paragraphs) expect(text.split(paragraph)).toHaveLength(2)
  expect(wrapper.findAll('p').map(p => p.text())).toEqual(expect.arrayContaining(paragraphs))
  expect(text.indexOf(paragraphs[2])).toBeLessThan(text.indexOf('保留自定义说明'))
  expect(wrapper.get('.plaza-description strong').text()).toBe('保留自定义说明')
})
it.each([['per_second', '/ 秒'], ['per_image', '/ 张'], ['per_request', '/ 次']] as const)(
  'MA02 %s sale keeps its unit and labels missing reference without substituting a price', (mode, unit) => {
    const model: PlazaModel = {
      name: 'media', platform: 'openai', official_pricing: null,
      pricing: {
        billing_mode: mode, unit_price: 0.5, intervals: [], input_price: null, output_price: null,
        image_input_price: null, image_output_price: null, cache_write_price: null, cache_read_price: null,
        per_request_price: null
      }
    }
    const wrapper = mount(PlazaModelPricingTable, {
      props: { models: [model], rateMultiplier: 1 }, global: { plugins: [i18n, createPinia()] }
    })
    const cells = wrapper.findAll('tbody td')
    expect(cells[1].text()).toContain('0.50 ' + unit)
    expect(cells.slice(2, 5).map(cell => cell.text())).toEqual(['-', '-', '-'])
    expect(cells[2].attributes('aria-label')).toBe('暂无目录参考价')
  }
)

it('MA02 shows explicit zero and an equal price in both columns', () => {
  const prices = { input_price: 0, output_price: 2e-6, cache_read_price: null, cache_write_price: null }
  const model: PlazaModel = {
    name: 'token', platform: 'openai', official_pricing: prices,
    pricing: { ...prices, billing_mode: 'token', intervals: [], image_input_price: null, image_output_price: null, per_request_price: null }
  }
  const wrapper = mount(PlazaModelPricingTable, {
    props: { models: [model], rateMultiplier: 1 }, global: { plugins: [i18n, createPinia()] }
  })
  expect(wrapper.findAll('tbody td').slice(1, 7).map(cell => cell.text())).toEqual(['0.00', '2.00', '-', '0.00', '2.00', '-'])
})
it('MA01 leaves formatted custom text and safe links intact around split duplicates', () => {
  const wrapper = mount(ModelPlazaContent, {
    props: {
      embedded: true, loading: false,
      response: { description: `保留前文 **充值比例：**1 RMB = 1 USD 余额 其他说明 [后文](/docs)\n\n${paragraphs[0]}`, groups: [] }
    },
    global: { plugins: [i18n, createPinia()] }
  })
  expect(wrapper.text().split(paragraphs[0])).toHaveLength(2)
  expect(wrapper.get('.plaza-description').text()).toContain('保留前文')
  expect(wrapper.get('.plaza-description').text()).toContain('其他说明')
  expect(wrapper.get('.plaza-description a').attributes('href')).toBe('/docs')
  wrapper.unmount()
})
