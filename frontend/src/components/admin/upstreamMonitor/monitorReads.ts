export const defaultRefreshSeconds = 300
const dayMilliseconds = 86_400_000

export function addDays(day: string, delta: number) {
  return day ? new Date(Date.parse(day) + delta * dayMilliseconds).toISOString().slice(0, 10) : ''
}

export function countDays(start: string, end: string) {
  return (Date.parse(end) - Date.parse(start)) / dayMilliseconds + 1
}

export function nextBusinessDay(today: string, timezone: string, asOf: string) {
  const now = Date.parse(asOf)
  if (!Number.isFinite(now)) return undefined
  let calendar: Intl.DateTimeFormat
  try {
    calendar = new Intl.DateTimeFormat('en-CA', { timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit' })
  } catch {
    return undefined
  }
  // Validate the server's date and timezone before using them to predict a rollover.
  const parts = calendar.formatToParts(now)
  const part = (type: Intl.DateTimeFormatPartTypes) => parts.find(part => part.type === type)?.value
  if (today !== [part('year'), part('month'), part('day')].join('-')) return undefined
  const current = calendar.format(now)
  let low = now
  let high = now + 36 * 60 * 60 * 1000
  while (high - low > 1) {
    const middle = Math.floor((low + high) / 2)
    if (calendar.format(middle) === current) low = middle
    else high = middle
  }
  return high - now
}

export function compareSnapshotTimes(left: string, right: string) {
  // The API sends UTC timestamps with up to nine fractional digits.
  const normalize = (timestamp: string) => timestamp.replace(/(?:\.([0-9]+))?Z$/, (_, fraction: string = '') =>
    '.' + fraction.padEnd(9, '0') + 'Z')
  const x = normalize(left)
  const y = normalize(right)
  return x === y ? 0 : x < y ? -1 : 1
}

export function createDayCache<T>(limit = 32) {
  const values = new Map<string, T>()
  const pending = new Map<string, { controller: AbortController; response: Promise<T | undefined> }>()

  function get(day: string) {
    const data = values.get(day)
    if (data !== undefined) {
      values.delete(day)
      values.set(day, data)
    }
    return data
  }

  function invalidate(day: string, abortPending = true) {
    if (abortPending) {
      pending.get(day)?.controller.abort()
      pending.delete(day)
    }
    values.delete(day)
  }

  function clear() {
    for (const { controller } of pending.values()) controller.abort()
    pending.clear()
    values.clear()
  }

  function set(day: string, data: T) {
    values.delete(day)
    values.set(day, data)
    if (values.size > limit) values.delete(values.keys().next().value!)
  }

  function read(day: string, load: (signal: AbortSignal) => Promise<T>) {
    const existing = pending.get(day)
    if (existing) return existing.response
    if (pending.size >= limit) invalidate(pending.keys().next().value!)
    const controller = new AbortController()
    const response = load(controller.signal).then(data => {
      if (controller.signal.aborted) return undefined
      set(day, data)
      return data
    }).catch(error => {
      if (!controller.signal.aborted) throw error
      return undefined
    }).finally(() => {
      if (pending.get(day)?.controller === controller) pending.delete(day)
    })
    pending.set(day, { controller, response })
    return response
  }

  return { get, set, read, invalidate, clear }
}
