import { expect, it, vi } from 'vitest'
import { mountFlow } from './flowFixture'
// The renderer replaces the old comet; its lifecycle/end-to-end upload guarantees remain.
it('counts and disposes the sole geometry and material exactly once', () => {
  const h = mountFlow()
  h.advance(0.1)
  const g = vi.spyOn(h.points.geometry, 'dispose'),
    m = vi.spyOn(h.points.material, 'dispose')
  expect(h.engine.getStats().geometryBytes).toBe(32 * h.n)
  h.engine.dispose()
  h.engine.dispose()
  expect(g).toHaveBeenCalledTimes(1)
  expect(m).toHaveBeenCalledTimes(1)
  expect(h.container.querySelector('canvas')).toBeNull()
})
it.each([false, true])('uploads position, diameter and alpha together, ink=%s', (ink) => {
  const h = mountFlow()
  h.engine.setTheme(ink)
  const { position, color, diameter } = h.points.geometry.attributes
  h.advance(0.1)
  const d = diameter.array.slice(),
    a = h.rgba.slice()
  h.advance(5.9)
  expect(diameter.array).not.toEqual(d)
  expect(h.rgba).not.toEqual(a)
  expect(position.array).toBe(h.xyz)
  expect([position, color, diameter].map((v) => ('version' in v ? v.version : 0))).toEqual([360, 360, 360])
  expect(diameter.array.every((v) => v > 0)).toBe(true)
})
it.each([2.1, 6.5, 7.9, 9.9, 10.9, 12, 18.5, 24, 36, 48])(
  'no phase-wide position, size or opacity pop at %fs',
  (seconds) => {
    const h = mountFlow()
    h.advance(seconds - 1 / 60)
    const { position, diameter, color } = h.points.geometry.attributes
    const before = [position, diameter, color].map((a) => Float32Array.from(a.array))
    h.advance(1 / 60)
    ;[position, diameter, color].forEach((a, k) =>
      expect(Math.max(...before[k].map((v, i) => Math.abs(v - a.array[i])))).toBeLessThan(
        [0.16, 0.04, 0.06][k],
      ),
    )
  },
)
it('surfaces renderer failure via the error path', () => {
  const h = mountFlow()
  const e = h.engine as unknown as { renderer: { render: () => void } }
  e.renderer.render = () => {
    throw Error('draw failed')
  }
  expect(() => h.advance(0.1)).toThrow('draw failed')
})
it('diagnostic layers do not advance the clock, reallocate or change positions', () => {
  const h = mountFlow()
  h.advance(6)
  const pose = h.xyz.slice()
  const a = h.engine.debugFrame(0, 'off', true)
  expect(h.points.visible).toBe(false)
  const b = h.engine.debugFrame(0, 'page', false)
  expect(a.seconds).toBeCloseTo(6)
  expect(b.seconds).toBe(a.seconds)
  expect(h.xyz).toEqual(pose)
  expect(h.points.visible).toBe(true)
})
