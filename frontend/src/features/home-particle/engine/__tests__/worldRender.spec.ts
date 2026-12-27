import { expect, it } from 'vitest'
import { mountFlow } from './flowFixture'
import { Vector3 } from 'three'
import { WispTransport } from '../wispTransport'
import { flowBrand } from '../choreography'
import { BRANDS } from '../constants'
import { cameraTravelAt } from '../spaceMotion'

it.each([0, 1, 300])('keeps a world mark fixed while its perspective recedes: leg %i', (leg) => {
  const h = mountFlow(),
    flow = new WispTransport(h.n),
    z = 1.35 * (leg * 12 + 6.5)
  flow.bind(h.shapes[0], h.shapes[1], leg % 2 ? 2.56 : -2.56, z - 16.2, z, 1.48)
  flow.write(leg, 11.9)
  const a = flow.positions.slice()
  flow.write(leg, 12)
  expect(Math.max(...a.map((v, i) => Math.abs(v - flow.positions[i])))).toBeLessThan(0.009)
  expect(Math.abs(a[2] - z)).toBeLessThan(0.04)
  expect(cameraTravelAt(12 * (leg + 1))).toBeGreaterThan(cameraTravelAt(12 * leg + 11.9))
})
it.each([0.016, 0.033, 0.055, 0.09])('same uploaded pose after mixed cadence %f', (dt) => {
  const h = mountFlow(),
    other = mountFlow()
  h.advance(17.5)
  const engine = other.engine as unknown as { renderFrame: (step: number, t: number) => void }
  let time = 0
  while (time < 17.5) {
    const step = Math.min(dt, 17.5 - time)
    time += step
    engine.renderFrame(step, time * 1000)
  }
  expect(Math.max(...h.xyz.map((x, i) => Math.abs(x - other.xyz[i])))).toBeLessThan(0.0001)
  expect(other.engine.debugScene.camera.position.z).toBeCloseTo(h.engine.debugScene.camera.position.z, 5)
})
it('resizes the projection without changing world anchors or reallocating the pool', () => {
  const h = mountFlow()
  h.advance(11.9)
  const before = h.xyz.slice()
  const camera = h.engine.debugScene.camera
  for (const [width, height] of [
    [390, 844],
    [844, 390],
    [320, 800],
    [1440, 900],
  ]) {
    h.container.getBoundingClientRect = () => ({ width, height }) as DOMRect
    h.engine.resize()
    expect(camera.aspect).toBeCloseTo(width / height)
    expect(h.xyz).toEqual(before)
    expect(h.points.geometry.attributes.position.array).toBe(h.xyz)
  }
})
it.each([0.1, 11.9, 23.9])('pushes the projected grain at its real depth at %f', (time) => {
  const h = mountFlow(),
    ref = mountFlow()
  h.advance(time)
  ref.advance(time)
  const engine = h.engine as unknown as { renderer: { domElement: HTMLCanvasElement } }
  engine.renderer.domElement.getBoundingClientRect = () =>
    ({ width: 1440, height: 900, left: 0, top: 0 }) as DOMRect
  const v = new Vector3(h.xyz[0] - 0.3, h.xyz[1], h.xyz[2])
    .add(h.points.position)
    .project(h.engine.debugScene.camera)
  window.dispatchEvent(new MouseEvent('pointermove', { clientX: (v.x + 1) * 720, clientY: (1 - v.y) * 450 }))
  h.advance(0.05)
  ref.advance(0.05)
  expect(h.xyz[0] - ref.xyz[0]).toBeGreaterThan(0.01)
})
it('waits for absent anchors without advancing either clock', () => {
  const h = mountFlow(false),
    camera = h.engine.debugScene.camera,
    z = camera.position.z
  h.advance(3)
  expect(camera.position.z).toBe(z)
  expect(h.points.visible).toBe(false)
  h.ready()
  h.advance(0.1)
  expect(camera.position.z).toBeGreaterThan(z)
})
it('reuses a solitary brand in both directions and includes all production partners', () => {
  const h = mountFlow(true, 1)
  h.advance(23.9)
  expect(h.engine.getStats().brandSlug).toBe('a')
  expect(h.xyz[0]).toBeCloseTo(-0.56, 1)
  const stops = Array.from({ length: BRANDS.length + 2 }, (_, i) => BRANDS[flowBrand(i, BRANDS.length)])
  expect(stops).toEqual([...BRANDS, BRANDS[0], BRANDS[1]])
})
it('freezes and resumes camera and particles together at a nonzero epoch', () => {
  const h = mountFlow()
  h.advance(16)
  const camera = h.engine.debugScene.camera,
    z = camera.position.z,
    p = h.xyz.slice()
  h.engine.setReducedMotion(true)
  h.advance(2)
  expect(h.xyz).toEqual(p)
  expect(camera.position.z).toBe(z)
  h.engine.setReducedMotion(false)
  h.advance(0.1)
  expect(camera.position.z).toBeGreaterThan(z)
  expect(h.xyz).not.toEqual(p)
})

it.each([[320, 740], [390, 844], [768, 1024], [844, 390]])(
  'projects both stops near the sides at mid height: %i × %i', (width, height) => {
    const h = mountFlow()
    h.container.getBoundingClientRect = () => ({ width, height }) as DOMRect
    h.engine.resize()
    for (const t of [0.1, 11.8, 12]) {
      h.advance(t)
      const camera = h.engine.debugScene.camera
      const points = Array.from({ length: h.n }, (_, i) =>
        new Vector3().fromArray(h.xyz, i * 3).add(h.points.position).project(camera))
      const center = points.reduce((v, p) => v.add(p), new Vector3()).divideScalar(h.n)
      expect(Math.abs(center.y)).toBeLessThan(0.18)
      expect(center.x * (t === 11.8 ? 1 : -1)).toBeGreaterThan(0.56)
      expect(Math.abs(center.x)).toBeLessThan(0.84)
      expect(points.filter((p) => Math.abs(p.x) <= 1 && Math.abs(p.y) <= 1).length / h.n).toBeGreaterThan(0.75)
    }
  },
)
it('separates narrow-screen marks from the grey galaxy without fading or thinning them', () => {
  const h = mountFlow(), ref = mountFlow()
  h.container.getBoundingClientRect = () => ({ width: 390, height: 844 }) as DOMRect
  h.engine.resize()
  h.advance(0.1)
  ref.advance(0.1)
  const size = h.points.geometry.getAttribute('diameter').array
  for (let i = 0; i < h.n; i++) {
    expect(size[i]).toBeGreaterThan(ref.points.geometry.getAttribute('diameter').array[i])
    expect(h.rgba[i * 4 + 3]).toBe(ref.rgba[i * 4 + 3])
    expect(h.rgba[i * 4 + 2]).toBeGreaterThan(ref.rgba[i * 4 + 2])
  }
})
