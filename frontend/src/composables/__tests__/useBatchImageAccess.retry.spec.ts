import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { effectScope, nextTick, reactive } from 'vue'

const list = vi.hoisted(() => vi.fn())
const auth = reactive<{ user: { id: number } | null; isAuthenticated: boolean }>({
  user: null, isAuthenticated: false
})
vi.mock('@/api/keys', () => ({ keysAPI: { list } }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

const eligible = { items: [{ status: 'active', group: { platform: 'gemini', allow_batch_image_generation: true } }], pages: 1 }
const empty = { items: [], pages: 1 }

function deferred() {
  let resolve!: (response: typeof eligible) => void
  let reject!: (error: Error) => void
  const promise = new Promise<typeof eligible>((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

beforeEach(() => {
  vi.resetModules()
  setActivePinia(createPinia())
  list.mockReset()
  auth.user = { id: 1 }
  auth.isAuthenticated = true
})

describe('batch image access lookup', () => {
  it('X03 clears cached access synchronously on logout and shares only the current user lookup', async () => {
    list.mockResolvedValueOnce(eligible).mockResolvedValueOnce(empty).mockResolvedValueOnce(eligible)
    const { useBatchImageAccess } = await import('../useBatchImageAccess')
    const sidebar = useBatchImageAccess()
    const dashboard = useBatchImageAccess()
    expect(await sidebar.refreshBatchImageAccess()).toBe(true)
    expect(dashboard.canUseBatchImage.value).toBe(true)
    auth.isAuthenticated = false
    expect(sidebar.canUseBatchImage.value).toBe(false)
    expect(dashboard.batchImageAccessLoaded.value).toBe(false)
    expect(await dashboard.refreshBatchImageAccess()).toBe(false)
    auth.user = { id: 2 }
    auth.isAuthenticated = true
    expect(await dashboard.refreshBatchImageAccess()).toBe(false)
    expect(sidebar.batchImageAccessLoaded.value).toBe(true)
    auth.user = { id: 1 }
    expect(await sidebar.refreshBatchImageAccess()).toBe(true)
    expect(list).toHaveBeenCalledTimes(3)
  })

  it.each(['eligible', 'empty', 'error', 'more pages'])('X03 ignores a late %s result while the next lookup is pending', async outcome => {
    const first = deferred()
    const next = deferred()
    list.mockReturnValueOnce(first.promise).mockReturnValueOnce(next.promise)
    const { useBatchImageAccess } = await import('../useBatchImageAccess')
    const sidebar = useBatchImageAccess()
    const stale = sidebar.refreshBatchImageAccess()
    auth.user = { id: 2 }
    const current = useBatchImageAccess().refreshBatchImageAccess()
    expect(list).toHaveBeenCalledTimes(2)
    if (outcome === 'error') first.reject(new Error('offline'))
    else if (outcome === 'more pages') first.resolve({ items: [{ ...eligible.items[0], status: 'inactive' }], pages: 2 })
    else first.resolve(outcome === 'eligible' ? eligible : empty)
    expect(await stale).toBe(false)
    expect(sidebar.canUseBatchImage.value).toBe(false)
    expect(sidebar.batchImageAccessLoaded.value).toBe(false)
    expect(sidebar.batchImageAccessLoading.value).toBe(true)
    const shared = sidebar.refreshBatchImageAccess()
    expect(list).toHaveBeenCalledTimes(2)
    next.resolve(eligible)
    expect(await Promise.all([current, shared])).toEqual([true, true])
    expect(sidebar.canUseBatchImage.value).toBe(true)
    expect(sidebar.batchImageAccessLoading.value).toBe(false)
  })

  it.each(['empty', 'error'])('X03 preserves a newer positive after a stale %s on same-account re-login', async outcome => {
    const first = deferred()
    list.mockReturnValueOnce(first.promise).mockResolvedValueOnce(eligible)
    const { useBatchImageAccess } = await import('../useBatchImageAccess')
    const sidebar = useBatchImageAccess()
    const stale = sidebar.refreshBatchImageAccess()
    auth.user = null
    auth.user = { id: 1 }
    const latest = sidebar.refreshBatchImageAccess()
    expect(list).toHaveBeenCalledTimes(2)
    expect(await latest).toBe(true)
    if (outcome === 'error') first.reject(new Error('offline'))
    else first.resolve(empty)
    expect(await stale).toBe(false)
    expect(sidebar.canUseBatchImage.value).toBe(true)
    expect(sidebar.batchImageAccessLoaded.value).toBe(true)
  })

  it('X03 refreshes once on a live account switch, not on profile updates or after unmount', async () => {
    list.mockResolvedValueOnce(empty).mockResolvedValueOnce(eligible)
    const { useBatchImageAccess } = await import('../useBatchImageAccess')
    const scope = effectScope()
    const [sidebar, dashboard] = scope.run(() => [useBatchImageAccess(), useBatchImageAccess()])!
    try {
      expect(await sidebar.refreshBatchImageAccess()).toBe(false)
      auth.user = { id: 2 }
      await nextTick()
      expect(list).toHaveBeenCalledTimes(2)
      expect(await dashboard.refreshBatchImageAccess()).toBe(true)
      auth.user = { id: 2 }
      await nextTick()
      expect(sidebar.canUseBatchImage.value).toBe(true)
    } finally {
      scope.stop()
    }
    auth.user = { id: 3 }
    await nextTick()
    expect(list).toHaveBeenCalledTimes(2)
    expect(useBatchImageAccess().canUseBatchImage.value).toBe(false)
  })

  it('retries a failed lookup when another consumer requests access', async () => {
    list.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce({
      items: [{ status: 'active', group: { platform: 'gemini', allow_batch_image_generation: true } }], pages: 1,
    })
    const { useBatchImageAccess } = await import('../useBatchImageAccess')
    const access = useBatchImageAccess()
    expect(await access.refreshBatchImageAccess()).toBe(false)
    expect(access.batchImageAccessLoaded.value).toBe(false)
    expect(await useBatchImageAccess().refreshBatchImageAccess()).toBe(true)
    expect(list).toHaveBeenCalledTimes(2)
    expect(access.canUseBatchImage.value).toBe(true)
  })

  it('continues caching a successful lookup with no eligible keys', async () => {
    list.mockResolvedValue({ items: [], pages: 1 })
    const { useBatchImageAccess } = await import('../useBatchImageAccess')
    const access = useBatchImageAccess()
    expect(await access.refreshBatchImageAccess()).toBe(false)
    expect(access.batchImageAccessLoaded.value).toBe(true)
    expect(await access.refreshBatchImageAccess()).toBe(false)
    expect(list).toHaveBeenCalledTimes(1)
  })
})
