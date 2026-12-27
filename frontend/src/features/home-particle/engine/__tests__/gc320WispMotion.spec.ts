import { expect, it } from 'vitest'
import { mountFlow, spread } from './flowFixture'
it('WA01 follows a curved, finite axis with a broad longitudinal span', () => {
  const h = mountFlow()
  h.advance(6)
  expect(h.xyz.every(Number.isFinite)).toBe(true)
  expect(spread(h.xyz, 2)).toBeGreaterThan(9)
  expect(spread(h.xyz, 1)).toBeGreaterThan(2)
})
it('WA02 keeps the same visible IDs across the flight and both glyphs', () => {
  const h = mountFlow()
  for (const t of [0.1, 6, 5.8, 6]) {
    h.advance(t)
    expect(h.points.visible).toBe(true)
    expect(h.points.geometry.attributes.position.array).toBe(h.xyz)
    expect(h.rgba.every((a, i) => i % 4 !== 3 || a > 0)).toBe(true)
  }
})
it('WA03 deforms internally instead of translating a rigid body', () => {
  const h = mountFlow()
  h.advance(5.6)
  const old = h.xyz.slice()
  h.advance(0.3)
  expect(
    spread(
      h.xyz.map((v, i) => v - old[i]),
      2,
    ),
  ).toBeGreaterThan(0.1)
  expect(spread(h.xyz, 1)).toBeLessThan(6)
})
it('WA04 stretches without first collapsing the whole mark into a nucleus', () => {
  const h = mountFlow()
  for (let frame = 0; frame < 480; frame++) {
    h.advance(0.05)
    expect(Math.max(spread(h.xyz), spread(h.xyz, 1))).toBeGreaterThan(2)
    expect(h.xyz.every(Number.isFinite)).toBe(true)
  }
})
it('keeps a long flowing section while leaving and entering the mark', () => {
  const h = mountFlow()
  for (const t of [4, 1, 1, 1, 1, 8, 1, 1, 1, 1]) {
    h.advance(t)
    expect(spread(h.xyz)).toBeGreaterThan(5)
  }
})
it('WA05 seam displacement and acceleration stay bounded, including internal drift', () => {
  const h = mountFlow()
  h.advance(12 - 1 / 60)
  const a = h.xyz.slice()
  h.advance(1 / 60)
  const b = h.xyz.slice()
  h.advance(1 / 60)
  expect(Math.max(...h.xyz.map((x, i) => Math.abs(x - 2 * b[i] + a[i])))).toBeLessThan(0.003)
  expect(spread(h.xyz.map((x, i) => x - a[i]))).toBeGreaterThan(0)
})
it('WA06 waits for both anchors; binds each successive mark, including wraparound', () => {
  const h = mountFlow(false)
  h.advance(0.1)
  expect(h.points.visible).toBe(false)
  expect(h.requested.has('b')).toBe(true)
  h.ready()
  const names = []
  for (const s of [0.1, 11.8, 12, 12, 12]) {
    h.advance(s)
    names.push(h.engine.getStats().brandSlug)
    const index = (names.length - 1) % 4
    expect(h.requested.has('d')).toBe(true)
    const x = index % 2 ? 2.56 : -2.56
    // A slug change without the actual anchor change must fail.
    expect(Math.abs(h.xyz[0] - x - (h.shapes[index].targets[0] - 5.8))).toBeLessThan(0.05)
  }
  expect(names).toEqual(['a', 'b', 'c', 'd', 'a'])
})