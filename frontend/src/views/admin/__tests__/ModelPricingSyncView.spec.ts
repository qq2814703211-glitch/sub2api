import { defineComponent } from 'vue'
import { readFileSync, writeFileSync } from 'node:fs'
import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import ModelPricingSyncView from '@/views/admin/ModelPricingSyncView.vue'
import { apiClient } from '@/api/client'
import { getCnyOfficialConfig as getConfig, normalizeCnyOfficialConfig, updateCnyOfficialConfig as putConfig, type PricingCnyOfficialConfig } from '@/api/admin/modelPricingSync'

/**
 * /admin/model-pricing-sync 的「计价口径配置」卡片。
 *
 * 这张卡片是三档口径里 manual 的唯一入口，锁四件事：
 *   1. 三档优先级的展示顺序与 manual 的「最高」标记（usd < cny-official < manual）；
 *   2. manual_overrides 可增行、可删行，行内容进入保存载荷；
 *   3. 保存载荷严格是 { enabled, source_url, manual_overrides } 三项；
 *   4. 校验拦截：模型键空 / 缺斜杠 / 重复 / 价格空 / 价格为负都不许发请求。
 *
 * 文案断言走真实 zh 语言包（不 mock t），这样键名写错会真的失败。
 */

const {
  listHistory,
  getStatus,
  getCnyOfficialConfig,
  updateCnyOfficialConfig,
  runPriceSync,
  showError,
  showSuccess
} = vi.hoisted(() => ({
  listHistory: vi.fn(),
  getStatus: vi.fn(),
  getCnyOfficialConfig: vi.fn(),
  updateCnyOfficialConfig: vi.fn(),
  runPriceSync: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    modelPricingSync: {
      listHistory,
      getStatus,
      getCnyOfficialConfig,
      updateCnyOfficialConfig,
      runPriceSync
    }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError, showSuccess })
}))

// 只替换 useI18n，语言包本体保持真实实现。包体在工厂内部动态取，
// 因为 vi.mock 会被提升到文件顶部，顶层的 import 那时还没初始化。
// 语言包是按 `admin` 命名空间嵌套导出的，根对象要按同样结构拼。
vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  const zh = (await import('@/i18n/locales/zh')).default as Record<string, unknown>
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) => {
        const nest = key.split('.').reduce<unknown>((acc, part) => {
          if (acc && typeof acc === 'object') return (acc as Record<string, unknown>)[part]
          return undefined
        }, zh)
        if (typeof nest !== 'string') return key
        if (!params) return nest
        return Object.entries(params).reduce(
          (text, [name, replacement]) => text.replaceAll(`{${name}}`, String(replacement)),
          nest
        )
      }
    })
  }
})

const AppLayoutStub = defineComponent({ template: '<main><slot /></main>' })
const TablePageLayoutStub = defineComponent({
  template: '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>'
})

const OVERRIDES_TESTID = 'pricing-source-card'

function mountView() {
  return mount(ModelPricingSyncView, {
    global: {
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        // 历史表格与本卡片无关，用只占位的空组件顶掉，避免 DataTable 内部逻辑干扰。
        DataTable: defineComponent({ template: '<div data-testid="history-table" />' }),
        Pagination: true,
        Icon: defineComponent({ template: '<i />' })
      }
    }
  })
}

function defaultConfig(
  overrides: Record<
    string,
    {
      input: number
      output: number
      cache_read: number
      long_context_threshold?: number
      long_context_input_multiplier?: number
      long_context_output_multiplier?: number
    }
  > = {}
) {
  return {
    enabled: true,
    source_url: 'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json',
    manual_overrides: overrides
  }
}

/** 取新加那一行的 id 后缀：行 id 是自增的，测试里不能写死。 */
function rowSuffix(wrapper: Awaited<ReturnType<typeof mountReady>>, index = 0): string {
  const rows = wrapper.findAll('[data-testid^="pricing-row-model-"]')
  return rows[index].attributes('data-testid')!.replace('pricing-row-model-', '')
}

/** 填一行的三档基础价，长上下文字段按需再填。 */
async function fillPrice(
  wrapper: Awaited<ReturnType<typeof mountReady>>,
  suffix: string,
  model = 'deepseek/deepseek-flash'
) {
  await wrapper.find(`[data-testid="pricing-row-model-${suffix}"]`).setValue(model)
  await wrapper.find(`[data-testid="pricing-row-input-${suffix}"]`).setValue('1')
  await wrapper.find(`[data-testid="pricing-row-output-${suffix}"]`).setValue('4')
  await wrapper.find(`[data-testid="pricing-row-cache_read-${suffix}"]`).setValue('0.02')
}

async function mountReady(config: Omit<PricingCnyOfficialConfig, 'source_url'> & { source_url?: string } = defaultConfig()) {
  getCnyOfficialConfig.mockResolvedValue(config)
  const wrapper = mountView()
  await flushPromises()
  return wrapper
}

describe('ModelPricingSyncView 计价口径配置卡片', () => {
  beforeEach(() => {
    listHistory.mockReset().mockResolvedValue({ items: [], total: 0, page: 1, page_size: 20 })
    getStatus.mockReset().mockResolvedValue({ enabled: true, interval_seconds: 21600 })
    getCnyOfficialConfig.mockReset()
    updateCnyOfficialConfig.mockReset()
    runPriceSync.mockReset()
    showError.mockReset()
    showSuccess.mockReset()
  })

  it('renders the card with the three tiers in ascending priority order', async () => {
    const wrapper = await mountReady()

    const card = wrapper.find(`[data-testid="${OVERRIDES_TESTID}"]`)
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('计价口径配置')

    const tiers = wrapper.findAll('[data-testid^="pricing-tier-"]')
    expect(tiers.map((tier) => tier.attributes('data-testid'))).toEqual([
      'pricing-tier-usd',
      'pricing-tier-cny-official',
      'pricing-tier-manual'
    ])

    // 只有 manual 带「最高」，而且它是视觉上突出的那一档。
    const manual = wrapper.find('[data-testid="pricing-tier-manual"]')
    expect(manual.text()).toContain('最高')
    expect(manual.classes()).toContain('border-primary-300')
    expect(wrapper.find('[data-testid="pricing-tier-usd"]').text()).not.toContain('最高')
    expect(wrapper.find('[data-testid="pricing-tier-cny-official"]').text()).not.toContain('最高')

    wrapper.unmount()
  })

  it('shows the USD sync state from the status endpoint and the CNY source URL', async () => {
    const wrapper = await mountReady()

    expect(wrapper.find('[data-testid="pricing-usd-state"]').text()).toContain('已启用')
    expect(wrapper.find('[data-testid="pricing-source-url"]').text()).toBe(
      'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json'
    )

    wrapper.unmount()
  })

  it('shows USD as disabled when the sync status endpoint reports it off', async () => {
    getStatus.mockResolvedValue({ enabled: false })
    const wrapper = await mountReady()

    expect(wrapper.find('[data-testid="pricing-usd-state"]').text()).toContain('未启用')

    wrapper.unmount()
  })

  it('lists all 18 Chinese vendors in the read-only fold', async () => {
    const wrapper = await mountReady()

    const vendors = wrapper.find('[data-testid="pricing-cn-vendors"]')
    expect(vendors.exists()).toBe(true)
    expect(vendors.findAll('code')).toHaveLength(18)
    expect(vendors.text()).toContain('alibaba-cn')
    expect(vendors.text()).toContain('zhipuai-coding-plan')

    wrapper.unmount()
  })

  it('prefers the vendor list from status.cny_official.national_vendor', async () => {
    // 后端 Status() 的 national_vendor 是白名单真实来源，优先于内置兜底清单。
    getStatus.mockResolvedValue({
      enabled: true,
      interval_seconds: 21600,
      cny_official: {
        enabled: true,
        source_url: 'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json',
        national_vendor: ['alibaba-cn', 'volcengine', 'zhipuai']
      }
    })
    const wrapper = await mountReady()

    const vendors = wrapper.find('[data-testid="pricing-cn-vendors"]')
    expect(vendors.findAll('code')).toHaveLength(3)
    expect(vendors.text()).toContain('volcengine')
    expect(vendors.text()).not.toContain('moonshotai-cn')

    wrapper.unmount()
  })

  it('prefers the backend-provided vendor list over the built-in fallback', async () => {
    const wrapper = await mountReady({
      ...defaultConfig(),
      cn_vendors: ['alibaba-cn', 'moonshotai-cn'],
      // 后端返回的清单即使比内置清单短，也以后端为准。
    } as unknown as ReturnType<typeof defaultConfig>)

    const vendors = wrapper.find('[data-testid="pricing-cn-vendors"]')
    expect(vendors.findAll('code')).toHaveLength(2)
    expect(vendors.text()).toContain('moonshotai-cn')
    expect(vendors.text()).not.toContain('zhipuai')

    wrapper.unmount()
  })

  it('renders existing manual overrides as editable rows', async () => {
    const wrapper = await mountReady(
      defaultConfig({ 'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 } })
    )

    expect(wrapper.findAll('[data-testid^="pricing-row-model-"]')).toHaveLength(1)
    expect(
      (wrapper.find('[data-testid^="pricing-row-model-"]').element as HTMLInputElement).value
    ).toBe('deepseek/deepseek-flash')

    // 每行右侧都标注「此项优先级最高，同步不会覆盖」。
    expect(wrapper.find('[data-testid="pricing-row-priority-note"]').text()).toContain(
      '此项优先级最高，同步不会覆盖'
    )

    wrapper.unmount()
  })

  it('shows an empty state when there are no manual overrides', async () => {
    const wrapper = await mountReady()

    expect(wrapper.find('[data-testid="pricing-manual-empty"]').exists()).toBe(true)
    expect(wrapper.findAll('[data-testid^="pricing-row-model-"]')).toHaveLength(0)

    wrapper.unmount()
  })

  it('adds and removes rows', async () => {
    const wrapper = await mountReady()
    expect(wrapper.findAll('[data-testid^="pricing-row-model-"]')).toHaveLength(0)

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    expect(wrapper.findAll('[data-testid^="pricing-row-model-"]')).toHaveLength(2)
    expect(wrapper.find('[data-testid="pricing-manual-empty"]').exists()).toBe(false)

    // 删掉第一行，剩下的行保持可编辑。
    const removeButtons = wrapper.findAll('[data-testid^="pricing-remove-row-"]')
    await removeButtons[0].trigger('click')
    expect(wrapper.findAll('[data-testid^="pricing-row-model-"]')).toHaveLength(1)

    wrapper.unmount()
  })

  it('saves the exact { enabled, source_url, manual_overrides } payload', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => ({
      ...(payload as object),
      cn_vendors: ['alibaba-cn']
    }))
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const rowSuffix = wrapper.find('[data-testid^="pricing-row-model-"]').attributes('data-testid')!.replace(
      'pricing-row-model-',
      ''
    )

    await wrapper.find(`[data-testid="pricing-row-model-${rowSuffix}"]`).setValue('deepseek/deepseek-flash')
    await wrapper.find(`[data-testid="pricing-row-input-${rowSuffix}"]`).setValue('1')
    await wrapper.find(`[data-testid="pricing-row-output-${rowSuffix}"]`).setValue('4')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${rowSuffix}"]`).setValue('0.02')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    expect(updateCnyOfficialConfig).toHaveBeenCalledWith({
      enabled: true,
      source_url: 'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json',
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 }
      }
    })
    // 只提交可写字段，后端算出来的 cn_vendors 不能被回写。
    expect(Object.keys(updateCnyOfficialConfig.mock.calls[0][0] as object).sort()).toEqual([
      'enabled',
      'manual_overrides',
      'source_url'
    ])
    expect(showSuccess).toHaveBeenCalledWith('计价口径已保存')

    wrapper.unmount()
  })

  it('sends the toggle state and drops deleted rows from the payload', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => payload as never)
    const wrapper = await mountReady(
      defaultConfig({
        'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 },
        'zhipuai/glm-4': { input: 2, output: 8, cache_read: 0.05 }
      })
    )

    // 关掉 CNY 官方价开关。
    await wrapper.find('[data-testid="pricing-cny-toggle"]').trigger('click')

    // 删掉 glm-4 那行（行序按模型键排序，zhipuai 在 deepseek 之后）。
    const removeButtons = wrapper.findAll('[data-testid^="pricing-remove-row-"]')
    await removeButtons[1].trigger('click')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).toHaveBeenCalledWith({
      enabled: false,
      source_url: 'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json',
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 }
      }
    })

    wrapper.unmount()
  })

  it.each([
    ['empty model key', '', '1', '4', '0.02', '模型键不能为空'],
    ['negative price', 'deepseek/deepseek-flash', '-1', '4', '0.02', '需为非负数'],
    ['empty price', 'deepseek/deepseek-flash', '', '4', '0.02', '必填']
  ])('blocks the save request for %s', async (_case, model, input, output, cacheRead, expectedError) => {
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = wrapper.find('[data-testid^="pricing-row-model-"]').attributes('data-testid')!.replace(
      'pricing-row-model-',
      ''
    )

    await wrapper.find(`[data-testid="pricing-row-model-${suffix}"]`).setValue(model)
    await wrapper.find(`[data-testid="pricing-row-input-${suffix}"]`).setValue(input)
    await wrapper.find(`[data-testid="pricing-row-output-${suffix}"]`).setValue(output)
    await wrapper.find(`[data-testid="pricing-row-cache_read-${suffix}"]`).setValue(cacheRead)

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    // 校验失败就把错误摊在行上，而不是只弹一次 toast。
    expect(wrapper.text()).toContain(expectedError)

    wrapper.unmount()
  })

  it('裸模型名可以直接保存，不再要求含斜杠', async () => {
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = wrapper
      .find('[data-testid^="pricing-row-model-"]')
      .attributes('data-testid')!
      .replace('pricing-row-model-', '')

    await wrapper.find(`[data-testid="pricing-row-model-${suffix}"]`).setValue('deepseek-v4.1-flash-1017')
    await wrapper.find(`[data-testid="pricing-row-input-${suffix}"]`).setValue('1')
    await wrapper.find(`[data-testid="pricing-row-output-${suffix}"]`).setValue('4')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${suffix}"]`).setValue('0.02')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    const payload = updateCnyOfficialConfig.mock.calls[0][0]
    expect(Object.keys(payload.manual_overrides)).toEqual(['deepseek-v4.1-flash-1017'])
    expect(wrapper.text()).not.toContain('vendor/model')

    wrapper.unmount()
  })

  it('带斜杠的真实模型名原样提交，不被剥前缀', async () => {
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = wrapper
      .find('[data-testid^="pricing-row-model-"]')
      .attributes('data-testid')!
      .replace('pricing-row-model-', '')

    await wrapper.find(`[data-testid="pricing-row-model-${suffix}"]`).setValue('siliconflow/deepseek-v3.2')
    await wrapper.find(`[data-testid="pricing-row-input-${suffix}"]`).setValue('55')
    await wrapper.find(`[data-testid="pricing-row-output-${suffix}"]`).setValue('55')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${suffix}"]`).setValue('0.02')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    const payload = updateCnyOfficialConfig.mock.calls[0][0]
    expect(Object.keys(payload.manual_overrides)).toEqual(['siliconflow/deepseek-v3.2'])

    wrapper.unmount()
  })

  it('rejects duplicate model keys', async () => {
    const wrapper = await mountReady()

    for (let i = 0; i < 2; i += 1) {
      await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    }
    const suffixes = wrapper
      .findAll('[data-testid^="pricing-row-model-"]')
      .map((el) => el.attributes('data-testid')!.replace('pricing-row-model-', ''))

    for (const suffix of suffixes) {
      await wrapper.find(`[data-testid="pricing-row-model-${suffix}"]`).setValue('deepseek/deepseek-flash')
      await wrapper.find(`[data-testid="pricing-row-input-${suffix}"]`).setValue('1')
      await wrapper.find(`[data-testid="pricing-row-output-${suffix}"]`).setValue('4')
      await wrapper.find(`[data-testid="pricing-row-cache_read-${suffix}"]`).setValue('0.02')
    }

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('模型键重复')

    wrapper.unmount()
  })

  it('surfaces the real backend error text when the save fails', async () => {
    updateCnyOfficialConfig.mockRejectedValue({
      status: 400,
      code: 'INVALID_PRICING_OVERRIDE',
      message: 'manual_overrides["deepseek/deepseek-flash"].input must be >= 0'
    })
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = wrapper.find('[data-testid^="pricing-row-model-"]').attributes('data-testid')!.replace(
      'pricing-row-model-',
      ''
    )
    await wrapper.find(`[data-testid="pricing-row-model-${suffix}"]`).setValue('deepseek/deepseek-flash')
    await wrapper.find(`[data-testid="pricing-row-input-${suffix}"]`).setValue('1')
    await wrapper.find(`[data-testid="pricing-row-output-${suffix}"]`).setValue('4')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${suffix}"]`).setValue('0.02')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    // 后端原文必须留在页面上，不能只靠 5 秒消失的 toast。
    expect(wrapper.find('[data-testid="pricing-save-error"]').text()).toBe(
      'manual_overrides["deepseek/deepseek-flash"].input must be >= 0'
    )
    expect(showError).toHaveBeenCalledWith(
      'manual_overrides["deepseek/deepseek-flash"].input must be >= 0'
    )

    wrapper.unmount()
  })

  it('explains a missing backend endpoint instead of reporting a generic load failure', async () => {
    getCnyOfficialConfig.mockRejectedValueOnce({ status: 404, message: '404 page not found' })
    const wrapper = mountView()
    await flushPromises()

    const errorBox = wrapper.find('[data-testid="pricing-source-load-error"]')
    expect(errorBox.text()).toContain('/admin/model-pricing-sync/cny-official')
    expect(errorBox.text()).toContain('尚未注册')
    // 不写「加载失败」，避免让人以为是自己配坏了。
    expect(errorBox.text()).not.toContain('加载口径配置失败')

    wrapper.unmount()
  })

  it('renders a load error with the backend message and can retry', async () => {
    getCnyOfficialConfig.mockRejectedValueOnce({
      status: 500,
      message: 'settings store unavailable'
    })
    const wrapper = mountView()
    await flushPromises()

    const errorBox = wrapper.find('[data-testid="pricing-source-load-error"]')
    expect(errorBox.exists()).toBe(true)
    expect(errorBox.text()).toContain('settings store unavailable')

    // 重试走同一个读取接口，成功后卡片正常渲染。
    getCnyOfficialConfig.mockResolvedValueOnce(defaultConfig())
    await errorBox.find('button').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="pricing-source-load-error"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="pricing-save"]').exists()).toBe(true)

    wrapper.unmount()
  })

  it('renders the long-context tier inputs on every row', async () => {
    const wrapper = await mountReady(defaultConfig({ 'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 } }))
    const suffix = rowSuffix(wrapper)

    // 三个新输入框默认留空 —— 空 = 不启用阶梯。
    for (const field of [
      'long_context_threshold',
      'long_context_input_multiplier',
      'long_context_output_multiplier'
    ]) {
      const input = wrapper.find(`[data-testid="pricing-row-${field}-${suffix}"]`)
      expect(input.exists()).toBe(true)
      expect((input.element as HTMLInputElement).value).toBe('')
    }

    expect(wrapper.find(`[data-testid="pricing-row-long-context-${suffix}"]`).text()).toContain(
      '长上下文阶梯（留空不启用）'
    )

    wrapper.unmount()
  })

  it('omits the long-context keys entirely when the inputs are left blank', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => payload as never)
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    await fillPrice(wrapper, rowSuffix(wrapper))

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    const payload = updateCnyOfficialConfig.mock.calls[0][0] as {
      manual_overrides: Record<string, Record<string, unknown>>
    }
    // 留空不能写成 0：后端带 omitempty，省略才是「不启用阶梯」。
    expect(Object.keys(payload.manual_overrides['deepseek/deepseek-flash']).sort()).toEqual([
      'cache_read',
      'input',
      'output'
    ])
    expect(payload.manual_overrides['deepseek/deepseek-flash']).not.toHaveProperty(
      'long_context_threshold'
    )

    wrapper.unmount()
  })

  it('submits all three long-context fields as numbers when filled in', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => payload as never)
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = rowSuffix(wrapper)
    await fillPrice(wrapper, suffix)
    await wrapper.find(`[data-testid="pricing-row-long_context_threshold-${suffix}"]`).setValue('32000')
    await wrapper
      .find(`[data-testid="pricing-row-long_context_input_multiplier-${suffix}"]`)
      .setValue('1.5')
    await wrapper
      .find(`[data-testid="pricing-row-long_context_output_multiplier-${suffix}"]`)
      .setValue('2')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).toHaveBeenCalledWith({
      enabled: true,
      source_url: 'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json',
      manual_overrides: {
        'deepseek/deepseek-flash': {
          input: 1,
          output: 4,
          cache_read: 0.02,
          long_context_threshold: 32000,
          long_context_input_multiplier: 1.5,
          long_context_output_multiplier: 2
        }
      }
    })

    wrapper.unmount()
  })

  it('blocks the save when a multiplier is set without a threshold', async () => {
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = rowSuffix(wrapper)
    await fillPrice(wrapper, suffix)
    // 只填倍率、不填阈值：阶梯永远不会生效，必须拦。
    await wrapper
      .find(`[data-testid="pricing-row-long_context_input_multiplier-${suffix}"]`)
      .setValue('1.5')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(
      wrapper.find(`[data-testid="pricing-row-long_context_threshold-error-${suffix}"]`).text()
    ).toContain('填了倍率必须同时填阈值')

    wrapper.unmount()
  })

  it('blocks the save when a multiplier is set with a threshold of 0', async () => {
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = rowSuffix(wrapper)
    await fillPrice(wrapper, suffix)
    // 阈值 0 等价于不启用，配倍率同样无意义。
    await wrapper.find(`[data-testid="pricing-row-long_context_threshold-${suffix}"]`).setValue('0')
    await wrapper
      .find(`[data-testid="pricing-row-long_context_output_multiplier-${suffix}"]`)
      .setValue('2')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('填了倍率必须同时填阈值')

    wrapper.unmount()
  })

  it('accepts a threshold of 0 when both multipliers are left blank', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => payload as never)
    const wrapper = await mountReady()

    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    const suffix = rowSuffix(wrapper)
    await fillPrice(wrapper, suffix)
    await wrapper.find(`[data-testid="pricing-row-long_context_threshold-${suffix}"]`).setValue('0')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    // 阈值 0 + 倍率留空 = 不启用阶梯，合法。提交的阈值是显式的 0。
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    const payload = updateCnyOfficialConfig.mock.calls[0][0] as {
      manual_overrides: Record<string, Record<string, unknown>>
    }
    expect(payload.manual_overrides['deepseek/deepseek-flash'].long_context_threshold).toBe(0)

    wrapper.unmount()
  })

  it.each([
    ['a non-integer threshold', '32000.5', '', '', '需为不小于 0 的整数', 'long_context_threshold'],
    ['a negative threshold', '-1', '', '', '需为不小于 0 的整数', 'long_context_threshold'],
    ['an input multiplier below 1', '32000', '0.5', '', '需为不小于 1 的数字', 'long_context_input_multiplier'],
    ['an output multiplier below 1', '32000', '', '0.9', '需为不小于 1 的数字', 'long_context_output_multiplier']
  ])(
    'blocks the save for %s',
    async (_case, threshold, inputMultiplier, outputMultiplier, expectedError, field) => {
      const wrapper = await mountReady()

      await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
      const suffix = rowSuffix(wrapper)
      await fillPrice(wrapper, suffix)
      await wrapper.find(`[data-testid="pricing-row-long_context_threshold-${suffix}"]`).setValue(threshold)
      if (inputMultiplier) {
        await wrapper
          .find(`[data-testid="pricing-row-long_context_input_multiplier-${suffix}"]`)
          .setValue(inputMultiplier)
      }
      if (outputMultiplier) {
        await wrapper
          .find(`[data-testid="pricing-row-long_context_output_multiplier-${suffix}"]`)
          .setValue(outputMultiplier)
      }

      await wrapper.find('[data-testid="pricing-save"]').trigger('click')
      await flushPromises()

      expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
      expect(wrapper.find(`[data-testid="pricing-row-${field}-error-${suffix}"]`).text()).toContain(
        expectedError
      )

      wrapper.unmount()
    }
  )

  it('backfills the three long-context fields returned by the backend', async () => {
    const wrapper = await mountReady(
      defaultConfig({
        'deepseek/deepseek-flash': {
          input: 1,
          output: 4,
          cache_read: 0.02,
          long_context_threshold: 32000,
          long_context_input_multiplier: 1.5,
          long_context_output_multiplier: 2
        },
        // 没有阶梯的模型回填成空串，不能变成 "0" / "undefined"。
        'zhipuai/glm-4': { input: 2, output: 8, cache_read: 0.05 }
      })
    )

    const suffixes = wrapper
      .findAll('[data-testid^="pricing-row-model-"]')
      .map((el) => el.attributes('data-testid')!.replace('pricing-row-model-', ''))

    // 行按模型键排序：deepseek 在前。
    const deepseek = suffixes[0]
    expect(
      (wrapper.find(`[data-testid="pricing-row-long_context_threshold-${deepseek}"]`).element as HTMLInputElement)
        .value
    ).toBe('32000')
    expect(
      (
        wrapper.find(`[data-testid="pricing-row-long_context_input_multiplier-${deepseek}"]`)
          .element as HTMLInputElement
      ).value
    ).toBe('1.5')
    expect(
      (
        wrapper.find(`[data-testid="pricing-row-long_context_output_multiplier-${deepseek}"]`)
          .element as HTMLInputElement
      ).value
    ).toBe('2')

    const glm = suffixes[1]
    expect(
      (wrapper.find(`[data-testid="pricing-row-long_context_threshold-${glm}"]`).element as HTMLInputElement)
        .value
    ).toBe('')

    wrapper.unmount()
  })

  it('keeps a backfilled long-context tier out of the dirty state until it is edited', async () => {
    const wrapper = await mountReady(
      defaultConfig({
        'deepseek/deepseek-flash': {
          input: 1,
          output: 4,
          cache_read: 0.02,
          long_context_threshold: 32000,
          long_context_input_multiplier: 1.5,
          long_context_output_multiplier: 2
        }
      })
    )

    // 回填后的快照必须与载荷一致，否则一进页面就显示「有未保存改动」。
    expect(wrapper.find('[data-testid="pricing-source-dirty"]').exists()).toBe(false)

    await wrapper
      .find(`[data-testid="pricing-row-long_context_threshold-${rowSuffix(wrapper)}"]`)
      .setValue('64000')
    expect(wrapper.find('[data-testid="pricing-source-dirty"]').exists()).toBe(true)

    wrapper.unmount()
  })
})

describe('manual 行折叠', () => {
  it('已有的行默认收起，点一下展开', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 }
      }
    })
    const row = wrapper.find('[data-testid="pricing-row-1"]')
    expect(row.attributes('data-expanded')).toBe('false')

    await wrapper.find('[data-testid="pricing-row-toggle-1"]').trigger('click')
    expect(wrapper.find('[data-testid="pricing-row-1"]').attributes('data-expanded')).toBe('true')
  })

  it('收起态显示价格摘要，不用展开就能看到价格', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4, cache_read: 0.02 }
      }
    })
    expect(wrapper.find('[data-testid="pricing-row-1"]').text()).toContain('1 / 4 / 0.02 / — · 站内单位 / 百万 tokens')
  })

  it('配了阶梯的行在收起态亮出标记', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'deepseek/deepseek-flash': {
          input: 1, output: 4,
          long_context_threshold: 32000,
          long_context_input_multiplier: 1.5
        }
      }
    })
    expect(wrapper.find('[data-testid="pricing-row-lc-badge-1"]').exists()).toBe(true)
  })

  it('只填阈值不填倍率不亮标记（等于没配阶梯）', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4, long_context_threshold: 32000 }
      }
    })
    expect(wrapper.find('[data-testid="pricing-row-lc-badge-1"]').exists()).toBe(false)
  })

  it('新增的行直接展开，省掉一次点击', async () => {
    const wrapper = await mountReady({ enabled: true, manual_overrides: {} })
    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    await flushPromises()
    const row = wrapper.find('[data-testid="pricing-row-1"]')
    expect(row.attributes('data-expanded')).toBe('true')
  })

  it('全部展开 / 全部收起作用于所有行', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4 },
        'zhipuai/glm-4.6': { input: 0.6, output: 2.2 }
      }
    })
    expect(wrapper.find('[data-testid="pricing-row-1"]').attributes('data-expanded')).toBe('false')
    expect(wrapper.find('[data-testid="pricing-row-2"]').attributes('data-expanded')).toBe('false')

    await wrapper.find('[data-testid="pricing-expand-all"]').trigger('click')
    expect(wrapper.find('[data-testid="pricing-row-1"]').attributes('data-expanded')).toBe('true')
    expect(wrapper.find('[data-testid="pricing-row-2"]').attributes('data-expanded')).toBe('true')

    await wrapper.find('[data-testid="pricing-collapse-all"]').trigger('click')
    expect(wrapper.find('[data-testid="pricing-row-1"]').attributes('data-expanded')).toBe('false')
    expect(wrapper.find('[data-testid="pricing-row-2"]').attributes('data-expanded')).toBe('false')
  })

  it('折叠不丢编辑：展开改了值再收起，值仍在', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'deepseek/deepseek-flash': { input: 1, output: 4 }
      }
    })
    await wrapper.find('[data-testid="pricing-row-toggle-1"]').trigger('click')
    await wrapper.find('[data-testid="pricing-row-input-1"]').setValue('9')
    await wrapper.find('[data-testid="pricing-row-toggle-1"]').trigger('click')

    expect(wrapper.find('[data-testid="pricing-row-1"]').text()).toContain('9 / 4')
  })
})

describe('manual 其他计费项（添加目录 / 删除）', () => {
  beforeEach(() => {
    listHistory.mockReset().mockResolvedValue({ items: [], total: 0, page: 1, page_size: 20 })
    getStatus.mockReset().mockResolvedValue({ enabled: true, interval_seconds: 21600 })
    getCnyOfficialConfig.mockReset()
    updateCnyOfficialConfig.mockReset()
    showError.mockReset()
    showSuccess.mockReset()
  })

  /** 建一行并返回该行的 id 后缀。 */
  async function addRow(wrapper: Awaited<ReturnType<typeof mountReady>>) {
    await wrapper.find('[data-testid="pricing-add-row"]').trigger('click')
    return wrapper
      .find('[data-testid^="pricing-row-model-"]')
      .attributes('data-testid')!
      .replace('pricing-row-model-', '')
  }

  it('默认展示输入、输出、缓存读与四种缓存写', async () => {
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    expect(wrapper.find(`[data-testid="pricing-row-input-${id}"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="pricing-row-output-${id}"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="pricing-row-cache_read-${id}"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="pricing-row-cache_write-${id}"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="pricing-row-cache_write_1h-${id}"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="pricing-row-cache_write_30m-${id}"]`).exists()).toBe(true)
    expect(wrapper.find(`[data-testid="pricing-row-cache_write_12h-${id}"]`).exists()).toBe(true)

    // 其他计费项默认一个都不渲染。
    expect(wrapper.find(`[data-testid="pricing-row-extras-list-${id}"]`).exists()).toBe(false)
  })

  it('点「添加计费项」展开目录，按分组列出全部可选计费项', async () => {
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')

    const menu = wrapper.find(`[data-testid="pricing-row-extra-menu-${id}"]`)
    expect(menu.exists()).toBe(true)
    expect(menu.findAll('button')).toHaveLength(9)
    for (const key of [
      'input_priority',
      'output_priority',
      'cache_read_priority',
      'cache_write_priority',
      'image_input',
      'image_cache_read',
      'image_output_token',
      'image_output_per_image',
      'cache_storage_per_hour'
    ]) {
      expect(
        wrapper.find(`[data-testid="pricing-row-extra-option-${key}-${id}"]`).exists(),
        `目录里应有 ${key}`
      ).toBe(true)
    }
  })

  it('从目录选中后该计费项出现输入框，目录里置灰不可重复添加', async () => {
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')
    await wrapper
      .find(`[data-testid="pricing-row-extra-option-image_output_per_image-${id}"]`)
      .trigger('click')

    expect(wrapper.find(`[data-testid="pricing-row-extra-input-image_output_per_image-${id}"]`).exists()).toBe(true)
    // 添加后目录自动关闭。
    expect(wrapper.find(`[data-testid="pricing-row-extra-menu-${id}"]`).exists()).toBe(false)

    // 再开目录，该项已置灰。
    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')
    const option = wrapper.find(`[data-testid="pricing-row-extra-option-image_output_per_image-${id}"]`)
    expect(option.attributes('disabled')).toBeDefined()
  })

  it('已添加的计费项可以删除，删除后输入框消失', async () => {
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')
    await wrapper.find(`[data-testid="pricing-row-extra-option-cache_storage_per_hour-${id}"]`).trigger('click')
    expect(wrapper.find(`[data-testid="pricing-row-extra-input-cache_storage_per_hour-${id}"]`).exists()).toBe(true)

    await wrapper.find(`[data-testid="pricing-row-remove-extra-cache_storage_per_hour-${id}"]`).trigger('click')

    expect(wrapper.find(`[data-testid="pricing-row-extra-input-cache_storage_per_hour-${id}"]`).exists()).toBe(false)
    // 整组都空了就整块不渲染。
    expect(wrapper.find(`[data-testid="pricing-row-extras-list-${id}"]`).exists()).toBe(false)
  })

  it('已添加的计费项随保存载荷一起提交', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => ({
      ...(payload as object),
      cn_vendors: ['zhipuai']
    }))
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    await wrapper.find(`[data-testid="pricing-row-model-${id}"]`).setValue('glm-4.6')
    await wrapper.find(`[data-testid="pricing-row-input-${id}"]`).setValue('0.6')
    await wrapper.find(`[data-testid="pricing-row-output-${id}"]`).setValue('2.2')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${id}"]`).setValue('0.11')
    await wrapper.find(`[data-testid="pricing-row-cache_write-${id}"]`).setValue('0.11')

    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')
    await wrapper
      .find(`[data-testid="pricing-row-extra-option-image_output_per_image-${id}"]`)
      .trigger('click')
    await wrapper
      .find(`[data-testid="pricing-row-extra-input-image_output_per_image-${id}"]`)
      .setValue('0.5')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).toHaveBeenCalledWith({
      enabled: true,
      source_url: 'https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json',
      manual_overrides: {
        'glm-4.6': {
          input: 0.6,
          output: 2.2,
          cache_read: 0.11,
          cache_write: 0.11,
          image_output_per_image: 0.5
        }
      }
    })
  })

  it('删除已添加的计费项后，该键从载荷里消失', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => ({
      ...(payload as object),
      cn_vendors: ['zhipuai']
    }))
    // 后端回传的行自带一个可选计费项。
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'glm-4.6': {
          input: 0.6,
          output: 2.2,
          cache_read: 0.11,
          cache_write: 0.11,
          image_output_per_image: 0.5
        }
      }
    })
    await wrapper.find('[data-testid="pricing-row-toggle-1"]').trigger('click')

    // 回填：该计费项确实出现在界面上。
    expect(wrapper.find('[data-testid="pricing-row-extra-input-image_output_per_image-1"]').exists()).toBe(true)

    await wrapper.find('[data-testid="pricing-row-remove-extra-image_output_per_image-1"]').trigger('click')
    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    const payload = updateCnyOfficialConfig.mock.calls[0][0] as {
      manual_overrides: Record<string, Record<string, number>>
    }
    expect(payload.manual_overrides['glm-4.6']).not.toHaveProperty('image_output_per_image')
    expect(payload.manual_overrides['glm-4.6'].input).toBe(0.6)
  })

  it('回填后端返回的可选计费项，只渲染已配置的项', async () => {
    const wrapper = await mountReady({
      enabled: true,
      manual_overrides: {
        'glm-4.6': {
          input: 0.6,
          output: 2.2,
          cache_read: 0.11,
          cache_write: 0.11,
          cache_write_1h: 0.22,
          cache_storage_per_hour: 4.5
        }
      }
    })
    await wrapper.find('[data-testid="pricing-row-toggle-1"]').trigger('click')

    expect(
      (wrapper.find('[data-testid="pricing-row-cache_write_1h-1"]').element as HTMLInputElement).value
    ).toBe('0.22')
    expect(
      (wrapper.find('[data-testid="pricing-row-extra-input-cache_storage_per_hour-1"]').element as HTMLInputElement)
        .value
    ).toBe('4.5')
    // 没配的项不出现。
    expect(wrapper.find('[data-testid="pricing-row-extra-input-image_input-1"]').exists()).toBe(false)
  })

  it('已添加的计费项填了非法值时拦截保存', async () => {
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    await wrapper.find(`[data-testid="pricing-row-model-${id}"]`).setValue('glm-4.6')
    await wrapper.find(`[data-testid="pricing-row-input-${id}"]`).setValue('0.6')
    await wrapper.find(`[data-testid="pricing-row-output-${id}"]`).setValue('2.2')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${id}"]`).setValue('0.11')

    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')
    await wrapper.find(`[data-testid="pricing-row-extra-option-input_priority-${id}"]`).trigger('click')
    await wrapper.find(`[data-testid="pricing-row-extra-input-input_priority-${id}"]`).setValue('-1')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(showError).toHaveBeenCalledWith('请先修正标红的行')
  })

  it('空着的计费项不算错、也不进载荷', async () => {
    updateCnyOfficialConfig.mockImplementation(async (payload: unknown) => ({
      ...(payload as object),
      cn_vendors: ['zhipuai']
    }))
    const wrapper = await mountReady()
    const id = await addRow(wrapper)

    await wrapper.find(`[data-testid="pricing-row-model-${id}"]`).setValue('glm-4.6')
    await wrapper.find(`[data-testid="pricing-row-input-${id}"]`).setValue('0.6')
    await wrapper.find(`[data-testid="pricing-row-output-${id}"]`).setValue('2.2')
    await wrapper.find(`[data-testid="pricing-row-cache_read-${id}"]`).setValue('0.11')

    // 添加了但一个数字都不填。
    await wrapper.find(`[data-testid="pricing-row-add-extra-${id}"]`).trigger('click')
    await wrapper.find(`[data-testid="pricing-row-extra-option-input_priority-${id}"]`).trigger('click')

    await wrapper.find('[data-testid="pricing-save"]').trigger('click')
    await flushPromises()

    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    const payload = updateCnyOfficialConfig.mock.calls[0][0] as {
      manual_overrides: Record<string, Record<string, number>>
    }
    expect(payload.manual_overrides['glm-4.6']).not.toHaveProperty('input_priority')
  })
})

describe('Pricing V2 contract', () => {
  const byId = (name: string) => `[data-testid="${name}"]`
  const model = 'vendor/exact-model'
  const persisted = { ...defaultConfig({ [model]: { input: 1, output: 4, cache_read: 0 } }), revision: 'r1', active_revision: 'r1' }

  beforeEach(() => {
    listHistory.mockReset().mockResolvedValue({ items: [], total: 0 })
    getStatus.mockReset().mockResolvedValue({ enabled: true })
    getCnyOfficialConfig.mockReset()
    updateCnyOfficialConfig.mockReset()
    showError.mockReset()
    showSuccess.mockReset()
  })

  function recordDom(label: string, wrapper: ReturnType<typeof mountView>, selectors: string[]) {
    if (!process.env.PRICING_UI_DOM) return
    const nodes = selectors.map((selector) => wrapper.get(selector).element)
    const values = nodes.flatMap((node) => Array.from(node.querySelectorAll<HTMLInputElement | HTMLSelectElement>('input, select'), (control) => ({
      id: control.dataset.testid,
      value: control instanceof HTMLInputElement && control.type === 'checkbox' ? control.checked : control.value
    })))
    console.info(`DOM ${label}\n${nodes.map((node) => node.outerHTML).join('\n')}\nControl values: ${JSON.stringify(values)}`)
  }

  it('sends the editable fields and revision to the existing API route', async () => {
    const get = vi.spyOn(apiClient, 'get').mockResolvedValue({ data: persisted })
    const put = vi.spyOn(apiClient, 'put').mockImplementation(async (_path, payload) => ({ data: { ...payload, revision: 'r2', active_revision: 'r1' } }))
    try {
      const config = await getConfig()
      expect(get).toHaveBeenCalledWith('/admin/model-pricing-sync/cny-official')
      const manual = { [model]: { billing_mode: 'per_image' as const, image_output_per_image: 0, auto_restore: false } }
      const next = await putConfig({ ...config, manual_overrides: manual })
      expect(put).toHaveBeenCalledWith('/admin/model-pricing-sync/cny-official', { ...defaultConfig(), revision: 'r1', manual_overrides: manual })
      expect(next).toMatchObject({ revision: 'r2', active_revision: 'r1', manual_overrides: manual })
    } finally {
      get.mockRestore()
      put.mockRestore()
    }
  })

  it('forwards an explicit deletion in the PUT body without changing the other overrides', async () => {
    const manual = { 'another/model': { billing_mode: 'per_request' as const, per_request_price: 0 } }
    const put = vi.spyOn(apiClient, 'put').mockResolvedValue({ data: { ...persisted, manual_overrides: manual, revision: 'r2' } })
    try {
      const update = { ...persisted, manual_overrides: manual, deleted_overrides: [model] }
      await putConfig(update)
      expect(put).toHaveBeenCalledWith('/admin/model-pricing-sync/cny-official', {
        ...defaultConfig(), revision: 'r1', manual_overrides: manual, deleted_overrides: [model]
      })
    } finally {
      put.mockRestore()
    }
  })

  it.each([
    ['per_request', 'per_request_price', '站内单位 / 次', '0'],
    ['per_second', 'per_second_price', '站内单位 / 秒', '0.375'],
    ['per_image', 'image_output_per_image', '站内单位 / 张', '2.125']
  ])('creates, saves and reopens a %s price without token inputs', async (mode, key, unit, price) => {
    updateCnyOfficialConfig.mockImplementation(async (payload) => normalizeCnyOfficialConfig({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady(persisted)
    await wrapper.get(byId('pricing-add-row')).trigger('click')
    const suffix = rowSuffix(wrapper, 1)
    await wrapper.get(byId(`pricing-row-model-${suffix}`)).setValue('new-model')
    const select = wrapper.get(byId(`pricing-row-mode-${suffix}`))
    expect(select.findAll('option').map((opt) => opt.attributes('value'))).toEqual(['token', 'per_request', 'per_second', 'per_image'])
    await select.setValue(mode)
    expect(wrapper.find(byId(`pricing-row-input-${suffix}`)).exists()).toBe(false)
    expect(wrapper.get(byId(`pricing-row-unit-${suffix}`)).text()).toBe(unit)
    await wrapper.get(byId(`pricing-row-${key}-${suffix}`)).setValue(price)
    await wrapper.get(byId(`pricing-row-auto-restore-${suffix}`)).setValue(true)
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledWith({
      ...defaultConfig(), revision: 'r1', manual_overrides: { ...persisted.manual_overrides, 'new-model': { billing_mode: mode, [key]: Number(price), auto_restore: true } }
    })
    const reopened = rowSuffix(wrapper)
    await wrapper.get(byId(`pricing-row-toggle-${reopened}`)).trigger('click')
    expect(wrapper.get<HTMLSelectElement>(byId(`pricing-row-mode-${reopened}`)).element.value).toBe(mode)
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-${key}-${reopened}`)).element.value).toBe(price)
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-auto-restore-${reopened}`)).element.checked).toBe(true)
    recordDom(mode, wrapper, [`fieldset:has(${byId(`pricing-row-mode-${reopened}`)})`])
    wrapper.unmount()
  })

  it('edits four TTLs independently and preserves zero, null and absent prices across the API decoder', async () => {
    const config = normalizeCnyOfficialConfig({ ...persisted, manual_overrides: { [model]: {
      input: 1, output: 4, cache_read: 0, cache_write: 0, cache_write_1h: null, cache_write_12h: 12
    } } })
    expect(config).toMatchObject({ revision: 'r1', active_revision: 'r1', manual_overrides: { [model]: {
      cache_write: 0, cache_write_1h: null, cache_write_12h: 12
    } } })
    expect(config.manual_overrides[model]).not.toHaveProperty('cache_write_30m')
    updateCnyOfficialConfig.mockResolvedValue(config)
    const wrapper = await mountReady(config)
    const suffix = rowSuffix(wrapper)
    await wrapper.get(byId(`pricing-row-toggle-${suffix}`)).trigger('click')
    const fields = ['cache_write', 'cache_write_1h', 'cache_write_30m', 'cache_write_12h']
    expect(fields.map((field) => wrapper.get<HTMLInputElement>(byId(`pricing-row-${field}-${suffix}`)).element.value)).toEqual(['0', '', '', '12'])
    expect(wrapper.get(byId(`pricing-row-cache_write_1h-${suffix}`)).attributes('placeholder')).not.toBe(wrapper.get(byId(`pricing-row-cache_write_30m-${suffix}`)).attributes('placeholder'))
    recordDom('token TTLs', wrapper, [`fieldset:has(${byId(`pricing-row-mode-${suffix}`)})`])
    await wrapper.get(byId(`pricing-row-cache_write_30m-${suffix}`)).setValue('0.3')
    await wrapper.get(byId('pricing-save')).trigger('click')
    expect(updateCnyOfficialConfig.mock.calls[0][0].manual_overrides[model]).toEqual({
      input: 1, output: 4, cache_read: 0, cache_write: 0, cache_write_1h: null, cache_write_30m: 0.3, cache_write_12h: 12
    })
    wrapper.unmount()
  })

  it('compares stored manual, verified auto and confirmed effective prices without conflating them', async () => {
    const quote = { model, provider: 'vendor', currency: 'USD', billing_mode: 'per_second', rates: { cost_per_second: 0.125 }, evidence: 'snapshot-abc', source_url: 'https://example.com/official', verified_at: '2026-11-22T00:00:00Z' }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r0', models: {
      [model]: { mode: 'auto', auto: quote, effective: { ...quote, rates: { cost_per_second: 0 } }, issue: 'missing_required_rate: cost_per_request' }
    } } })
    const wrapper = await mountReady({ ...persisted, active_revision: 'r0' })
    expect(wrapper.get(byId('pricing-revisions')).text()).toContain('r1')
    expect(wrapper.get(byId('pricing-activation-pending')).text()).toContain('尚未生效')
    expect(wrapper.get(byId('pricing-quote-auto')).text()).toContain('0.125 USD / 秒')
    expect(wrapper.get(byId('pricing-quote-auto')).text()).toContain('snapshot-abc')
    expect(wrapper.get(byId('pricing-quote-auto')).text()).toContain('https://example.com/official')
    expect(wrapper.get(byId('pricing-quote-manual')).text()).toContain('4 站内单位 / 百万 tokens')
    expect(wrapper.get(byId('pricing-quote-effective')).text()).toContain('0 USD / 秒')
    expect(wrapper.get(byId('pricing-model-issue')).text()).toContain('missing_required_rate: cost_per_request')
    recordDom('stored but not active', wrapper, ['pricing-revisions', 'pricing-activation-pending', 'pricing-quote-auto', 'pricing-quote-manual', 'pricing-quote-effective', 'pricing-model-issue'].map(byId))
    wrapper.unmount()
  })

  it('shows the applied currency guard for catalog gaps and never presents blocked USD as effective', async () => {
    const model = 'deepseek-v4.1-flash-1214'
    const historical = { model, billing_mode: 'token', currency: 'USD', rates: { input_cost_per_token: 0.15e-6 } }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: {
      active_revision: 'r1',
      models: { [model]: { mode: 'auto', effective: historical, issue: 'missing_vendor_rate' } },
      native_currency_unavailable: { [model]: 'unavailable', 'qwen-new': 'unavailable' }
    } })
    const wrapper = await mountReady(defaultConfig({ 'glm-manual': { input: 1, output: 4, cache_read: 0.02 } }))
    const inspect = wrapper.get(byId('pricing-inspect-model'))
    await inspect.setValue(model)
    expect(wrapper.get(byId('pricing-model-issue')).text()).toContain('已阻止自动套用美元价')
    expect(wrapper.get(byId('pricing-model-issue')).text()).toContain('missing_vendor_rate')
    expect(wrapper.get(byId('pricing-quote-effective')).text()).not.toContain('USD')
    expect(wrapper.find('option[value="qwen-new"]').exists()).toBe(true)
    await inspect.setValue('Qwen-New')
    expect(wrapper.get(byId('pricing-model-issue')).text()).toContain('全局人民币报价')
    await inspect.setValue('glm-manual')
    expect(wrapper.find(byId('pricing-model-issue')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('filters the CNY price table by platform from the quote owners', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = { ...qwenQuote, model: 'kimi-k2.5', provider: 'moonshotai' }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    const wrapper = await mountReady({
      ...defaultConfig({
        'qwen-flash': { input: 1.7, output: 4.1, cache_read: 0.2 },
        'kimi-k2.5': { input: 3, output: 6, cache_read: 0.3 }
      }),
      revision: 'r1',
      active_revision: 'r1'
    })

    const select = wrapper.get<HTMLSelectElement>(byId('pricing-platform-filter'))
    expect(Array.from(select.element.options).map((option) => option.text)).toEqual(['全部平台', 'Kimi', 'Qwen'])

    await select.setValue('qwen')
    const chips = wrapper.findAll('[data-testid^="pricing-platform-model-"]').map((chip) => chip.text())
    expect(chips).toEqual(['qwen-flash', 'qwen3.6-plus'])
    expect(wrapper.find(byId('pricing-platform-model-kimi-k2.5')).exists()).toBe(false)
    // 人工价表同步收窄：只剩 Qwen 的行。
    expect(wrapper.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').map((input) => input.element.value))
      .toEqual(['qwen-flash'])

    await select.setValue('')
    expect(wrapper.findAll('input[data-testid^="pricing-row-model-"]')).toHaveLength(2)
    expect(wrapper.findAll('[data-testid^="pricing-platform-model-"]')).toHaveLength(0)
    wrapper.unmount()
  })

  it('classifies manual-only rows through the shared model whitelist', async () => {
    const wrapper = await mountReady({
      ...defaultConfig({ 'qwen-flash': { input: 1.7, output: 4.1, cache_read: 0.2 } }),
      revision: 'r1'
    })

    const select = wrapper.get<HTMLSelectElement>(byId('pricing-platform-filter'))
    expect(Array.from(select.element.options).map((option) => option.text)).toEqual(['全部平台', 'Qwen'])

    await select.setValue('qwen')
    expect(wrapper.find(byId('pricing-platform-model-qwen-flash')).exists()).toBe(true)
    expect(wrapper.findAll('input[data-testid^="pricing-row-model-"]')).toHaveLength(1)
    wrapper.unmount()
  })

  it('treats the platform filter as a hard constraint for free-typed models', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    const wrapper = await mountReady({
      ...defaultConfig({
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 },
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 }
      }),
      revision: 'r1',
      active_revision: 'r1'
    })

    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    await wrapper.get(byId('pricing-inspect-model')).setValue('kimi-k2.5')

    // 筛选 Qwen 时手输 Kimi 模型：选不上、不出报价、编辑按钮禁用，并给出明确提示。
    expect(wrapper.find(byId('pricing-quote-auto')).exists()).toBe(false)
    expect(wrapper.get(byId('pricing-model-outside-platform')).text()).toContain('不属于当前平台')
    const edit = wrapper.get<HTMLButtonElement>(byId('pricing-edit-selected'))
    expect(edit.element.disabled).toBe(true)
    // 即便事件被直接派发，也不能展开被筛掉的其它平台行，更不能据此新建行。
    await edit.trigger('click')
    expect(wrapper.findAll('[data-testid^="pricing-row-"][data-expanded="true"]')).toHaveLength(0)
    expect(wrapper.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').map((input) => input.element.value))
      .toEqual(['qwen3.6-plus'])

    // 切回「全部平台」：同一模型恢复可查看、可编辑，展开的是它自己的可见行。
    await wrapper.get(byId('pricing-platform-filter')).setValue('')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-inspect-model')).element.value).toBe('kimi-k2.5')
    expect(wrapper.get(byId('pricing-quote-auto')).text()).toContain('4 CNY / 百万 tokens')
    expect(wrapper.get<HTMLButtonElement>(byId('pricing-edit-selected')).element.disabled).toBe(false)
    await wrapper.get(byId('pricing-edit-selected')).trigger('click')
    const expanded = wrapper.findAll('[data-testid^="pricing-row-"][data-expanded="true"]')
    expect(expanded).toHaveLength(1)
    expect(expanded[0].get<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').element.value).toBe('kimi-k2.5')

    // 反向切换：回到 Qwen 时清掉不属于新平台的输入，人工价表只留 Qwen 行。
    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-inspect-model')).element.value).toBe('')
    expect(wrapper.find(byId('pricing-model-outside-platform')).exists()).toBe(false)
    expect(wrapper.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').map((input) => input.element.value))
      .toEqual(['qwen3.6-plus'])
    wrapper.unmount()
  })

  it('recovers the platform filter and model input after a refresh drops the last model of that platform', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    const wrapper = await mountReady({
      ...defaultConfig({
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 },
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 }
      }),
      revision: 'r1',
      active_revision: 'r1'
    })

    const select = wrapper.get<HTMLSelectElement>(byId('pricing-platform-filter'))
    await select.setValue('qwen')
    await wrapper.get(byId('pricing-inspect-model')).setValue('qwen3.6-plus')
    expect(wrapper.findAll('input[data-testid^="pricing-row-model-"]')).toHaveLength(1)

    // 刷新后新修订只剩 Kimi：Qwen 平台整体消失。
    getCnyOfficialConfig.mockResolvedValue({
      ...defaultConfig({ 'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 } }),
      revision: 'r2',
      active_revision: 'r2'
    })
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r2', models: {
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    await wrapper.get(`${byId('pricing-revisions')} button`).trigger('click')
    await flushPromises()

    // 筛选值、输入框和可见行一起回到真实数据：下拉不停在 selectedIndex=-1。
    expect(Array.from(select.element.options).map((option) => option.text)).toEqual(['全部平台', 'Kimi'])
    expect(select.element.selectedIndex).toBe(0)
    expect(select.element.value).toBe('')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-inspect-model')).element.value).toBe('')
    expect(wrapper.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').map((input) => input.element.value))
      .toEqual(['kimi-k2.5'])
    expect(wrapper.find(byId('pricing-model-outside-platform')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps a free-typed model under all platforms across a status refresh', async () => {
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    const wrapper = await mountReady({
      ...defaultConfig({ 'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 } }),
      revision: 'r1',
      active_revision: 'r1'
    })

    await wrapper.get(byId('pricing-inspect-model')).setValue('gpt-5')
    await wrapper.get(`${byId('pricing-revisions')} button`).trigger('click')
    await flushPromises()

    // 「全部平台」下的自由输入是新增人工价的正常入口，刷新不得清空。
    expect(wrapper.get<HTMLInputElement>(byId('pricing-inspect-model')).element.value).toBe('gpt-5')
    expect(wrapper.get<HTMLButtonElement>(byId('pricing-edit-selected')).element.disabled).toBe(false)
    wrapper.unmount()
  })

  it('rejects a cross-platform draft from the add entry without sending a PUT and keeps the full payload', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    updateCnyOfficialConfig.mockImplementation(async (payload) => normalizeCnyOfficialConfig({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady({
      ...defaultConfig({
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 },
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 }
      }),
      revision: 'r1',
      active_revision: 'r1'
    })

    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    await wrapper.get(byId('pricing-add-row')).trigger('click')
    const draft = rowSuffix(wrapper, 1)
    await wrapper.get(byId(`pricing-row-model-${draft}`)).setValue('kimi-k2.5')
    await wrapper.get(byId(`pricing-row-input-${draft}`)).setValue('4')
    await wrapper.get(byId(`pricing-row-output-${draft}`)).setValue('16')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()

    // 受限平台下的草稿不得为其它平台新增：一个请求都不发，行内明确报错。
    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.get(byId(`pricing-row-model-error-${draft}`)).text()).toContain('不属于当前平台')
    expect(showError).toHaveBeenCalled()

    // 改成同平台型号后正常保存，隐藏的其它平台人工价按整份配置原样提交。
    await wrapper.get(byId(`pricing-row-model-${draft}`)).setValue('qwen3.8-max')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    expect(updateCnyOfficialConfig).toHaveBeenCalledWith({
      ...defaultConfig(), revision: 'r1', manual_overrides: {
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 },
        'qwen3.8-max': { input: 4, output: 16 }
      }
    })

    // 「全部平台」保留自由输入，跨平台新增仍是正控。
    await wrapper.get(byId('pricing-platform-filter')).setValue('')
    await wrapper.get(byId('pricing-add-row')).trigger('click')
    const freeDraft = rowSuffix(wrapper, 3)
    await wrapper.get(byId(`pricing-row-model-${freeDraft}`)).setValue('new-vendor/new-model')
    await wrapper.get(byId(`pricing-row-input-${freeDraft}`)).setValue('1')
    await wrapper.get(byId(`pricing-row-output-${freeDraft}`)).setValue('2')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(2)
    const secondPayload = updateCnyOfficialConfig.mock.calls[1][0] as { manual_overrides: Record<string, unknown> }
    expect(secondPayload.manual_overrides['new-vendor/new-model']).toEqual({ input: 1, output: 2 })
    wrapper.unmount()
  })

  it('blocks a hidden cross-platform price edit, keeps the draft, and only submits it back on its own platform', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    updateCnyOfficialConfig.mockImplementation(async (payload) => normalizeCnyOfficialConfig({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady({
      ...defaultConfig({
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 }
      }),
      revision: 'r1',
      active_revision: 'r1'
    })

    // 全部平台下展开 Kimi 行，把输入价从 4 改成 9（草稿尚未保存）。
    const kimi = rowSuffix(wrapper)
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-model-${kimi}`)).element.value).toBe('kimi-k2.5')
    await wrapper.get(byId(`pricing-row-toggle-${kimi}`)).trigger('click')
    await wrapper.get(byId(`pricing-row-input-${kimi}`)).setValue('9')

    // 切到 Qwen：Kimi 行被隐藏，但不能借 Qwen 的保存把隐藏行新价一起提交。
    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    expect(wrapper.find(byId(`pricing-row-model-${kimi}`)).exists()).toBe(false)
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.get(byId('pricing-save-error')).text()).toContain('其它平台还有未保存的修改')
    expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(true)

    // 草稿保留：切回 Kimi 仍是 9；此时保存才带上新价，Qwen 原值按整份配置原样提交。
    await wrapper.get(byId('pricing-platform-filter')).setValue('kimi')
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-input-${kimi}`)).element.value).toBe('9')
    expect(wrapper.get(`[data-testid="pricing-row-${kimi}"]`).attributes('data-expanded')).toBe('true')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    expect(updateCnyOfficialConfig.mock.calls[0][0]).toMatchObject({
      manual_overrides: {
        'kimi-k2.5': { input: 9, output: 16, cache_read: 0.4 },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 }
      }
    })
    wrapper.unmount()
  })

  it('submits unchanged other-platform manual prices as-is while the platform filter is active', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    updateCnyOfficialConfig.mockImplementation(async (payload) => normalizeCnyOfficialConfig({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady({
      ...defaultConfig({
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 }
      }),
      revision: 'r1',
      active_revision: 'r1'
    })

    // 不改任何值，只筛 Qwen 直接保存：隐藏的 Kimi 人工价必须原样留在载荷里。
    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    expect(updateCnyOfficialConfig.mock.calls[0][0]).toMatchObject({
      manual_overrides: {
        'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 }
      }
    })
    wrapper.unmount()
  })

  it('blocks a hidden manual row whose explicit null was cleared, and keeps the clear for its own platform', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    updateCnyOfficialConfig.mockImplementation(async (payload) => normalizeCnyOfficialConfig({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady(normalizeCnyOfficialConfig({
      ...defaultConfig({ 'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 } }),
      manual_overrides: {
        'kimi-k2.5': { input: 4, output: 16, cache_write_1h: null },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 }
      },
      revision: 'r1',
      active_revision: 'r1'
    }))

    // 展开 Kimi 行：1h 缓存写是显式 null（未知 / 不适用），输入框为空。
    const kimi = rowSuffix(wrapper)
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-model-${kimi}`)).element.value).toBe('kimi-k2.5')
    await wrapper.get(byId(`pricing-row-toggle-${kimi}`)).trigger('click')
    const rate = wrapper.get<HTMLInputElement>(byId(`pricing-row-cache_write_1h-${kimi}`))
    expect(rate.element.value).toBe('')
    expect(rate.attributes('placeholder')).toBe('未知或不适用')

    // 输入 1 再清空：草稿从此以「键缺席」表达有意清除 —— 但只改可编辑基线，
    // 已保存快照里的显式 null 不能被改写，否则隐藏行会被误判成未修改。
    await rate.setValue('1')
    await rate.setValue('')

    // Qwen 筛选下保存：隐藏的 Kimi 行确实改过，必须 0 次 PUT，且草稿可恢复。
    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    expect(wrapper.find(byId(`pricing-row-model-${kimi}`)).exists()).toBe(false)
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.get(byId('pricing-save-error')).text()).toContain('其它平台还有未保存的修改')
    expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(true)

    // 切回 Kimi：清空草稿仍在、行仍展开；此时保存才允许有意清除该字段（键缺席）。
    await wrapper.get(byId('pricing-platform-filter')).setValue('kimi')
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-cache_write_1h-${kimi}`)).element.value).toBe('')
    expect(wrapper.get(`[data-testid="pricing-row-${kimi}"]`).attributes('data-expanded')).toBe('true')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    const manual = updateCnyOfficialConfig.mock.calls[0][0].manual_overrides
    expect(manual['kimi-k2.5']).not.toHaveProperty('cache_write_1h')
    expect(manual['kimi-k2.5']).toEqual({ input: 4, output: 16 })
    expect(manual['qwen3.6-plus']).toEqual({ input: 2, output: 12, cache_read: 0.2 })
    wrapper.unmount()
  })

  it('submits an untouched explicit null as null while another platform is saved', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote },
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    updateCnyOfficialConfig.mockImplementation(async (payload) => normalizeCnyOfficialConfig({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady(normalizeCnyOfficialConfig({
      ...defaultConfig({ 'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 } }),
      manual_overrides: {
        'kimi-k2.5': { input: 4, output: 16, cache_write_1h: null },
        'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 }
      },
      revision: 'r1',
      active_revision: 'r1'
    }))

    // 不改任何值，只筛 Qwen 保存：Kimi 的显式 null 必须原样保留为 null，不能变成缺键。
    await wrapper.get(byId('pricing-platform-filter')).setValue('qwen')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    const manual = updateCnyOfficialConfig.mock.calls[0][0].manual_overrides
    expect(manual['kimi-k2.5']).toHaveProperty('cache_write_1h', null)
    expect(manual['kimi-k2.5']).toEqual({ input: 4, output: 16, cache_write_1h: null })
    expect(manual['qwen3.6-plus']).toEqual({ input: 2, output: 12, cache_read: 0.2 })
    wrapper.unmount()
  })

  it('keeps the selected platform and model when a refresh moves a manual price to automatic', async () => {
    const qwenQuote = {
      model: 'qwen3.6-plus', provider: 'alibaba', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 12e-6 },
      source_url: 'https://help.aliyun.com/zh/model-studio/model-pricing.md', evidence: 'sha256:qwen', verified_at: '2026-11-30T00:00:00Z'
    }
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    // 初始：Qwen 只有人工价（状态里没有该型号），Kimi 有自动价。
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    const wrapper = await mountReady({
      ...defaultConfig({ 'qwen3.6-plus': { input: 2, output: 12, cache_read: 0.2 } }),
      revision: 'r1',
      active_revision: 'r1'
    })

    const select = wrapper.get<HTMLSelectElement>(byId('pricing-platform-filter'))
    expect(Array.from(select.element.options).map((option) => option.text)).toEqual(['全部平台', 'Kimi', 'Qwen'])
    await select.setValue('qwen')
    await wrapper.get(byId('pricing-inspect-model')).setValue('qwen3.6-plus')

    // 刷新：新配置撤下人工价，新状态给同一型号返回 alibaba 自动价 —— 型号仍然存在。
    getCnyOfficialConfig.mockResolvedValue({
      ...defaultConfig({ 'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 } }),
      revision: 'r2',
      active_revision: 'r2'
    })
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r2', models: {
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote },
      'qwen3.6-plus': { mode: 'auto', auto: qwenQuote, effective: qwenQuote }
    } } })
    await wrapper.get(`${byId('pricing-revisions')} button`).trigger('click')
    await flushPromises()

    // 以刷新后的最终数据判断：平台和型号都还在，选择不能被清掉，报价切到自动价。
    expect(select.element.value).toBe('qwen')
    expect(select.element.selectedIndex).toBeGreaterThan(0)
    expect(wrapper.get<HTMLInputElement>(byId('pricing-inspect-model')).element.value).toBe('qwen3.6-plus')
    expect(wrapper.get(byId('pricing-quote-auto')).text()).toContain('2 CNY / 百万 tokens')
    expect(wrapper.find(byId('pricing-manual-platform-empty')).exists()).toBe(true)
    expect(wrapper.find(byId('pricing-model-outside-platform')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps the platform filter, input and manual rows consistent when the status refresh fails after a successful config read', async () => {
    const kimiQuote = {
      model: 'kimi-k2.5', provider: 'moonshotai', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 4e-6, output_cost_per_token: 16e-6 },
      source_url: 'https://platform.moonshot.cn/docs/pricing', evidence: 'sha256:kimi', verified_at: '2026-11-30T00:00:00Z'
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { active_revision: 'r1', models: {
      'kimi-k2.5': { mode: 'auto', auto: kimiQuote, effective: kimiQuote }
    } } })
    const wrapper = await mountReady({
      ...defaultConfig({ 'qwen-flash': { input: 1.7, output: 4.1, cache_read: 0.2 } }),
      revision: 'r1',
      active_revision: 'r1'
    })

    const select = wrapper.get<HTMLSelectElement>(byId('pricing-platform-filter'))
    expect(Array.from(select.element.options).map((option) => option.text)).toEqual(['全部平台', 'Kimi', 'Qwen'])
    await select.setValue('qwen')
    await wrapper.get(byId('pricing-inspect-model')).setValue('qwen-flash')

    // 刷新：配置读取成功且唯一的 Qwen 人工价已删除，紧随其后的状态读取回 503。
    getCnyOfficialConfig.mockResolvedValue({
      ...defaultConfig({ 'kimi-k2.5': { input: 4, output: 16, cache_read: 0.4 } }),
      revision: 'r2',
      active_revision: 'r2'
    })
    getStatus.mockRejectedValue(Object.assign(new Error('status unavailable'), { status: 503 }))
    await wrapper.get(`${byId('pricing-revisions')} button`).trigger('click')
    await flushPromises()

    // 状态错误保留；筛选、输入和可见人工行与新配置一致，下拉不停在 selectedIndex=-1。
    expect(wrapper.text()).toContain('status unavailable')
    expect(Array.from(select.element.options).map((option) => option.text)).toEqual(['全部平台', 'Kimi'])
    expect(select.element.selectedIndex).toBe(0)
    expect(select.element.value).toBe('')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-inspect-model')).element.value).toBe('')
    expect(wrapper.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').map((input) => input.element.value))
      .toEqual(['kimi-k2.5'])
    expect(wrapper.find(byId('pricing-model-outside-platform')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a dated original-currency quote with its absolute window conditions', async () => {
    const quote = {
      model, provider: 'fixture vendor', currency: 'CNY', billing_mode: 'token',
      rates: { input_cost_per_token: 2e-6, output_cost_per_token: 3e-6 },
      source_url: 'https://example.com/tariff', evidence: 'fixture-sheet', verified_at: '2026-11-21T05:20:00Z',
      windows: [{ start: '09:00', end: '13:00', timezone: 'Asia/Shanghai', weekdays: [1, 3, 5], exclude_cn_holidays: true,
        rates: { input_cost_per_token: 9e-6, cache_creation_input_token_cost_30m: 0, cache_creation_input_token_cost_12h: 13e-6 } }]
    }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: { models: { [model]: { mode: 'auto', auto: quote, effective: quote } } } })
    const wrapper = await mountReady(persisted)
    const card = wrapper.get(byId('pricing-quote-auto'))
    expect(card.get('time').attributes('datetime')).toBe(quote.verified_at)
    const window = card.findAll('dl').at(-1)!
    for (const value of ['09:00–13:00 (Asia/Shanghai)', '周一', '周三', '周五', '9 CNY / 百万 tokens', '0 CNY / 百万 tokens', '13 CNY / 百万 tokens']) {
      expect(window.text()).toContain(value)
    }
    expect(window.text()).toMatch(/节假日/)
    const effective = wrapper.get(byId('pricing-quote-effective'))
    expect(effective.text()).toContain('不代表实际采购成本')
    expect(effective.get(byId('pricing-current-price')).text()).toContain('服务暂未返回当前时段价格')
    expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('fills only the matching DeepSeek draft and keeps it if the service ignores the windows', async () => {
    const eligible = 'deepseek-v4.1-flash-1214'
    const unrelated = 'deepseek-v4.1-flash-abliterated'
    const saved = {
      ...persisted, manual_overrides: {
        [eligible]: { input: 1, output: 4, cache_read: 0 },
        [unrelated]: { input: 3, output: 5, cache_read: 0 },
      },
    }
    const wrapper = await mountReady(saved)
    const id = rowSuffix(wrapper)
    const other = rowSuffix(wrapper, 1)
    await wrapper.get(byId('pricing-row-toggle-' + id)).trigger('click')
    expect(wrapper.find(byId('pricing-time-preset-' + other)).exists()).toBe(false)
    await wrapper.get(byId('pricing-time-preset-' + id)).trigger('click')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-time-timezone-' + id)).element.value).toBe('Asia/Shanghai')
    expect(wrapper.get(byId('pricing-time-day-' + id + '-0-1')).attributes('aria-pressed')).toBe('true')
    expect(wrapper.get(byId('pricing-time-day-' + id + '-0-0')).attributes('aria-pressed')).toBe('false')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-time-holidays-' + id + '-0')).element.checked).toBe(true)
    expect(wrapper.get(byId('pricing-row-time-badge-' + id)).text()).toContain('2 个调价时段')
    updateCnyOfficialConfig.mockResolvedValue({ ...saved, revision: 'r2' })
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    const expectedWindows = [
      { timezone: 'Asia/Shanghai', weekdays: [1, 2, 3, 4, 5], start: '09:00', end: '12:00', exclude_cn_holidays: true, multiplier: 2 },
      { timezone: 'Asia/Shanghai', weekdays: [1, 2, 3, 4, 5], start: '14:00', end: '18:00', exclude_cn_holidays: true, multiplier: 2 },
    ]
    expect(updateCnyOfficialConfig.mock.calls[0][0].manual_overrides).toEqual({
      [eligible]: { ...saved.manual_overrides[eligible], time_windows: expectedWindows },
      [unrelated]: saved.manual_overrides[unrelated],
    })
    expect(wrapper.get(byId('pricing-save-error')).text()).toContain('草稿已保留')
    expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(true)
    expect(wrapper.get<HTMLInputElement>(byId('pricing-time-end-' + rowSuffix(wrapper) + '-1')).element.value).toBe('18:00')
    expect(showSuccess).not.toHaveBeenCalled()
    updateCnyOfficialConfig.mockResolvedValue({
      ...saved, revision: 'r3', manual_overrides: {
        ...saved.manual_overrides, [eligible]: { ...saved.manual_overrides[eligible], time_windows: expectedWindows },
      },
    })
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig.mock.calls[1][0].revision).toBe('r2')
    expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps a non-Beijing overnight rule when saving other rows and sends an explicit clear', async () => {
    const other = 'z-model'
    const windows = [{ timezone: 'America/New_York', weekdays: [6], start: '23:30', end: '01:00', multiplier: 0.5 }]
    const saved = {
      ...persisted, manual_overrides: {
        [model]: { ...persisted.manual_overrides[model], time_windows: windows },
        [other]: { input: 3, output: 5 },
      },
    }
    const wrapper = await mountReady(saved)
    const id = rowSuffix(wrapper)
    await wrapper.get(byId('pricing-row-toggle-' + id)).trigger('click')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-time-timezone-' + id)).element.value).toBe('America/New_York')
    const quote = wrapper.get(byId('pricing-quote-manual'))
    expect(quote.text()).toContain('23:30–01:00 (America/New_York)')
    expect(quote.text()).toContain('跨午夜')
    expect(quote.text()).toContain('×0.5')
    expect(quote.findAll('dl').at(-1)?.text()).toContain('0.5 站内单位 / 百万 tokens')
    expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(false)
    await wrapper.get(byId('pricing-row-input-' + rowSuffix(wrapper, 1))).setValue('9')
    const updated = { ...saved, manual_overrides: { ...saved.manual_overrides, [other]: { input: 9, output: 5 } } }
    updateCnyOfficialConfig.mockResolvedValue(updated)
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig.mock.calls[0][0].manual_overrides).toEqual(updated.manual_overrides)

    const newId = rowSuffix(wrapper)
    await wrapper.get(byId('pricing-row-toggle-' + newId)).trigger('click')
    expect(wrapper.get<HTMLInputElement>(byId('pricing-time-multiplier-' + newId + '-0')).element.value).toBe('0.5')
    await wrapper.get(byId('pricing-time-remove-' + newId + '-0')).trigger('click')
    updateCnyOfficialConfig.mockResolvedValue({
      ...updated, manual_overrides: { ...updated.manual_overrides, [model]: persisted.manual_overrides[model] },
    })
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig.mock.calls[1][0].manual_overrides[model]).toEqual({ ...persisted.manual_overrides[model], time_windows: [] })
    expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(false)
    wrapper.unmount()
  })

  it('checks overnight overlap and allows adjacent windows ending at 24:00', async () => {
    const windows = [{ timezone: 'UTC', weekdays: [6], start: '23:00', end: '01:00', multiplier: 2 }]
    const saved = { ...persisted, manual_overrides: { [model]: { ...persisted.manual_overrides[model], time_windows: windows } } }
    const wrapper = await mountReady(saved)
    const id = rowSuffix(wrapper)
    await wrapper.get(byId('pricing-row-toggle-' + id)).trigger('click')
    await wrapper.get(byId('pricing-time-add-' + id)).trigger('click')
    await wrapper.get(byId('pricing-time-day-' + id + '-1-0')).trigger('click')
    await wrapper.get(byId('pricing-time-start-' + id + '-1')).setValue('00:30')
    await wrapper.get(byId('pricing-time-end-' + id + '-1')).setValue('24:00')
    await wrapper.get(byId('pricing-save')).trigger('click')
    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.get(byId('pricing-time-error-' + id)).text()).toContain('重叠')

    await wrapper.get(byId('pricing-time-start-' + id + '-1')).setValue('01:00')
    await wrapper.get(byId('pricing-row-long_context_threshold-' + id)).setValue('32000')
    await wrapper.get(byId('pricing-row-long_context_input_multiplier-' + id)).setValue('2')
    await wrapper.get(byId('pricing-save')).trigger('click')
    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    expect(wrapper.get(byId('pricing-time-error-' + id)).text()).toContain('长上下文')

    await wrapper.get(byId('pricing-row-long_context_input_multiplier-' + id)).setValue('')
    const adjacent = { timezone: 'UTC', weekdays: [0], start: '01:00', end: '24:00', multiplier: 1 }
    updateCnyOfficialConfig.mockResolvedValue({ ...saved, manual_overrides: { [model]: { ...saved.manual_overrides[model], time_windows: [...windows, adjacent] } } })
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig.mock.calls[0][0].manual_overrides[model].time_windows).toEqual([...windows, adjacent])
    wrapper.unmount()
  })

  it('refreshes current prices at a boundary without reloading an unsaved draft', async () => {
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    vi.setSystemTime(new Date('2026-12-28T01:00:00Z'))
    const quote = {
      model, provider: 'test', currency: 'CNY', billing_mode: 'token', rates: { input_cost_per_token: 2e-6 },
      windows: [{ timezone: 'Asia/Shanghai', start: '09:00', end: '12:00', rates: { input_cost_per_token: 9e-6 } }],
    }
    const models = { [model]: { mode: 'auto', auto: quote, effective: quote } }
    const validUntil = '2026-12-28T01:00:01Z'
    getStatus.mockResolvedValueOnce({ enabled: true, pricing_v2: {
      models, evaluated_at: '2026-12-28T01:00:00Z',
      current_prices: { [model]: { window_index: 0, rates: { input_cost_per_token: 11e-6 }, valid_until: validUntil } },
    } }).mockImplementationOnce(() => new Promise(resolve => window.setTimeout(() => resolve({ enabled: true, pricing_v2: {
      models, evaluated_at: validUntil,
      current_prices: { [model]: { window_index: -1, rates: { input_cost_per_token: 2e-6 } } },
    } }), 300)))
    const wrapper = await mountReady(persisted)
    try {
      const effective = wrapper.get(byId('pricing-quote-effective'))
      const current = effective.get(byId('pricing-current-price'))
      expect(current.text()).toContain('11 CNY / 百万 tokens')
      expect(current.get(byId('pricing-current-period')).text()).toContain('09:00–12:00 (Asia/Shanghai)')
      expect(current.get(byId('pricing-current-valid-until')).attributes('datetime')).toBe(validUntil)
      expect(effective.get(byId('pricing-current-window-active')).element.parentElement?.textContent).toContain('09:00–12:00')
      const id = rowSuffix(wrapper)
      await wrapper.get(byId('pricing-row-toggle-' + id)).trigger('click')
      await wrapper.get(byId('pricing-time-add-' + id)).trigger('click')
      await wrapper.get(byId('pricing-time-start-' + id + '-0')).setValue('15:00')

      await vi.advanceTimersByTimeAsync(999)
      expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(true)
      expect(getStatus).toHaveBeenCalledTimes(1)
      await vi.advanceTimersByTimeAsync(1)
      expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(false)
      expect(current.text()).toContain('上次核算的时段价格')
      expect(getStatus).toHaveBeenCalledTimes(2)
      await vi.advanceTimersByTimeAsync(300)
      expect(getCnyOfficialConfig).toHaveBeenCalledTimes(1)
      expect(current.get(byId('pricing-current-period')).text()).toContain('基础价')
      expect(current.text()).toContain('2 CNY / 百万 tokens')
      expect(effective.get(byId('pricing-current-window-active')).element.parentElement?.textContent).toContain('基础价')
      expect(wrapper.get<HTMLInputElement>(byId('pricing-time-start-' + id + '-0')).element.value).toBe('15:00')
      expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(true)
    } finally {
      wrapper.unmount()
      vi.useRealTimers()
    }
  })

  it('marks a response received after the boundary as stale and paces retries', async () => {
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    // The browser clock is an hour behind the server. Only elapsed time matters.
    vi.setSystemTime(new Date('2026-12-28T02:59:59.800Z'))
    const quote = {
      model, provider: 'test', currency: 'CNY', billing_mode: 'token', rates: { input_cost_per_token: 2e-6 },
      windows: [{ timezone: 'Asia/Shanghai', start: '09:00', end: '12:00', rates: { input_cost_per_token: 9e-6 } }],
    }
    const models = { [model]: { mode: 'auto', effective: quote } }
    const expired = { enabled: true, pricing_v2: {
      models, evaluated_at: '2026-12-28T03:59:59.800Z',
      current_prices: { [model]: { window_index: 0, rates: { input_cost_per_token: 9e-6 }, valid_until: '2026-12-28T04:00:00Z' } },
    } }
    getStatus.mockImplementationOnce(() => new Promise(resolve => window.setTimeout(() => resolve(expired), 500)))
      .mockResolvedValueOnce(expired)
      .mockResolvedValue({ enabled: true, pricing_v2: {
        models, evaluated_at: '2026-12-28T04:00:10.300Z',
        current_prices: { [model]: { window_index: -1, rates: { input_cost_per_token: 2e-6 }, valid_until: '2026-12-29T01:00:00Z' } },
      } })
    const wrapper = await mountReady(persisted)
    try {
      await vi.advanceTimersByTimeAsync(500)
      const effective = wrapper.get(byId('pricing-quote-effective'))
      expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(false)
      expect(effective.get(byId('pricing-current-price')).text()).toContain('上次核算的时段价格')
      expect(getStatus).toHaveBeenCalledTimes(1)

      await vi.advanceTimersByTimeAsync(5000)
      expect(getStatus).toHaveBeenCalledTimes(2)
      expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(false)
      await vi.advanceTimersByTimeAsync(5000)
      expect(getStatus).toHaveBeenCalledTimes(3)
      expect(effective.get(byId('pricing-current-window-active')).element.parentElement?.textContent).toContain('基础价')
    } finally {
      wrapper.unmount()
      vi.useRealTimers()
    }
  })

  it('rechecks an all-day window without changing an unsaved draft', async () => {
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    const quote = {
      model, provider: 'test', currency: 'CNY', billing_mode: 'token', rates: { input_cost_per_token: 2e-6 },
      windows: [{ timezone: 'Asia/Shanghai', start: '00:00', end: '24:00', rates: { input_cost_per_token: 9e-6 } }],
    }
    const models = { [model]: { mode: 'auto', effective: quote } }
    getStatus.mockResolvedValue({ enabled: true, pricing_v2: {
      models, evaluated_at: '2026-12-28T01:00:00Z',
      current_prices: { [model]: { window_index: 0, rates: { input_cost_per_token: 9e-6 } } },
    } })
    const wrapper = await mountReady(persisted)
    try {
      const effective = wrapper.get(byId('pricing-quote-effective'))
      expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(true)
      const input = wrapper.get<HTMLInputElement>(byId(`pricing-row-input-${rowSuffix(wrapper)}`))
      await input.setValue('9')

      await vi.advanceTimersByTimeAsync(5 * 60_000 - 1)
      expect(getStatus).toHaveBeenCalledTimes(1)
      await vi.advanceTimersByTimeAsync(1)
      expect(getStatus).toHaveBeenCalledTimes(2)
      expect(getCnyOfficialConfig).toHaveBeenCalledTimes(1)
      expect(effective.find(byId('pricing-current-window-active')).exists()).toBe(true)
      expect(input.element.value).toBe('9')
      expect(wrapper.find(byId('pricing-source-dirty')).exists()).toBe(true)
    } finally {
      wrapper.unmount()
      vi.useRealTimers()
    }
  })

  const exportPath = process.env.PLAZA_ADMIN_PAYLOAD_OUT
  const responsePath = process.env.PLAZA_ADMIN_READBACK
  it.runIf(!!exportPath || !!responsePath)('bridges edited controls to the disposable HTTP publication test', async () => {
    if (responsePath) {
      const { data } = JSON.parse(readFileSync(responsePath, 'utf8'))
      const reopened = await mountReady(normalizeCnyOfficialConfig(data))
      const row = reopened.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').find(input => input.element.value === 'fixture-manual')!
      const suffix = row.attributes('data-testid')!.replace('pricing-row-model-', '')
      await reopened.get(byId(`pricing-row-toggle-${suffix}`)).trigger('click')
      for (const [key, value] of Object.entries({ input: '2', output: '11', cache_write: '4', cache_write_1h: '', cache_write_30m: '0', cache_write_12h: '13' })) {
        expect(reopened.get<HTMLInputElement>(byId(`pricing-row-${key}-${suffix}`)).element.value).toBe(value)
      }
      reopened.unmount()
      return
    }
    updateCnyOfficialConfig.mockResolvedValue(persisted)
    const wrapper = await mountReady({ ...defaultConfig(), revision: 'r1' })
    for (const [name, mode, fields] of [
      ['fixture-manual', 'token', { input: '2', output: '11', cache_read: '0.5', cache_write: '4', cache_write_30m: '0', cache_write_12h: '13' }],
      ['fixture-request', 'per_request', { per_request_price: '0' }],
      ['fixture-second', 'per_second', { per_second_price: '0.375' }],
      ['fixture-image', 'per_image', { image_output_per_image: '2.125' }]
    ] as const) {
      await wrapper.get(byId('pricing-add-row')).trigger('click')
      const suffix = rowSuffix(wrapper, wrapper.findAll('[data-testid^="pricing-row-model-"]').length - 1)
      await wrapper.get(byId(`pricing-row-model-${suffix}`)).setValue(name)
      await wrapper.get(byId(`pricing-row-mode-${suffix}`)).setValue(mode)
      for (const [field, value] of Object.entries(fields)) await wrapper.get(byId(`pricing-row-${field}-${suffix}`)).setValue(value)
    }
    await wrapper.get(byId('pricing-save')).trigger('click')
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    writeFileSync(exportPath!, JSON.stringify(updateCnyOfficialConfig.mock.calls[0][0]), { mode: 0o600 })
    wrapper.unmount()
  })

  describe('deleting a saved custom price', () => {
    beforeEach(() => { vi.spyOn(window, 'confirm').mockReturnValue(true) })
    afterEach(() => { vi.mocked(window.confirm).mockRestore() })

    it('keeps restore and delete in one ordered group when the saved row wraps', async () => {
      const wrapper = await mountReady(persisted)
      const id = rowSuffix(wrapper)
      const header = wrapper.get(byId(`pricing-row-toggle-${id}`)).element.parentElement
      const actions = wrapper.get(byId(`pricing-restore-row-${id}`)).element.parentElement!

      expect(Array.from(actions.children, el => el.getAttribute('data-testid'))).toEqual([
        `pricing-restore-row-${id}`,
        `pricing-delete-row-${id}`
      ])
      expect(actions.parentElement).toBe(header)
      wrapper.unmount()
    })

    it('confirms the model and submits only its explicit deletion at the current revision', async () => {
      const keep = { 'z-keep': { billing_mode: 'per_request' as const, per_request_price: 0 } }
      const wrapper = await mountReady({ ...persisted, manual_overrides: { ...persisted.manual_overrides, ...keep } })
      updateCnyOfficialConfig.mockResolvedValue({ ...persisted, manual_overrides: keep, revision: 'r2', active_revision: 'r2' })
      const id = rowSuffix(wrapper)
      expect(wrapper.get(byId(`pricing-restore-row-${id}`)).text()).toBe('恢复自动价')
      const button = wrapper.find(byId(`pricing-delete-row-${id}`))
      expect(button.exists()).toBe(true)
      expect(button.attributes('aria-label')).toBe('删除自定义价表')
      await button.trigger('click')
      await flushPromises()
      expect(window.confirm).toHaveBeenCalledWith(`删除 ${model} 的自定义价表？保存后该模型不再有手工价。`)
      expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
      expect(updateCnyOfficialConfig).toHaveBeenCalledWith({ ...defaultConfig(), manual_overrides: keep, revision: 'r1', deleted_overrides: [model] })
      expect(wrapper.findAll<HTMLInputElement>('input[data-testid^="pricing-row-model-"]').map(el => el.element.value)).toEqual(['z-keep'])
      expect(wrapper.get(byId('pricing-revisions')).text()).toContain('r2')
      wrapper.unmount()
    })

    it('keeps the saved row without a request when confirmation is cancelled', async () => {
      vi.mocked(window.confirm).mockReturnValue(false)
      const wrapper = await mountReady(persisted)
      const id = rowSuffix(wrapper)
      await wrapper.get(byId(`pricing-delete-row-${id}`)).trigger('click')
      expect(window.confirm).toHaveBeenCalledTimes(1)
      expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
      expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-model-${id}`)).element.value).toBe(model)
      wrapper.unmount()
    })

    it('disables deletion while dirty and keeps draft removal local', async () => {
      const wrapper = await mountReady(persisted)
      const id = rowSuffix(wrapper)
      const button = wrapper.get<HTMLButtonElement>(byId(`pricing-delete-row-${id}`))
      await wrapper.get(byId('pricing-add-row')).trigger('click')
      const draft = rowSuffix(wrapper, 1)
      expect(button.element.disabled).toBe(true)
      expect(button.attributes('title')).toBe('请先保存或撤销其他草稿。')
      expect(wrapper.find(byId(`pricing-remove-row-${id}`)).exists()).toBe(false)
      expect(wrapper.find(byId(`pricing-delete-row-${draft}`)).exists()).toBe(false)
      expect(wrapper.find(byId(`pricing-restore-row-${draft}`)).exists()).toBe(false)
      await button.trigger('click')
      await wrapper.get(byId(`pricing-remove-row-${draft}`)).trigger('click')
      expect(button.element.disabled).toBe(false)
      expect(window.confirm).not.toHaveBeenCalled()
      expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
      wrapper.unmount()
    })

    it('blocks repeat deletion while saving and shows a validation error on the saved row', async () => {
      const message = `${model} 同时出现在 manual_overrides 和 deleted_overrides`
      let rejectUpdate!: (reason: unknown) => void
      updateCnyOfficialConfig.mockReturnValueOnce(new Promise((_, reject) => { rejectUpdate = reject }))
      const wrapper = await mountReady(persisted)
      const button = wrapper.get<HTMLButtonElement>(byId(`pricing-delete-row-${rowSuffix(wrapper)}`))
      await button.trigger('click')
      expect(button.element.disabled).toBe(true)
      await button.trigger('click')
      expect(window.confirm).toHaveBeenCalledTimes(1)
      expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
      rejectUpdate({ status: 400, message })
      await flushPromises()
      expect(wrapper.get(byId('pricing-save-error')).text()).toContain(message)
      expect(wrapper.find(byId('pricing-revision-conflict')).exists()).toBe(false)
      expect(button.element.disabled).toBe(false)
      wrapper.unmount()
    })

    it('locks deletion when the server reports a stale revision', async () => {
      updateCnyOfficialConfig.mockRejectedValueOnce({ status: 409, message: '价格修订已变更，请重新读取后保存' })
      const wrapper = await mountReady(persisted)
      const button = wrapper.get<HTMLButtonElement>(byId(`pricing-delete-row-${rowSuffix(wrapper)}`))
      await button.trigger('click')
      await flushPromises()
      expect(wrapper.get(byId('pricing-revision-conflict')).text()).toContain('请重新读取后保存')
      expect(button.element.disabled).toBe(true)
      wrapper.unmount()
    })
  })

  it('keeps manual on failed restore and removes only that model on a revisioned retry', async () => {
    const other = { input: 8, output: 9, cache_read: 0 }
    const config = { ...persisted, manual_overrides: { ...persisted.manual_overrides, 'another/model': other } }
    updateCnyOfficialConfig.mockRejectedValueOnce({ status: 409, message: '价格修订已变更，请重新读取后保存: no trusted price: missing cache_write_12h' })
      .mockImplementationOnce(async (payload) => ({ ...payload, revision: 'r2', active_revision: 'r2' }))
    const wrapper = await mountReady(config)
    const restore = wrapper.get(byId(`pricing-restore-row-${rowSuffix(wrapper, 1)}`))
    await restore.trigger('click')
    await flushPromises()
    expect(wrapper.get(byId('pricing-save-error')).text()).toContain('missing cache_write_12h')
    expect(wrapper.findAll('input[data-testid^="pricing-row-model-"]')).toHaveLength(2)
    recordDom('restore refused', wrapper, [byId('pricing-save-error')])
    await restore.trigger('click')
    await flushPromises()
    expect(updateCnyOfficialConfig.mock.calls[1][0]).toEqual({ ...defaultConfig({ 'another/model': other }), revision: 'r1' })
    expect(wrapper.findAll('input[data-testid^="pricing-row-model-"]')).toHaveLength(1)
    wrapper.unmount()
  })

  it('will not restore a saved override while another draft is unsaved', async () => {
    const wrapper = await mountReady(persisted)
    await wrapper.get(byId('pricing-add-row')).trigger('click')
    const restore = wrapper.get(byId('pricing-restore-row-1'))
    expect(restore.attributes('disabled')).toBeDefined()
    await restore.trigger('click')
    expect(updateCnyOfficialConfig).not.toHaveBeenCalled()
    await wrapper.get(byId('pricing-discard-draft')).trigger('click')
    expect(wrapper.findAll('input[data-testid^="pricing-row-model-"]')).toHaveLength(1)
    expect(wrapper.get('[data-testid^="pricing-restore-row-"]').attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('keeps the draft on conflict and requires explicit reload', async () => {
    updateCnyOfficialConfig.mockRejectedValueOnce({ status: 409, message: '价格修订已变更，请重新读取后保存' })
    const wrapper = await mountReady(persisted)
    const suffix = rowSuffix(wrapper)
    await wrapper.get(byId(`pricing-row-output-${suffix}`)).setValue('9')
    await wrapper.get(byId('pricing-save')).trigger('click')
    await flushPromises()
    expect(wrapper.get(byId('pricing-revision-conflict')).text()).toContain('请重新读取后保存')
    expect(wrapper.get<HTMLInputElement>(byId(`pricing-row-output-${suffix}`)).element.value).toBe('9')
    expect(wrapper.get(byId('pricing-save')).attributes('disabled')).toBeDefined()
    recordDom('revision conflict', wrapper, [byId('pricing-revision-conflict')])
    getCnyOfficialConfig.mockResolvedValue({ ...persisted, revision: 'r2' })
    await wrapper.get(byId('pricing-conflict-reload')).trigger('click')
    await flushPromises()
    expect(wrapper.get(byId('pricing-revisions')).text()).toContain('r2')
    expect(updateCnyOfficialConfig).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })
})

describe('立即同步（指定模型 / 站内全部模型）', () => {
  beforeEach(() => {
    listHistory.mockReset().mockResolvedValue({ items: [], total: 0 })
    getStatus.mockReset().mockResolvedValue({
      enabled: true,
      site_models: ['MiniMax-M2.1', 'GLM-5.3-Prime', 'deepseek/deepseek-flash'],
      site_model_count: 3
    })
    getCnyOfficialConfig.mockReset()
    updateCnyOfficialConfig.mockReset()
    runPriceSync.mockReset()
    showError.mockReset()
    showSuccess.mockReset()
  })

  it('renders the panel with the site-model count from status', async () => {
    const wrapper = await mountReady()

    const panel = wrapper.get('[data-testid="pricing-manual-sync"]')
    expect(panel.text()).toContain('立即同步')
    // 计数来自 status.site_model_count，不是本地硬编码。
    expect(panel.text()).toContain('站内全部模型（3 个）')
    wrapper.unmount()
  })

  it('lets the operator pick models from the site candidates', async () => {
    runPriceSync.mockResolvedValue({
      revision: 'r7', changed: false, scope: 'models', model_count: 2, duration_ms: 99,
      results: [], totals: { added: 0, updated: 0, unchanged: 2, no_quote: 0, failed: 0 }
    })
    const wrapper = await mountReady()

    await wrapper.get('[data-testid="pricing-manual-sync-scope-models"]').setValue(true)
    expect(wrapper.get('[data-testid="pricing-manual-sync-candidates"]').text()).toContain('站内候选（3 个）')
    expect(wrapper.findAll('[data-testid^="pricing-manual-sync-candidate-"]')).toHaveLength(3)
    await wrapper.get('[data-testid="pricing-manual-sync-candidate-MiniMax-M2.1"]').trigger('change')
    await wrapper.get('[data-testid="pricing-manual-sync-candidate-GLM-5.3-Prime"]').trigger('change')
    await flushPromises()

    // 勾选两个后按钮可用，且提交的是勾选顺序下的原始写法。
    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()
    expect(runPriceSync).toHaveBeenCalledWith({ models: ['MiniMax-M2.1', 'GLM-5.3-Prime'] })

    // 取消勾选后只剩一个。
    await wrapper.get('[data-testid="pricing-manual-sync-candidate-GLM-5.3-Prime"]').trigger('change')
    await flushPromises()
    runPriceSync.mockClear()
    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()
    expect(runPriceSync).toHaveBeenCalledWith({ models: ['MiniMax-M2.1'] })
    wrapper.unmount()
  })

  it('runs a site-scope sync and renders one row per model with totals', async () => {
    runPriceSync.mockResolvedValue({
      revision: 'r7',
      changed: true,
      scope: 'site',
      model_count: 3,
      duration_ms: 3210,
      results: [
        { model: 'MiniMax-M2.1', status: 'updated', source: 'cny-official', currency: 'CNY', message: '' },
        { model: 'GLM-5.3-Prime', status: 'unchanged', source: 'models.dev', currency: 'USD', message: '' },
        { model: 'deepseek/deepseek-flash', status: 'no_quote', source: '', currency: '', message: '来源未提供该模型报价' }
      ],
      totals: { added: 0, updated: 1, unchanged: 1, no_quote: 1, failed: 0 }
    })
    const wrapper = await mountReady()

    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()

    // 载荷必须是 { scope: 'site' }，不能带 models。
    expect(runPriceSync).toHaveBeenCalledTimes(1)
    expect(runPriceSync).toHaveBeenCalledWith({ scope: 'site' })

    const report = wrapper.get('[data-testid="pricing-manual-sync-report"]')
    expect(report.text()).toContain('共 3 个模型，耗时 3210 ms')
    expect(report.text()).toContain('新增 0 · 更新 1 · 未变 1 · 无报价 1 · 失败 0')
    expect(wrapper.get('[data-testid="pricing-manual-sync-result-MiniMax-M2.1"]').text()).toContain('更新')
    // 模型名保持后端返回的原始大小写，不做任何折叠。
    expect(wrapper.find('[data-testid="pricing-manual-sync-result-minimax-m2.1"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="pricing-manual-sync-result-deepseek/deepseek-flash"]').text())
      .toContain('来源未提供该模型报价')

    // changed=true 时要重新读配置，否则下一次保存会被 CAS 判成冲突。
    expect(getCnyOfficialConfig).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('sends the selected models with case-insensitive de-duplication', async () => {
    runPriceSync.mockResolvedValue({
      revision: 'r7',
      changed: false,
      scope: 'models',
      model_count: 2,
      duration_ms: 120,
      results: [],
      totals: { added: 0, updated: 0, unchanged: 2, no_quote: 0, failed: 0 }
    })
    const wrapper = await mountReady()

    await wrapper.get('[data-testid="pricing-manual-sync-scope-models"]').setValue(true)
    // 自由输入：同一模型另一种大小写 + 换行分隔的第二个模型，只发去重后的首个写法。
    await wrapper.get('[data-testid="pricing-manual-sync-models"]').setValue('MiniMax-M2.1, minimax-m2.1' + String.fromCharCode(10) + 'GLM-5.3-Prime')
    await flushPromises()
    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()

    expect(runPriceSync).toHaveBeenCalledWith({ models: ['MiniMax-M2.1', 'GLM-5.3-Prime'] })
    // changed=false 时不重读配置，避免冲掉未保存草稿。
    expect(wrapper.get('[data-testid="pricing-manual-sync-report"]').text()).toContain('本轮价格无变化')
    wrapper.unmount()
  })

  it('disables the run button and blocks duplicates while a sync is in flight', async () => {
    let release: (value: unknown) => void = () => {}
    runPriceSync.mockReturnValue(new Promise((resolve) => { release = resolve }))
    const wrapper = await mountReady()

    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()

    const button = wrapper.get('[data-testid="pricing-manual-sync-run"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.text()).toContain('同步中')
    await button.trigger('click')
    expect(runPriceSync).toHaveBeenCalledTimes(1)

    release({ revision: 'r1', changed: false, scope: 'site', model_count: 3, duration_ms: 1, results: [], totals: { added: 0, updated: 0, unchanged: 3, no_quote: 0, failed: 0 } })
    await flushPromises()
    expect(wrapper.get('[data-testid="pricing-manual-sync-run"]').attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('shows the backend 409 message verbatim', async () => {
    runPriceSync.mockRejectedValueOnce({ status: 409, message: '价格同步正在进行，请稍后重试' })
    const wrapper = await mountReady()

    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="pricing-manual-sync-error"]').text()).toContain('价格同步正在进行，请稍后重试')
    wrapper.unmount()
  })

  // C2/C5：后端采集合法窗口 ≥ 50 秒，全局 30 秒默认超时会把正常慢响应画成
  // Network error。这里钉住三件事：同步请求有自己的更长超时、等待期间有明确提示、
  // 超时后错误可见（不是「无结果、无错误、无提示」）。
  it('uses a dedicated long timeout and shows a waiting hint', async () => {
    let release: ((value: unknown) => void) | undefined
    runPriceSync.mockReturnValue(new Promise((resolve) => {
      release = resolve
    }))
    const wrapper = await mountReady()

    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()

    // 等待提示必须在，且写出实际等待上限。
    const waiting = wrapper.get('[data-testid="pricing-manual-sync-waiting"]')
    expect(waiting.text()).toContain('150')

    release?.({
      revision: 'r7',
      changed: false,
      scope: 'site',
      model_count: 1,
      duration_ms: 10,
      results: [],
      totals: { added: 0, updated: 0, unchanged: 0, no_quote: 0, failed: 0 }
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="pricing-manual-sync-waiting"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps an unsaved manual draft when the sync publishes a new revision', async () => {
    runPriceSync.mockResolvedValue({
      revision: 'r7',
      changed: true,
      scope: 'site',
      model_count: 1,
      duration_ms: 10,
      results: [{ model: 'MiniMax-M2.1', status: 'updated', source: 'cny-official', currency: 'CNY', message: '' }],
      totals: { added: 0, updated: 1, unchanged: 0, no_quote: 0, failed: 0 }
    })
    const wrapper = await mountReady()

    // 运营正在编辑但还没保存：改动必须活过这次同步。
    await wrapper.get('[data-testid="pricing-add-row"]').trigger('click')
    await wrapper.get('[data-testid="pricing-row-model-1"]').setValue('Draft-Model')
    const callsBefore = getCnyOfficialConfig.mock.calls.length

    await wrapper.get('[data-testid="pricing-manual-sync-run"]').trigger('click')
    await flushPromises()

    // 草稿期间不重读配置（loadConfig 会整份重建 overrideRows → 静默丢草稿）。
    expect(getCnyOfficialConfig.mock.calls.length).toBe(callsBefore)
    expect(wrapper.get('[data-testid="pricing-manual-sync-draft-kept"]').text()).toContain('草稿已保留')
    expect((wrapper.get('[data-testid="pricing-row-model-1"]').element as HTMLInputElement).value)
      .toBe('Draft-Model')
    wrapper.unmount()
  })

  it('surfaces site_models_error instead of rendering an empty site', async () => {
    getStatus.mockResolvedValue({ enabled: true, site_models: [], site_model_count: 0, site_models_error: '渠道表读取失败' })
    const wrapper = await mountReady()

    expect(wrapper.get('[data-testid="pricing-manual-sync-site-error"]').text()).toContain('渠道表读取失败')
    wrapper.unmount()
  })

  it('does not paint an unreadable site list as zero models', async () => {
    getStatus.mockResolvedValue({ enabled: true, site_models: [], site_model_count: 0, site_models_error: '渠道表读取失败' })
    const wrapper = await mountReady()
    const siteScope = wrapper.get('[data-testid="pricing-manual-sync-scope-site"]').element.parentElement as HTMLElement

    // 读不到清单时不能出现「0 个」：那与真实空站无法区分。
    expect(siteScope.textContent ?? '').not.toContain('0 个')
    expect(siteScope.textContent ?? '').toContain('清单不可用')
    // 站内范围此时不可提交，但「指定模型」的自由输入必须仍可用。
    expect((wrapper.get('[data-testid="pricing-manual-sync-run"]').element as HTMLButtonElement).disabled).toBe(true)
    await wrapper.get('[data-testid="pricing-manual-sync-scope-models"]').setValue()
    wrapper.unmount()
  })

  it.each([
    { status: 503, message: '状态服务不可用' },
    new Error('Network error')
  ])('leaves manual entry available when status fails (%s)', async (error) => {
    getStatus.mockRejectedValueOnce(error)
    const wrapper = await mountReady()
    const siteScope = wrapper.get('[data-testid="pricing-manual-sync-scope-site"]').element.parentElement as HTMLElement
    expect(siteScope.textContent).toContain('清单不可用')
    expect(siteScope.textContent).not.toContain('0 个')
    expect(wrapper.get('[data-testid="pricing-manual-sync-site-error"]').text()).toContain(error.message)

    const button = wrapper.get<HTMLButtonElement>('[data-testid="pricing-manual-sync-run"]')
    expect(button.element.disabled).toBe(true)
    await wrapper.get('[data-testid="pricing-manual-sync-scope-models"]').setValue(true)
    expect(wrapper.get('[data-testid="pricing-manual-sync-candidates"]').text()).toContain('站内候选（清单不可用）')
    await wrapper.get('[data-testid="pricing-manual-sync-models"]').setValue('New-Model')
    expect(button.element.disabled).toBe(false)
    wrapper.unmount()
  })

  it('keeps the site count unknown when the status has no inventory fields', async () => {
    getStatus.mockResolvedValue({ enabled: true })
    const wrapper = await mountReady()
    const siteScope = wrapper.get('[data-testid="pricing-manual-sync-scope-site"]').element.parentElement as HTMLElement
    expect(siteScope.textContent).toContain('清单不可用')
    expect(siteScope.textContent).not.toContain('0 个')
    wrapper.unmount()
  })

  it('disables site sync after a failed status refresh and restores it on recovery', async () => {
    getStatus.mockResolvedValue({ enabled: true, site_models: ['MiniMax-M2.1'], site_model_count: 1 })
    const wrapper = await mountReady({ ...defaultConfig(), revision: 'r1' })
    const siteScope = wrapper.get('[data-testid="pricing-manual-sync-scope-site"]').element.parentElement as HTMLElement
    const button = wrapper.get<HTMLButtonElement>('[data-testid="pricing-manual-sync-run"]')
    const refresh = wrapper.get('[data-testid="pricing-revisions"] button')
    expect(siteScope.textContent).toContain('站内全部模型（1 个）')
    expect(button.element.disabled).toBe(false)

    getStatus.mockRejectedValueOnce(new Error('status unavailable'))
    await refresh.trigger('click')
    await flushPromises()
    expect(siteScope.textContent).toContain('清单不可用')
    expect(button.element.disabled).toBe(true)

    await refresh.trigger('click')
    await flushPromises()
    expect(siteScope.textContent).toContain('站内全部模型（1 个）')
    expect(button.element.disabled).toBe(false)
    expect(wrapper.find('[data-testid="pricing-manual-sync-site-error"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a real zero count only for a confirmed empty site', async () => {
    getStatus.mockResolvedValue({ enabled: true, site_models: [], site_model_count: 0 })
    const wrapper = await mountReady()
    const siteScope = wrapper.get('[data-testid="pricing-manual-sync-scope-site"]').element.parentElement as HTMLElement

    expect(siteScope.textContent ?? '').toContain('0 个')
    expect(siteScope.textContent ?? '').not.toContain('清单不可用')
    wrapper.unmount()
  })
})
