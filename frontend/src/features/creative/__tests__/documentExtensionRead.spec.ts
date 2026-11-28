import axios from 'axios'
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest'
import { installBrowserRuntimeInterceptor } from '../../../../toonflow/runtime/interceptor'

// Exercise the public fetch route. Only static hosting is substituted here;
// the browser smoke test separately executes the emitted scripts and mounts both editors.
const asset = '/creative-studio/assets/ext/md-test.ext.js'
const source = 'window.toonflowExts = {"ext-md": {displayName: "Markdown"}};'
const nativeFetch = vi.fn(async (input: RequestInfo | URL) => {
  expect(new URL(String(input), location.href).pathname).toBe(asset)
  return new Response(source, { headers: { 'Content-Type': 'text/javascript' } })
})
const previousAdapter = axios.defaults.adapter

describe('browser document extension read route', () => {
  beforeAll(() => {
    vi.stubGlobal('__STUDIO_EXT_FILES__', { md: asset })
    vi.stubGlobal('fetch', nativeFetch)
    installBrowserRuntimeInterceptor()
  })
  afterAll(() => { axios.defaults.adapter = previousAdapter; vi.unstubAllGlobals() })

  it('serves the installed script bytes rather than the fallback JSON envelope', async () => {
    const { data } = await (await fetch('/api/ext/list')).json()
    const md = data.find((item: { name: string }) => item.name === 'md')
    const response = await fetch(md.url)
    expect(response.status).toBe(200)
    expect(response.headers.get('Content-Type')).toMatch(/javascript/)
    expect(response.headers.get('Cache-Control')).toBe('no-cache')
    expect(response.headers.get('Content-Location')).toBe(asset)
    expect(await response.text()).toBe(source)
  })

  it('checks the existing enabled state for both the catalog name and full extension id', async () => {
    const change = (enabled: boolean) => fetch('/api/ext/setEnabled', {
      method: 'PUT', body: JSON.stringify({ name: 'md', enabled })
    })
    await change(false)
    try {
      for (const name of ['md', 'ext-md']) {
        const result = await fetch(`/api/ext/read?name=${name}`)
        expect(result.status).toBe(404)
        expect((await result.json()).message).toBe('文件扩展已禁用')
      }
    } finally { await change(true) }
    const restored = await fetch('/api/ext/read?name=ext-md')
    expect(await restored.text()).toBe(source)
  })

  it('uses the same installed record for document IDs and market names when saving or toggling', async () => {
    const put = async (action: string, body: object) => fetch(`/api/ext/${action}`, { method: 'PUT', body: JSON.stringify(body) })
    const catalogItem = async () => (await (await fetch('/api/ext/list')).json()).data.find((item: { name: string }) => item.name === 'image')
    const original = await catalogItem()
    try {
      await put('save', { name: original.id, config: { fitToWindow: false } })
      expect((await catalogItem()).config).toEqual({ fitToWindow: false })
      await put('setEnabled', { name: original.id, enabled: false })
      expect((await catalogItem()).enabled).toBe(false)
      expect(await (await fetch(original.url)).json()).toMatchObject({ code: 404, message: '文件扩展已禁用' })
    } finally {
      await put('save', { name: original.name, config: original.config })
      await put('setEnabled', { name: original.name, enabled: original.enabled })
    }
  })

  it('keeps desktop-only install and uninstall local without reporting a mutation', async () => {
    const before = await (await fetch('/api/ext/list')).json()
    const wireCalls = nativeFetch.mock.calls.length
    for (const [method, action] of [['POST', 'install'], ['DELETE', 'uninstall']]) {
      const response = await fetch(`/api/ext/${action}`, { method, body: JSON.stringify({ name: 'ext-md' }) })
      expect(response.status).toBe(403)
      expect((await response.json()).code).toBe(403)
    }
    expect((await fetch('/api/ext/unknown')).status).toBe(404)
    expect(await (await fetch('/api/ext/list')).json()).toEqual(before)
    expect(nativeFetch.mock.calls.length).toBe(wireCalls)
  })

  it('does not serve unknown names, unsupported methods or an HTML fallback as scripts', async () => {
    expect((await fetch('/api/ext/read?name=missing')).status).toBe(404)
    expect((await fetch('/api/ext/read?name=')).status).toBe(400)
    expect((await fetch('/api/ext/read?name=md', { method: 'POST' })).status).toBe(405)
    nativeFetch.mockResolvedValueOnce(new Response('<html></html>', { headers: { 'Content-Type': 'text/html' } }))
    const fallback = await fetch('/api/ext/read?name=md')
    expect(fallback.status).toBe(404)
    expect(fallback.headers.has('Content-Location')).toBe(false)
  })
})
