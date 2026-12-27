import { expect, it } from 'vitest'
import { mountFlow } from './flowFixture'
// A shared envelope must not hide a sweep with a uniform colour ramp.
// Check the actual positions all the way to the next worker sample.
it.each([0, 1, 2, 3])('holds identity without wiping or collapsing on leg %i', (leg) => {
  const h = mountFlow()
  const x = leg % 2 ? -2.56 : 2.56,
    z = 1.35 * (6.5 + leg * 12)
  h.advance(leg * 12 + 6)
  const targets = h.shapes[(leg + 1) % 4].targets
  for (let t = 1; t <= 118; t++) {
    h.advance(0.05)
    let parked = 0, pinched = 0
    for (let k = 0; k < h.xyz.length; k += 3) {
      const dx = h.xyz[k] - x, dy = h.xyz[k + 1], dz = h.xyz[k + 2] - z
      if (Math.hypot(dx, dy, dz) < 0.2) pinched++
      if (Math.hypot(dx - targets[k] + 5.8, dy - targets[k + 1], dz) < 0.1) parked++
    }
    expect(pinched / h.n).toBeLessThan(0.05)
    if (t <= 84) expect(parked / h.n).toBeLessThan(0.05)
  }
  expect(
    Math.max(
      ...h.xyz.map((v, i) => Math.abs(v - targets[i] - (i % 3 === 0 ? x - 5.8 : i % 3 === 2 ? z : 0))),
    ),
  ).toBeLessThan(0.05)
})
it.each([false, true])('preserves registered coverage and a stroked silhouette, ink=%s', (ink) => {
  const h = mountFlow()
  h.engine.setTheme(ink)
  h.advance(11.9)
  expect(h.rgba.every((x, i) => i % 4 !== 3 || x > 0.6)).toBe(true)
  expect(h.xyz.some((x, i) => i % 3 === 1 && x > 2.95)).toBe(true)
})