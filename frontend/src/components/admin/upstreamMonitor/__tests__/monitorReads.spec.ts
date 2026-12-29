import { expect, it, vi } from 'vitest'
import { compareSnapshotTimes, createDayCache, nextBusinessDay } from '../monitorReads'

it('keeps a bounded cache and evicts the least recently used day', async () => {
  const cache = createDayCache<number>(2)
  const load = vi.fn(async () => 30)
  await cache.read('2026-12-01', load)
  await cache.read('2026-12-02', load)
  expect(cache.get('2026-12-01')).toBe(30)
  await cache.read('2026-12-03', load)
  expect(cache.get('2026-12-02')).toBeUndefined()
  expect(cache.get('2026-12-01')).toBe(30)
  expect(cache.get('2026-12-03')).toBe(30)
})

it('ignores a late response after an explicit refresh invalidates the old request', async () => {
  const cache = createDayCache<number>()
  let finish!: (value: number) => void
  const load = vi.fn(() => new Promise<number>(resolve => { finish = resolve }))
  const day = '2026-12-01'
  const pending = cache.read(day, load)
  expect(cache.read(day, load)).toBe(pending)
  expect(load).toHaveBeenCalledTimes(1)
  cache.clear()
  await cache.read(day, async () => 20)
  finish(10)
  await expect(pending).resolves.toBeUndefined()
  expect(cache.get(day)).toBe(20)
})

it('uses the site calendar even when the local business day lasts 25 hours', () => {
  expect(nextBusinessDay('2026-11-01', 'America/New_York', '2026-11-01T04:00:00Z')).toBe(25 * 60 * 60 * 1000)
  expect(nextBusinessDay('2026-12-28', 'Asia/Shanghai', '2026-12-27T16:00:00Z')).toBe(24 * 60 * 60 * 1000)
  expect(nextBusinessDay('2026-12-29', 'Asia/Shanghai', '2026-12-27T16:00:00Z')).toBeUndefined()
  expect(compareSnapshotTimes('2026-12-28T00:00:00Z', '2026-12-28T00:00:00.000000001Z')).toBe(-1)
  expect(compareSnapshotTimes('2026-12-28T00:00:00.1Z', '2026-12-28T00:00:00.100000000Z')).toBe(0)
})
