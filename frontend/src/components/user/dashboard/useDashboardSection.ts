import { onScopeDispose, shallowReactive } from 'vue'

/** Keep last good data during a same-window retry. Invalidate it before changing scope. */
export function useDashboardSection<T>(fetch: (signal: AbortSignal) => Promise<T>) {
  let request: AbortController | undefined
  const section = shallowReactive({ data: null as T | null, loading: false, failed: false, load, reset })

  function reset() {
    request?.abort()
    section.data = null
    section.failed = false
    section.loading = false
  }

  async function load() {
    request?.abort()
    request = new AbortController()
    const { signal } = request
    section.loading = true
    section.failed = false
    try {
      const data = await fetch(signal)
      if (!signal.aborted) section.data = data
    } catch {
      if (!signal.aborted) section.failed = true
    } finally {
      if (!signal.aborted) section.loading = false
    }
  }

  onScopeDispose(reset)
  return section
}
