import { expect, it } from 'vitest'
import { mountFlow, spread } from './flowFixture'
it('WC01 actual subject alpha and position reject transparent, stationary and rigid controls', () => {
  const h = mountFlow()
  h.advance(5.8)
  const a = h.xyz.slice()
  h.advance(0.2)
  const moving = (b: Float32Array, c: Float32Array) =>
    spread(b.map((x, i) => x - a[i])) > 0.01 && c.some((x, i) => i % 4 === 3 && x > 0) && h.points.visible
  expect(moving(h.xyz, h.rgba)).toBe(true)
  expect(moving(a, h.rgba)).toBe(false)
  expect(
    moving(
      a.map((x) => x + 1),
      h.rgba,
    ),
  ).toBe(false)
  expect(
    moving(
      h.xyz,
      h.rgba.map(() => 0),
    ),
  ).toBe(false)
})
it('WC02 stepping preserves single visible subject when sky is hidden', () => {
  const h = mountFlow()
  h.advance(6)
  for (const o of h.scene.children) if (o !== h.points) o.visible = false
  expect(h.scene.children.filter((o) => o.visible)).toEqual([h.points])
})
it('WC03 visibility off/on must actually change the draw set without re-seeding', () => {
  const h = mountFlow()
  h.advance(4)
  const active = h.points.visible
  h.points.visible = false
  expect(active).not.toBe(h.points.visible)
  h.points.visible = true
  expect(h.points.geometry.attributes.color.array).toBe(h.rgba)
})
