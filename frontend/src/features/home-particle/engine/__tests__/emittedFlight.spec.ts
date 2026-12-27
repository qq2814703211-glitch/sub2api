import { expect, it } from 'vitest'
import { mountFlow } from './flowFixture'
import { WispPath } from '../wispPath'
it.each([-1, 1])('transports the section without normal flips, direction %d', (dir) => {
  const path = new WispPath(-2.56 * dir, 2.56 * dir, 0, 16.2, 1.48)
  const a = new Float64Array(12),
    b = a.slice()
  path.sample(0, a)
  expect(a[0]).toBe(-2.56 * dir)
  for (let i = 1; i <= 200; i++) {
    path.sample(i / 200, b)
    expect(Math.hypot(b[0] - a[0], b[1] - a[1], b[2] - a[2])).toBeCloseTo(path.length / 200, 4)
    expect(a[6] * b[6] + a[7] * b[7] + a[8] * b[8]).toBeGreaterThan(0.99)
    a.set(b)
  }
  expect(b[0]).toBeCloseTo(2.56 * dir)
  expect(b[2]).toBe(16.2)
})
it('keeps degenerate sampling finite', () => {
  const p = new WispPath(0, 0, 0, 0, 0),
    a = new Float64Array(12)
  for (let i = 0; i <= 256; i++) {
    p.sample(i / 256, a)
    expect(a.every(Number.isFinite)).toBe(true)
  }
})
it('decorrelates scatter, velocity, radius and longitudinal position, with dense nonempty centre', () => {
  const h = mountFlow(true, 4, 5000)
  h.advance(0.05)
  const f = h.engine['flow'],
    mean = (x: Float32Array) => x.reduce((a, b) => a + b, 0) / x.length
  for (const attr of [f.phase, f.spin, f.radius]) {
    const mx = mean(f.lengthwise),
      my = mean(attr),
      x = f.lengthwise.map((d) => d - mx),
      y = attr.map((d) => d - my)
    const dot = (a: Float32Array, b: Float32Array) => a.reduce((sum, v, i) => sum + v * b[i], 0)
    expect(Math.abs(dot(x, y)) / Math.sqrt(dot(x, x) * dot(y, y))).toBeLessThan(0.12)
  }
  expect(f.radius.filter((x) => x < 0.1).length).toBeGreaterThan(200)
  expect(Math.max(...f.radius)).toBeLessThan(0.82)
})
it('keeps each original ID alive rather than recycling it behind a nozzle', () => {
  const h = mountFlow()
  for (let i = 0; i < 96; i++) {
    h.advance(0.25)
    expect(h.rgba.every((x, k) => k % 4 !== 3 || x > 0)).toBe(true)
  }
})