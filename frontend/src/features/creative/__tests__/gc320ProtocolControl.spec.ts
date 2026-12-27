import { afterEach, expect, it, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import ElementPlus, { ElSelect, ElInputNumber } from 'element-plus'
import QuickImage from '../../../../toonflow/custom/quickImage/index.vue'
import { updateHostContext } from '../../../../toonflow/runtime/sub2apiBridge'

vi.mock('@/stores/workspace', () => ({useWorkspaceStore: () => ({projectList: []})}))
vi.mock('vue-router', () => ({useRouter: () => ({})}))
vi.mock('@toonflow/i18n/vue', () => ({translate: (value:string) => value}))
vi.mock('../../../../toonflow/custom/quickImage/retouchPanel.vue', () => ({default:{template:'<div />'}}))
vi.mock('../../../../toonflow/custom/quickImage/templateDrawer.vue', () => ({default:{template:'<div />'}}))

const models = ['gemini-3-pro-image-preview','gpt-image-2','alias']
function render() {
  updateHostContext({keys:[{id:7,name:'Demo',key:'fixture'}], selectedImageKeyId:7,
    discoveredModels:{7:models}, discoveredModelMeta:{7:[]}, defaultImageModel:models[0]})
  return mount(QuickImage, {global:{plugins:[ElementPlus],provide:{openSettingsPanel:vi.fn()}}})
}
afterEach(() => { vi.unstubAllGlobals(); localStorage.clear() })

it('C01 model has a labelled, keyboard-accessible protocol selector initially on Auto', async () => {
  const view = render()
  try {
    await flushPromises()
    const selects = view.findAllComponents(ElSelect)
    expect(selects[0].props('modelValue')).toBe(models[0])
    expect(selects[1].props('modelValue')).toBe('auto')
    expect(selects[1].get('[role="combobox"]').attributes('aria-label')).toBe('协议')
  } finally { view.unmount() }
})

const sendMock = () => vi.fn(async (_url:string, _init:RequestInit) => new Response('',{status:429}))
const generate = '[data-test="quick-image-generate"]'
it('C02 shortcut uses default, click uses changed model; empty discovery or invalid key never sends', async () => {
  const send = sendMock()
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    const input = view.get('textarea')
    await input.setValue('test')
    const select = view.findAllComponents(ElSelect)[0]
    select.vm.$emit('update:modelValue','')
    await input.trigger('keydown',{key:'Enter',ctrlKey:true})
    await flushPromises()
    expect(send.mock.calls.map(([url]) => new URL(url).pathname)).toEqual(['/v1beta/models/gemini-3-pro-image-preview:generateContent'])
    select.vm.$emit('update:modelValue',models[1])
    await view.get(generate).trigger('click')
    await flushPromises()
    expect(JSON.parse(String(send.mock.calls[1][1].body)).model).toBe(models[1])
    updateHostContext({selectedImageKeyId:99,discoveredModels:{99:models}})
    await flushPromises()
    await view.get(generate).trigger('click')
    updateHostContext({selectedImageKeyId:7,discoveredModels:{7:[]}})
    await flushPromises()
    await view.get(generate).trigger('click')
    expect(send).toHaveBeenCalledTimes(2)
  } finally {view.unmount()}
})

it('C03 cannot force denied choice after key switch; legacy alias can select Grok', async () => {
  const send = sendMock()
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    await view.get('textarea').setValue('keep')
    const [model,protocol] = view.findAllComponents(ElSelect)
    model.vm.$emit('update:modelValue','alias')
    await flushPromises()
    expect(view.text()).toContain('请选择生图协议')
    protocol.vm.$emit('update:modelValue','grok')
    await flushPromises()
    expect(view.text()).not.toContain('高级参数')
    await view.get(generate).trigger('click')
    await flushPromises()
    expect(new Headers(send.mock.calls[0][1].headers).get('X-Image-Protocol')).toBe('grok')
    updateHostContext({selectedImageKeyId:8,keys:[{id:8,key:'other',name:'Other'}],
      discoveredModels:{8:['alias']},discoveredModelMeta:{8:[{id:'alias',imageProtocols:['gemini']}]}})
    await flushPromises()
    expect(view.text()).toContain('当前模型不可使用所选协议')
    expect(view.get('textarea').element.value).toBe('keep')
    await view.get(generate).trigger('click')
    expect(send).toHaveBeenCalledOnce()
  } finally {view.unmount()}
})

const jpeg = '/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/2wBDAQkJCQwLDBgNDRgyIRwhMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjL/wAARCABgAKADASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAP/xAAUEAEAAAAAAAAAAAAAAAAAAAAA/8QAFQEBAQAAAAAAAAAAAAAAAAAAAAb/xAAUEQEAAAAAAAAAAAAAAAAAAAAA/9oADAMBAAIRAxEAPwCQCsSYAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAD//2Q=='
const reply = () => Response.json({candidates:[{content:{parts:[{inlineData:{mimeType:'image/jpeg',data:jpeg}}]}}]})
it('C03 shows request count before sending; cancellation preserves first image and allows another click', async () => {
  const send = vi.fn(async (_url:string,_init:RequestInit) => reply()).mockResolvedValueOnce(reply())
    .mockImplementationOnce((_url, init) => new Promise((_resolve,reject) => {
      init.signal?.addEventListener('abort', () => reject(init.signal?.reason))
    }))
  vi.stubGlobal('fetch',send)
  const view = render()
  try {
    await view.get('textarea').setValue('test')
    view.findAllComponents(ElInputNumber)[0].vm.$emit('update:modelValue',3)
    await flushPromises()
    expect(view.text()).toContain('最多请求次数：3')
    await view.get(generate).trigger('click')
    await flushPromises()
    await view.get('[data-test="quick-image-cancel"]').trigger('click')
    await flushPromises()
    expect(view.findAll('.resultCard img')).toHaveLength(1)
    expect(send).toHaveBeenCalledTimes(2)
    await view.get(generate).trigger('click')
    await flushPromises()
    expect(send).toHaveBeenCalledTimes(5)
  } finally {view.unmount()}
})

it('C03 queued Gemini snapshot keeps its model/count after the form changes and stops after a multi-image response', async () => {
  const send = vi.fn(async (_url:string, _init:RequestInit) => Response.json({candidates:[{content:{parts:[
    {inlineData:{mimeType:'image/jpeg',data:jpeg}}, {inlineData:{mimeType:'image/jpeg',data:jpeg}}
  ]}}]}))
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    const [model] = view.findAllComponents(ElSelect)
    await view.get('textarea').setValue('queued prompt')
    view.findAllComponents(ElInputNumber)[0].vm.$emit('update:modelValue',2)
    await flushPromises()
    const enqueue = view.findAll('button').find(button => button.text().includes('加入队列'))!
    await enqueue.trigger('click')
    await flushPromises()
    model.vm.$emit('update:modelValue',models[1])
    view.findAllComponents(ElInputNumber)[0].vm.$emit('update:modelValue',1)
    await flushPromises()
    expect(view.find('.queueSub')?.text()).toContain('gemini-3-pro-image-preview')
    expect(view.find('.queueSub')?.text()).toContain('最多请求次数：2')
    const run = view.findAll('button').find(button => button.text().includes('运行队列'))!
    await run.trigger('click')
    await vi.waitFor(() => expect(view.text()).toContain('success'))
    expect(send).toHaveBeenCalledOnce()
    expect(new URL(send.mock.calls[0][0]).pathname).toBe('/v1beta/models/gemini-3-pro-image-preview:generateContent')
    expect(view.text()).toContain('生成结果 (2)')
    expect(view.text()).toContain('历史记录 (1)')
  } finally {view.unmount()}
})

async function queuePair(view: ReturnType<typeof render>, model: string) {
  view.findAllComponents(ElSelect)[0].vm.$emit('update:modelValue', model)
  await view.get('textarea').setValue('queue pair')
  view.findAllComponents(ElInputNumber)[0].vm.$emit('update:modelValue', 2)
  await flushPromises()
  await view.findAll('button').find(button => button.text().includes('加入队列'))!.trigger('click')
  const run = view.findAll('button').find(button => button.text().includes('运行队列'))!
  return async () => {
    await run.trigger('click')
    await vi.waitFor(() => expect(view.get('.queueRow .el-tag').text()).toMatch(/^(failed|success)$/))
    return view.get('.queueRow').text()
  }
}

it('C03 Gemini retry credits only the missing image when the last response contains two', async () => {
  const send = sendMock().mockResolvedValueOnce(reply()).mockResolvedValueOnce(new Response('', { status: 429 }))
    .mockResolvedValueOnce(Response.json({ candidates: [{ content: { parts: Array(2).fill({ inlineData: { mimeType: 'image/jpeg', data: jpeg } }) } }] }))
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    const run = await queuePair(view, models[0])
    expect(await run()).toMatch(/failed.*剩余张数：1/)
    expect(send).toHaveBeenCalledTimes(2)
    expect(view.text()).toContain('生成结果 (1)')
    expect(await run()).toMatch(/success.*张数：2 · 请求次数：3/)
    expect(view.text()).toContain('生成结果 (2)')
    expect(view.text()).toContain('历史记录 (2)')
    await run()
    expect(send).toHaveBeenCalledTimes(3)
  } finally { view.unmount() }
})

it.each(['openai', 'grok'] as const)('C03 %s short batch keeps one image and retries only the remainder on click', async protocol => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => Response.json({ data: [{ b64_json: jpeg }] }))
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    const model = protocol === 'openai' ? models[1] : 'alias'
    updateHostContext({ discoveredModelMeta: { 7: [{ id: model, imageProtocols: [protocol] }] } })
    const run = await queuePair(view, model)
    expect(await run()).toMatch(/failed.*已发请求：1 · 剩余张数：1/)
    expect(view.get('.queueRow [role="alert"]').text()).toBe('返回的图片少于请求张数')
    expect(view.text()).toContain('生成结果 (1)')
    expect(view.text()).toContain('历史记录 (1)')
    expect(send).toHaveBeenCalledOnce()
    expect(await run()).toMatch(/success.*张数：2 · 请求次数：2/)
    expect(view.find('.queueRow [role="alert"]').exists()).toBe(false)
    expect(view.text()).toContain('历史记录 (2)')
    await run()
    expect(send.mock.calls.map(([url, init]) => [new URL(url).pathname, JSON.parse(String(init.body)).n]))
      .toEqual([['/v1/images/generations', 2], ['/v1/images/generations', 1]])
  } finally { view.unmount() }
})

it('C03 queue rechecks the selected key, rejects [] and only sends with the newly authorized route', async () => {
  const send = sendMock()
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    await view.get('textarea').setValue('queued prompt')
    view.findAllComponents(ElInputNumber)[0].vm.$emit('update:modelValue',2)
    await flushPromises()
    await view.findAll('button').find(button => button.text().includes('加入队列'))!.trigger('click')
    updateHostContext({keys:[{id:8,name:'Other',key:'other'}],selectedImageKeyId:8,
      discoveredModels:{8:models},discoveredModelMeta:{8:[{id:models[0],imageProtocols:[]}]}})
    await flushPromises()
    const run = view.findAll('button').find(button => button.text().includes('运行队列'))!
    expect(view.get('.queueSub').text()).toContain('当前密钥不可使用此模型生图')
    expect(view.get('.queueSub').text()).not.toContain('请求次数')
    await run.trigger('click')
    await flushPromises()
    expect(send).not.toHaveBeenCalled()
    updateHostContext({discoveredModelMeta:{8:[{id:models[0],imageProtocols:['openai']}]}})
    await flushPromises()
    expect(view.get('.queueSub').text()).toContain('OpenAI Images')
    expect(view.get('.queueSub').text()).toContain('请求次数：1')
    await run.trigger('click')
    await flushPromises()
    expect(send).toHaveBeenCalledOnce()
    const [url,init] = send.mock.calls[0]
    expect(new URL(url).pathname).toBe('/v1/images/generations')
    expect(new Headers(init.headers).get('Authorization') === 'Bearer other').toBe(true)
    expect(JSON.parse(String(init.body))).toMatchObject({model:models[0],n:2})
  } finally {view.unmount()}
})

it('C03 capability revoked on the same key stops the next POST and preserves the first image', async () => {
  const view = render()
  const send = vi.fn(async () => {
    updateHostContext({discoveredModelMeta:{7:[{id:models[0],imageProtocols:[]}]}})
    await flushPromises()
    return reply()
  })
  vi.stubGlobal('fetch',send)
  try {
    await view.get('textarea').setValue('recheck')
    view.findAllComponents(ElInputNumber)[0].vm.$emit('update:modelValue',3)
    await flushPromises()
    await view.get(generate).trigger('click')
    await vi.waitFor(() => expect(view.find('[data-test="quick-image-cancel"]').exists()).toBe(false))
    expect(send).toHaveBeenCalledOnce()
    expect(view.findAll('.resultCard img')).toHaveLength(1)
    expect(view.text()).toContain('历史记录 (1)')
    expect(view.text()).toContain('当前密钥不可使用此模型生图')
  } finally {view.unmount()}
})

it('C04 JPEG stays JPEG in the result and the download filename', async () => {
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  vi.stubGlobal('fetch',vi.fn(reply))
  const view = render()
  try {
    await view.get('textarea').setValue('test')
    await view.get(generate).trigger('click')
    await flushPromises()
    expect(view.get('.resultCard img').attributes('src')).toBe(`data:image/jpeg;base64,${jpeg}`)
    await view.get('.resultActions button').trigger('click')
    expect(click.mock.contexts[0].download).toMatch(/\.jpe?g$/)
  } finally {click.mockRestore(); view.unmount()}
})

it('C04 downloads a URL-only response once without gateway headers and keeps actual MIME', async () => {
  const send = vi.fn(async (_url: string, _init?:RequestInit) => new Response(Uint8Array.from(atob(jpeg), c=>c.charCodeAt(0)),{headers:{'Content-Type':'image/jpeg'}}))
    .mockResolvedValueOnce(Response.json({data:[{url:'https://example.invalid/asset'}]}))
  vi.stubGlobal('fetch',send)
  const view = render()
  try {
    view.findAllComponents(ElSelect)[0].vm.$emit('update:modelValue',models[1])
    await view.get('textarea').setValue('test')
    await view.get(generate).trigger('click')
    await vi.waitFor(() => expect(view.get('.resultCard img').attributes('src')?.startsWith('data:image/jpeg;')).toBe(true))
    expect(send).toHaveBeenCalledTimes(2)
    expect(new Headers(send.mock.calls[1][1]?.headers).has('Authorization')).toBe(false)
  } finally {view.unmount()}
})

it('C03 renders unknown, denied, and ambiguous protocol metadata with truthful reasons', async () => {
  const send = sendMock()
  vi.stubGlobal('fetch', send)
  const view = render()
  try {
    updateHostContext({discoveredModels:{7:['alias']}, defaultImageModel:'alias',
      discoveredModelMeta:{7:[{id:'alias',imageProtocolMetadata:'unknown'}]}})
    await flushPromises()
    expect(view.text()).toContain('暂不支持该模型返回的图像协议')
    expect(view.text()).not.toContain('当前密钥不可使用此模型生图')
    updateHostContext({discoveredModelMeta:{7:[{id:'alias',imageProtocols:[]}]}})
    await flushPromises()
    expect(view.text()).toContain('当前密钥不可使用此模型生图')
    updateHostContext({discoveredModelMeta:{7:[{id:'alias',imageProtocols:['openai','grok']}]}})
    await flushPromises()
    expect(view.text()).toContain('请选择生图协议')
    view.findAllComponents(ElSelect)[1].vm.$emit('update:modelValue','grok')
    await flushPromises()
    expect(view.text()).not.toContain('请选择生图协议')
    await view.get('textarea').setValue('manual protocol')
    await view.get(generate).trigger('click')
    expect(send).toHaveBeenCalledOnce()
    expect(new Headers(send.mock.calls[0][1].headers).get('X-Image-Protocol')).toBe('grok')
  } finally {view.unmount()}
})

it('C03 switching keys and back aborts in-flight work and ignores its late result', async () => {
  let finish!: (value: Response) => void
  const send = vi.fn((_url:string, _init:RequestInit) => new Promise<Response>(resolve => { finish = resolve }))
  vi.stubGlobal('fetch',send)
  const view = render()
  try {
    await view.get('textarea').setValue('retain')
    await view.get(generate).trigger('click')
    await flushPromises()
    expect(send).toHaveBeenCalledOnce()
    const keys = [{id:7,name:'Demo',key:'fixture'}, {id:8,name:'Other',key:'other'}]
    updateHostContext({keys,selectedImageKeyId:8,discoveredModels:{7:models,8:models}})
    updateHostContext({keys,selectedImageKeyId:7})
    finish(reply())
    await flushPromises()
    expect(view.findAll('.resultCard img')).toHaveLength(0)
    expect(send.mock.calls[0][1].signal?.aborted).toBe(true)
    expect(view.get('textarea').element.value).toBe('retain')
    expect(view.find('[data-test=quick-image-cancel]').exists()).toBe(false)
  } finally {view.unmount()}
})