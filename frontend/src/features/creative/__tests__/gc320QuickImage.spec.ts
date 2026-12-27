import { afterEach, expect, it, vi } from 'vitest'
import { requestSiteImages, requestSiteRewrite, verifySiteKey } from '../../../../toonflow/custom/quickImage/quickImageApi'
import { decodeModelMeta } from '../modelDiscovery'
import { imageRoute } from '../../../../toonflow/custom/quickImage/imageProtocol'
import { discoverModelDetailsForKey } from '../toonflowHostBridge'

vi.mock('@/api', () => ({ keysAPI: {} }))

it.each(['host', 'studio'])('B01 %s discovers image routes and keeps legacy metadata', async (source) => {
  const fetcher = vi.fn(async (_url: string) => Response.json({ data: [
    { id: 'alias', image_protocols: ['grok', 'openai'], preferred_image_protocol: 'grok' },
    { id: 'blocked', image_protocols: [] }, { id: 'legacy' },
    { id: 'reason', supports_reasoning_effort: true, reasoning_efforts: ['high'] },
  ] }))
  vi.stubGlobal('fetch', fetcher)
  const result = source === 'host' ? await discoverModelDetailsForKey('fixture') : await verifySiteKey('fixture', 'image')
  expect(fetcher.mock.calls[0][0]).toMatch(/\/v1\/models\?include=image_protocols$/)
  expect(result.meta).toEqual([
    { id: 'alias', imageProtocols: ['grok', 'openai'], preferredImageProtocol: 'grok' },
    { id: 'blocked', imageProtocols: [] }, { id: 'legacy' },
    { id: 'reason', supportsReasoningEffort: true, reasoningEfforts: [{value: 'high'}] },
  ])
})

afterEach(() => { vi.unstubAllGlobals() })

const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII='

it('B06 automatic Gemini selection uses native generateContent exactly once', async () => {
  const calls: Array<{path:string; body:Record<string, unknown>}> = []
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    calls.push({path: new URL(url, 'https://example.invalid').pathname, body: JSON.parse(String(init.body))})
    return new Response(JSON.stringify({candidates: [{content: {parts: [
      {text: 'ok'}, {inlineData: {mimeType: 'image/png', data: png}}
    ]}}]}), {status: 200, headers: {'Content-Type': 'application/json'}})
  })
  const result = await requestSiteImages({
    key: 'fixture-only', references: [], mask: null, format: 'png',
    signal: new AbortController().signal,
    payload: {model: 'gemini-nano-banana-3', prompt: 'a red dot', size: 'auto', n: 1}
  }).catch((error: unknown) => error)
  expect(calls.map(c => c.path)).toEqual(['/v1beta/models/gemini-nano-banana-3:generateContent'])
  expect(calls[0].body).toMatchObject({contents: [{parts: [{text: 'a red dot'}]}]})
  expect(calls[0].body).not.toHaveProperty('n')
  expect(result).toEqual([`data:image/png;base64,${png}`])
})

it('B02 notifies studio consumers of capability-only changes', async () => {
  const { updateHostContext } = await import('../../../../toonflow/runtime/sub2apiBridge')
  const notify = vi.fn()
  updateHostContext({ discoveredModels: { 1: ['same'] } })
  window.addEventListener('toonflow:provider-config-changed', notify)
  try {
    updateHostContext({ discoveredModelMeta: { 1: [{ id: 'same', imageProtocols: [] }] } })
    expect(notify).toHaveBeenCalledOnce()
  } finally { window.removeEventListener('toonflow:provider-config-changed', notify) }
})

function request(model: string, extra: Partial<Parameters<typeof requestSiteImages>[0]> = {}) {
  const payload = { model, prompt: 'test', size: 'auto', n: 1 }
  return requestSiteImages({key: 'fixture', references: [], mask: null, format: 'png',
    signal: new AbortController().signal, payload, ...extra})
}
const geminiReply = () => Response.json({candidates: [{content: {parts: [{inlineData: {mimeType: 'image/png', data: png}}]}}]})
const imagesReply = () => Response.json({data: [{b64_json: png}]})

it.each(['gemini-3-pro-image', 'gemini-3-pro-image-preview', 'gemini-3.1-flash-image',
  'gemini-3.1-flash-image-preview', 'gemini-3.1-flash-lite-image', 'gemini-nano-banana-2.1',
  'gemini-nano-banana-3'])('B03 %s prefers available native over route preference', async id => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => geminiReply())
  vi.stubGlobal('fetch', send)
  await request(id, {meta: {id, imageProtocols: ['openai','gemini'], preferredImageProtocol: 'openai'}})
  const [url, init] = send.mock.calls[0]
  expect(url.endsWith(`/v1beta/models/${id}:generateContent`)).toBe(true)
  expect(new Headers(init.headers).has('X-Image-Protocol')).toBe(false)
})

it.each(['unknown', 'ambiguous', 'denied', 'conflict'])('B03 %s fails before fetch', async kind => {
  const send = vi.fn(imagesReply)
  vi.stubGlobal('fetch', send)
  const id = kind === 'denied' ? 'gpt-image-2' : 'alias'
  const meta = kind === 'unknown' ? undefined : {id, imageProtocols: kind === 'denied' ? [] : ['openai', 'grok'] as ('openai'|'grok')[]}
  await expect(request(id, {meta, protocol: kind === 'conflict' ? 'gemini' : 'auto'})).rejects.toThrow()
  expect(send).not.toHaveBeenCalled()
})

it('B03 explicit choice overrides name; automatic alias uses valid route preference or sole capability', async () => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => imagesReply())
  vi.stubGlobal('fetch', send)
  await request('gemini-3-pro-image', {protocol: 'openai'})
  await request('alias', {meta: {id: 'alias', imageProtocols: ['grok','openai'], preferredImageProtocol: 'grok'}})
  await request('alias', {meta: {id: 'alias', imageProtocols: ['openai']}})
  await request('alias', {protocol: 'grok'})
  expect(send.mock.calls.map(([,init]) => new Headers(init.headers).get('X-Image-Protocol'))).toEqual(['openai','grok',null,'grok'])
})

it.each(['', '   '])('B04 blank model never sends: %j', async id => {
  const send = vi.fn(imagesReply)
  vi.stubGlobal('fetch', send)
  await expect(request(id, { protocol: 'openai' })).rejects.toThrow()
  expect(send).not.toHaveBeenCalled()
})
it.each(['gpt-image-2','gpt-image-2.6-sunburst'])('B04 %s JSON and ordered multipart with mask', async id => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => imagesReply())
  vi.stubGlobal('fetch', send)
  const payload = {model: id, prompt: 'test', size: '1024x1024', n: 2, quality: 'high'}
  await request(id, {payload})
  const files = ['one','two','mask'].map(name => new File([name],name,{type:'image/png'}))
  await request(id,{payload, references: files.slice(0,2),mask: files[2]})
  const [[generate, gen],[edit, form]] = send.mock.calls
  expect(generate).toMatch(/images\/generations$/)
  expect(JSON.parse(String(gen.body))).toEqual(payload)
  expect(edit).toMatch(/images\/edits$/)
  expect((form.body as FormData).getAll('image[]').map(f => (f as File).name)).toEqual(['one','two'])
  expect((form.body as FormData).get('mask')).toBe(files[2])
})

it('B05 Grok sends native geometry and ordered multipart, no OpenAI parameters', async () => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => Response.json({data:[{url:'https://example.invalid/img.jpg'},{b64_json:png}]}))
  vi.stubGlobal('fetch', send)
  const model = 'grok-imagine-image'
  const payload = {model, prompt: 'test', n: 2, size: '2048x1152', output_format: 'jpeg', quality:'low'}
  const out = await request(model,{payload})
  expect(out).toEqual(['https://example.invalid/img.jpg',`data:image/png;base64,${png}`])
  const references = ['a','b'].map(name => new File([name], name, {type:'image/png'}))
  await request(model,{payload, references})
  const [[generate, gen],[edit, form]] = send.mock.calls
  expect(generate).toMatch(/images\/generations$/)
  expect(JSON.parse(String(gen.body))).toEqual({model,prompt:'test',n:2,aspect_ratio:'16:9',resolution:'2k'})
  expect(edit).toMatch(/images\/edits$/)
  const body = form.body as FormData
  expect(body.getAll('image[]')).toEqual(references)
  expect(body.get('resolution')).toBe('2k')
  expect(body.get('aspect_ratio')).toBe('16:9')
  expect(body.has('quality')).toBe(false)
  await expect(request(model,{references:[...references,...references,...references]})).rejects.toThrow()
  expect(send).toHaveBeenCalledTimes(2)
})

it('B07 original reference bytes, MIME, aspect and resolution; no duplicate model prefix', async () => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => geminiReply())
  vi.stubGlobal('fetch', send)
  const model = 'models/models/gemini-3-pro-image'
  const payload = {model, prompt: 'test', size: '2048x1152', n: 1, background:'opaque'}
  const references = [new File(['abc'],'a.jpg',{type:'image/jpeg'}), new File(['def'],'b.png',{type:'image/png'})]
  await request(model,{payload, references})
  const [url, init] = send.mock.calls[0]
  expect(new URL(url).pathname).toBe('/v1beta/models/gemini-3-pro-image:generateContent')
  expect(JSON.parse(String(init.body))).toEqual({contents:[{role:'user',parts:[{text:'test'},
    {inlineData:{mimeType:'image/jpeg',data:'YWJj'}},{inlineData:{mimeType:'image/png',data:'ZGVm'}}]}],
    generationConfig:{responseModalities:['TEXT','IMAGE'],imageConfig:{aspectRatio:'16:9',imageSize:'2K'}}})
  await expect(request(model,{payload:{...payload,size:'777x111'}})).rejects.toThrow()
  await expect(request(model,{references,mask:references[0]})).rejects.toThrow()
  expect(send).toHaveBeenCalledTimes(1)
})

const jpeg = '/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/2wBDAQkJCQwLDBgNDRgyIRwhMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjL/wAARCABgAKADASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAP/xAAUEAEAAAAAAAAAAAAAAAAAAAAA/8QAFQEBAQAAAAAAAAAAAAAAAAAAAAb/xAAUEQEAAAAAAAAAAAAAAAAAAAAA/9oADAMBAAIRAxEAPwCQCsSYAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAD//2Q=='
it('B08 traverses every candidate and mixed MIME parts, including snake case', async () => {
  vi.stubGlobal('fetch', async () => Response.json({candidates:[
    {content:{parts:[{text:'test'},{inline_data:{mime_type:'image/jpeg',data:jpeg}}]}},
    {content:{parts:[{inlineData:{mimeType:'image/png',data:png}}]}}
  ]}))
  const result = await request('gemini-3-pro-image')
  expect(result.map(src => src.split(',')[0])).toEqual(['data:image/jpeg;base64','data:image/png;base64'])
})
it.each([{promptFeedback:{blockReason:'SAFETY'}},{candidates:[{finishReason:'SAFETY'}]}])('B08 safety is distinct from empty output', async data => {
  vi.stubGlobal('fetch', async () => Response.json(data))
  await expect(request('gemini-3-pro-image')).rejects.toThrow(/SAFETY/)
})
it.each([{}, {candidates:[{content:{parts:[{text:'no image'}]}}]},
  {candidates:[{content:{parts:[{inlineData:{data:'bad!',mimeType:'image/png'}}]}}]}])('B08 empty or damaged output is not success', async data => {
  vi.stubGlobal('fetch', async () => Response.json(data))
  await expect(request('gemini-3-pro-image')).rejects.toThrow()
})
it('B08 Images API base64 uses bytes instead of requested format', async () => {
  vi.stubGlobal('fetch', async () => Response.json({data:[{b64_json:jpeg}]}))
  expect((await request('gpt-image-2'))[0].startsWith('data:image/jpeg;')).toBe(true)
})

it.each(['AbortError','TimeoutError'])('B09 pre-cancelled %s never sends', async name => {
  const send = vi.fn(geminiReply)
  vi.stubGlobal('fetch', send)
  const signal = AbortSignal.abort(new DOMException('cancel', name))
  await expect(request('gemini-3-pro-image',{signal})).rejects.toMatchObject({name})
  expect(send).not.toHaveBeenCalled()
})
it.each([429,502,200])('B09 invalid response %i never retries; next user request works', async status => {
  const send = vi.fn(geminiReply).mockReturnValueOnce(new Response('not JSON',{status}))
  vi.stubGlobal('fetch', send)
  await expect(request('gemini-3-pro-image')).rejects.toThrow(status === 200 ? /响应|response/i : String(status))
  expect(send).toHaveBeenCalledOnce()
  expect(await request('gemini-3-pro-image')).toHaveLength(1)
})
it('B09 sequential Gemini keeps completed output and stops at first failure', async () => {
  const send = vi.fn((_url:string,_init:RequestInit) => geminiReply())
    .mockReturnValueOnce(geminiReply()).mockReturnValueOnce(new Response('', {status:429}))
  vi.stubGlobal('fetch', send)
  const model='gemini-3-pro-image'
  const signal = new AbortController().signal
  await expect(request(model,{signal,payload:{model,prompt:'test',size:'auto',n:3}})).rejects.toMatchObject({
    images:[`data:image/png;base64,${png}`], message:expect.stringContaining('429')
  })
  expect(send).toHaveBeenCalledTimes(2)
  expect(send.mock.calls.every(([,init]) => init.signal === signal)).toBe(true)
})

it('B01 distinguishes missing, explicit empty, unknown-only, mixed, and malformed protocol metadata', () => {
  const decoded = decodeModelMeta({data:[
    {id:'legacy'}, {id:'denied',image_protocols:[]},
    {id:'future',image_protocols:['future']},
    {id:'mixed',image_protocols:['future','gemini']},
    {id:'malformed',image_protocols:'gemini'},
  ]})
  const byId = new Map(decoded.map(item => [item.id,item]))
  const missing=byId.get('legacy'), denied=byId.get('denied'), future=byId.get('future')
  const mixed=byId.get('mixed'), malformed=byId.get('malformed')
  expect(missing).toMatchObject({id:'legacy'})
  expect(missing?.imageProtocols).toBeUndefined()
  expect(denied?.imageProtocols).toEqual([])
  expect(imageRoute('denied','auto',denied)).toMatchObject({error:'当前密钥不可使用此模型生图'})
  expect(future?.imageProtocolMetadata).toBe('unknown')
  expect(future?.imageProtocols).toBeUndefined()
  expect(imageRoute('future','auto',future)).toMatchObject({error:'暂不支持该模型返回的图像协议'})
  expect(mixed?.imageProtocols).toEqual(['gemini'])
  expect(mixed?.imageProtocolMetadata).toBe('partial')
  expect(imageRoute('mixed','auto',mixed)).toMatchObject({protocol:'gemini'})
  expect(imageRoute('future','gemini',future)).toMatchObject({error:'暂不支持该模型返回的图像协议'})
  expect(imageRoute('ambiguous','auto',{id:'ambiguous',imageProtocols:['openai','grok']})).toMatchObject({error:'请选择生图协议'})
  expect(imageRoute('ambiguous','grok',{id:'ambiguous',imageProtocols:['openai','grok']})).toMatchObject({protocol:'grok'})
  for (const image_protocols of [null,[null],[''],[false,'gemini']]) {
    const [invalid] = decodeModelMeta({data:[{id:'alias',image_protocols}]})
    expect(imageRoute('alias','gemini',invalid).error).toContain('元数据无效')
  }
  expect(malformed).toMatchObject({id:'malformed'})
  expect(imageRoute('malformed','auto',malformed)).toMatchObject({error:'图像协议元数据无效，请重新校验密钥'})
})

it.each(['grok-imagine','grok-imagine-edit','grok-imagine-image','grok-imagine-image-quality','grok-imagine-image-2.0'])('B03 legacy %s routes to supported Grok image operation only', async model => {
  const send = vi.fn(async (_url:string, _init:RequestInit) => imagesReply())
  vi.stubGlobal('fetch', send)
  const references = model === 'grok-imagine-edit' ? [new File(['ref'],'ref.png',{type:'image/png'})] : []
  await request(model, {references})
  expect(new URL(send.mock.calls[0][0]).pathname).toBe(references.length ? '/v1/images/edits' : '/v1/images/generations')
  const body = send.mock.calls[0][1].body
  const fields = body instanceof FormData ? [...body.keys()] : Object.keys(JSON.parse(String(body)))
  expect(fields).toEqual(expect.arrayContaining(['model','prompt','n']))
  expect(fields).not.toContain('size')
  expect(send).toHaveBeenCalledOnce()
})

it('B03 edit alias needs an image and video is not an image route even on manual selection', async () => {
  const send = vi.fn(imagesReply)
  vi.stubGlobal('fetch', send)
  await expect(request('grok-imagine-video-1.5')).rejects.toThrow()
  await expect(request('grok-imagine-video-1.5',{protocol:'grok'})).rejects.toThrow()
  await expect(request('grok-imagine-edit')).rejects.toThrow(/参考图/)
  expect(send).not.toHaveBeenCalled()
})

it('B06 one Gemini response containing two images satisfies n=2 in one request', async () => {
  const send = vi.fn(async (_url:string, _init:RequestInit) => Response.json({candidates:[{content:{parts:[
    {inlineData:{mimeType:'image/png',data:png}}, {inlineData:{mimeType:'image/png',data:png}}
  ]}}]}))
  vi.stubGlobal('fetch', send)
  const model='gemini-nano-banana-3'
  const images = await request(model,{payload:{model,prompt:'two',size:'auto',n:2}})
  expect(images).toHaveLength(2)
  expect(send).toHaveBeenCalledOnce()
  expect(JSON.parse(String(send.mock.calls[0][1].body))).not.toHaveProperty('n')
})

it('C04 text rewrite remains on text key and messages without image protocol hints', async () => {
  const {updateHostContext} = await import('../../../../toonflow/runtime/sub2apiBridge')
  updateHostContext({keys:[{id:1,name:'Text',key:'text-fixture',platform:'anthropic'},
    {id:2,name:'Image',key:'image-fixture'}],selectedTextKeyId:1,selectedImageKeyId:2})
  const send = vi.fn(async (_url:string,_init:RequestInit) => Response.json({content:[{type:'text',text:'ok'}]}))
  vi.stubGlobal('fetch',send)
  const result = await requestSiteRewrite({original:'source',instruction:'test',model:'claude-sonnet-4',
    effort:'unset',signal:new AbortController().signal})
  expect(result).toBe('ok')
  const [url,init] = send.mock.calls[0]
  expect(new URL(url).pathname).toBe('/v1/messages')
  const headers = new Headers(init.headers)
  expect(headers.get('x-api-key') === 'text-fixture').toBe(true)
  expect(headers.has('X-Image-Protocol')).toBe(false)
})

it('B07 banana-3 supports the 2K square native route and encodes alias once', async () => {
  const send = vi.fn(async (_url: string, _init: RequestInit) => geminiReply())
  vi.stubGlobal('fetch',send)
  const model = 'gemini-nano-banana-3'
  await request(model,{payload:{model, prompt:'test', size:'2048x2048', n:1}})
  expect(JSON.parse(String(send.mock.calls[0][1].body)).generationConfig.imageConfig).toEqual({aspectRatio:'1:1',imageSize:'2K'})
  await request('models/test name',{protocol:'gemini'})
  expect(new URL(send.mock.calls[1][0]).pathname).toBe('/v1beta/models/test%20name:generateContent')
})