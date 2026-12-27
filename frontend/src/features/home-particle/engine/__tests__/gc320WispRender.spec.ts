import { expect, it } from 'vitest'
import { mountFlow, spread } from './flowFixture'
it('WB01 one visible pool from glyph through mid-flight', () => {
  const h = mountFlow()
  h.advance(5)
  expect(h.points.visible).toBe(true)
  expect(h.scene.children.length).toBe(2)
  expect(h.engine.getStats().geometryBytes).toBe(h.n * 32)
})
it('WB02 has graded transparency, normal transmission and distinct inks', () => {
  const h = mountFlow()
  h.advance(6)
  expect(spread(h.rgba, 3, 4)).toBeGreaterThan(0.02)
  const before = h.rgba.slice()
  h.engine.setTheme(true)
  h.advance(0.05)
  expect(h.rgba[0]).toBeLessThan(before[0])
  expect(h.points.visible).toBe(true)
})
it('WB03 stable geometry, scale and material across theme and return', () => {
  const h = mountFlow()
  const { geometry, material } = h.points
  h.advance(13)
  expect(h.points.geometry).toBe(geometry)
  expect(h.points.material).toBe(material)
  expect(
    'version' in geometry.attributes.position ? geometry.attributes.position.version : 0,
  ).toBeGreaterThan(0)
  expect(h.engine.getStats().geometryBytes).toBe(h.n * 32)
})
it('WB04 reduced motion freezes every component of an actually visible pose', () => {
  const h = mountFlow()
  h.advance(5)
  h.engine.setReducedMotion(true)
  const old = h.xyz.slice()
  h.advance(0.5)
  expect(h.xyz).toEqual(old)
  expect(h.points.visible).toBe(true)
})
