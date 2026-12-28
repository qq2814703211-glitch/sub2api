import type { PricingManualTimeWindow } from '@/api/admin/modelPricingSync'

export const DEFAULT_TIMEZONE = 'Asia/Shanghai'
export const MAX_TIME_WINDOWS = 24
export const TIME_WINDOW_WEEKDAYS = [1, 2, 3, 4, 5, 6, 0]

export type ManualTimeWindowDraft = Omit<PricingManualTimeWindow, 'multiplier'> & { multiplier: string }

const CLOCK = /^(?:[01][0-9]|2[0-3]):[0-5][0-9]$/
const DAY_MINUTES = 24 * 60

function clockMinutes(time: string): number {
  const [hours, minutes] = time.split(':').map(Number)
  return hours * 60 + minutes
}

export function canUseDeepSeekPeakPreset(model: string): boolean {
  return /^(?:deepseek\/)?(?:deepseek-flash|deepseek-v4-pro|deepseek-v4-flash|deepseek-v4\.1-flash(?:-(?:1017|1214|0910))?)$/i.test(model.trim())
}

export function deepSeekPeakWindows(): ManualTimeWindowDraft[] {
  return [['09:00', '12:00'], ['14:00', '18:00']].map(([start, end]) => ({
    timezone: DEFAULT_TIMEZONE, weekdays: [1, 2, 3, 4, 5], start, end,
    exclude_cn_holidays: true, multiplier: '2'
  }))
}

export function validateTimeWindows(windows: readonly ManualTimeWindowDraft[], savedTimezone?: string): { key: string; window?: number } | undefined {
  if (!windows.length) return
  if (windows.length > MAX_TIME_WINDOWS) return { key: 'errLimit' }
  const timezone = windows[0].timezone.trim()
  // Browser time zone data can lag the server's. Keep a zone the server already accepted.
  if (timezone !== savedTimezone) {
    if (!/^[A-Za-z][A-Za-z0-9_+/-]*$/.test(timezone) || timezone === 'Local') return { key: 'errTimezone' }
    try {
      new Intl.DateTimeFormat(undefined, { timeZone: timezone })
    } catch {
      return { key: 'errTimezone' }
    }
  }

  const intervals: { start: number; end: number; window: number }[][] = Array.from({ length: 7 }, () => [])
  for (const [index, period] of windows.entries()) {
    const window = index + 1
    if (period.timezone.trim() !== timezone) return { key: 'errSharedTimezone' }
    if (!CLOCK.test(period.start.trim()) || !(CLOCK.test(period.end.trim()) || period.end.trim() === '24:00')) {
      return { key: 'errClock', window }
    }
    const start = clockMinutes(period.start)
    const end = clockMinutes(period.end)
    if (start === end) return { key: 'errEqualTimes', window }
    const multiplier = Number(period.multiplier)
    if (!Number.isFinite(multiplier) || multiplier <= 0) return { key: 'errMultiplier', window }
    const days = period.weekdays ?? TIME_WINDOW_WEEKDAYS
    if (!days.length || new Set(days).size !== days.length || !days.every(day => TIME_WINDOW_WEEKDAYS.includes(day))) {
      return { key: 'errDays', window }
    }
    for (const day of days) {
      intervals[day].push({ start, end: end < start ? DAY_MINUTES : end, window })
      if (end < start && end > 0) intervals[(day + 1) % 7].push({ start: 0, end, window })
    }
  }
  for (const day of intervals) {
    day.sort((a, b) => a.start - b.start)
    for (const [index, period] of day.entries()) {
      if (index > 0 && period.start < day[index - 1].end) return { key: 'errOverlap', window: period.window }
    }
  }
}
