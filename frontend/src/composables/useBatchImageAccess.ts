import { computed, getCurrentScope, ref, watch } from 'vue'
import { defineStore } from 'pinia'
import { keysAPI } from '@/api/keys'
import { useAuthStore } from '@/stores/auth'
import type { ApiKey } from '@/types'

const pageSize = 100

function keyAllowsBatchImage(key: ApiKey): boolean {
  return (
    key.status === 'active' &&
    key.group?.platform === 'gemini' &&
    key.group?.allow_batch_image_generation === true
  )
}

const useAccessStore = defineStore('batchImageAccess', () => {
  const auth = useAuthStore()
  const owner = computed(() => auth.isAuthenticated ? auth.user?.id : undefined)
  const session = ref(0)
  const loaded = ref(false)
  const loading = ref(false)
  const allowed = ref(false)
  let revision = 0
  let pendingLoad: Promise<boolean> | null = null

  // The store outlives each sidebar, including the interval on the login page.
  watch(owner, () => {
    revision++
    allowed.value = false
    loaded.value = false
    loading.value = false
    pendingLoad = null
    session.value++
  }, { flush: 'sync' })

  async function refresh(force = false): Promise<boolean> {
    if (owner.value == null) return false
    if (pendingLoad && !force) return pendingLoad
    if (loaded.value && !force) return allowed.value

    const request = ++revision
    loading.value = true
    pendingLoad = lookup(request)
      .catch(() => {
        if (request === revision) {
          allowed.value = false
          loaded.value = false
        }
        return false
      })
      .finally(() => {
        if (request === revision) {
          loading.value = false
          pendingLoad = null
        }
      })
    return pendingLoad
  }

  async function lookup(request: number): Promise<boolean> {
    for (let page = 1; ; page++) {
      const response = await keysAPI.list(page, pageSize, {
        status: 'active',
        sort_by: 'created_at',
        sort_order: 'desc'
      })
      // Check before both publishing the result and fetching another page.
      if (request !== revision) return false
      const items = response.items || []
      const match = items.some(keyAllowsBatchImage)
      if (match || page >= response.pages || !items.length) {
        allowed.value = match
        loaded.value = true
        return match
      }
    }
  }

  return { session, allowed, loaded, loading, refresh }
})

export function useBatchImageAccess() {
  const store = useAccessStore()
  // Existing consumers can survive a switch. Wait for login to finish writing
  // its state; mounted consumers share the same request, unmounted ones stop.
  if (getCurrentScope()) {
    watch(() => store.session, () => { void store.refresh() })
  }
  return {
    canUseBatchImage: computed(() => store.allowed),
    batchImageAccessLoaded: computed(() => store.loaded),
    batchImageAccessLoading: computed(() => store.loading),
    refreshBatchImageAccess: store.refresh,
  }
}
