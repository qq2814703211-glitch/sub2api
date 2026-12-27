import { onBeforeUnmount, ref, shallowRef, watch, type WatchSource } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import { useAppStore } from '@/stores/app'
import './team.css'

export const money = (value?: number) =>
  value == null
    ? '—'
    : '$' + value.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 8 })
export const when = (value?: string) => (value ? new Date(value).toLocaleString() : '—')
export const expired = (value: string) => Date.parse(value) <= Date.now()
export const denied = (error: unknown) =>
  [401, 403, 404].includes((error as { status?: number })?.status ?? 0)
const reasons: Record<string, string> = {
  TEAM_FROZEN_BALANCE_NON_ZERO: 'locked',
  TEAM_TRANSFER_REQUIRES_ZERO_BALANCE: 'transferHint',
  TEAM_INSUFFICIENT_BALANCE: 'funds',
  USER_INSUFFICIENT_BALANCE: 'funds',
  TEAM_INVALID_AMOUNT: 'invalidForm',
  TEAM_API_KEY_LIMIT_REACHED: 'limit',
  TEAM_MEMBER_LIMIT_REACHED: 'limit',
  TEAM_LIMIT_REACHED: 'limit',
  TEAM_PENDING_INVITATIONS_LIMIT: 'limit',
  TEAM_INVITATION_INVALID: 'invalid',
  TEAM_INVITATION_NOT_FOUND: 'invalid',
  TEAM_INVITATION_WRONG_TARGET: 'wrong',
  TEAM_ALREADY_MEMBER: 'joined',
  TEAM_DISABLED: 'paused',
  TEAMS_DISABLED: 'blocked',
  TEAM_INVALID_INPUT: 'invalidForm',
  TEAM_INVITEE_UNAVAILABLE: 'unavailable',
  TEAM_REF_ID_CONFLICT: 'conflict',
  INVITATION_EXPIRED: 'expired',
  INVITATION_REVOKED: 'revoked',
  INVITATION_DECLINED: 'declined',
  INVITATION_ACCEPTED: 'accepted',
}
export function useTeam() {
  const { t, te } = useI18n()
  const tr = (key: string) => t(`teams.${key}`)
  const label = (key: string) => (te(`teams.${key}`) ? tr(key) : key)
  const problem = (err: unknown, fallback?: string) => {
    const e = err as { status?: number; reason?: string }
    return tr(
      reasons[e?.reason ?? ''] ??
        fallback ??
        (denied(e) ? 'denied' : e?.status === 409 ? 'conflict' : 'failed'),
    )
  }
  const quota = (n?: number) => (n ? money(n) : tr('unlimited'))
  const columns = (keys: string[]) => keys.map((key) => ({ key, label: tr(key) }))
  const resultCount = (count: number) => t('teams.resultCount', { count })
  return { tr, label, problem, quota, columns, resultCount }
}

// Never reuse a snapshot across account, team or privilege changes.
export function useSnapshot<T>(
  read: () => Promise<T>,
  sources: WatchSource[] = [],
  onDenied?: () => void,
) {
  const auth = useAuthStore()
  const { problem } = useTeam()
  const value = shallowRef<T>()
  const error = ref('')
  const loading = ref(false)
  let serial = 0
  function clear() {
    ++serial
    value.value = undefined
    loading.value = false
    error.value = ''
  }
  async function reload() {
    clear()
    const request = serial
    loading.value = true
    try {
      const result = await read()
      if (request === serial) value.value = result
    } catch (e) {
      if (request !== serial) return
      error.value = problem(e)
      if (denied(e)) onDenied?.()
    } finally {
      if (request === serial) loading.value = false
    }
  }
  watch([() => auth.user?.id, ...sources], () => void reload(), { immediate: true, flush: 'sync' })
  onBeforeUnmount(clear)
  return { value, error, loading, reload, clear }
}

export function useAction(onDenied?: () => void) {
  const { problem } = useTeam()
  const app = useAppStore()
  const auth = useAuthStore()
  const busy = ref(false)
  let generation = 0
  function invalidate() {
    ++generation
    busy.value = false
  }
  watch(() => auth.user?.id, invalidate, { flush: 'sync' })
  onBeforeUnmount(invalidate)
  async function run<T>(send: () => Promise<T>, done: (data: T) => void, onFailure?: () => void) {
    if (busy.value) return
    busy.value = true
    const request = ++generation
    try {
      const result = await send()
      if (request === generation) done(result)
    } catch (e) {
      if (request !== generation) return
      app.showError(problem(e))
      const reason = (e as { reason?: string })?.reason ?? ''
      if (onFailure) onFailure()
      else if (denied(e) && (!reasons[reason] || reason === 'TEAMS_DISABLED')) onDenied?.()
    } finally {
      if (request === generation) busy.value = false
    }
  }
  return { busy, run, invalidate }
}
