import { afterEach, vi } from 'vitest'
import { Group } from 'three'
import { ParticleEngine } from '../ParticleEngine'

// Replace only browser resources. Exercise the normal clock, integration and upload.
vi.mock('../starfield', () => ({
  createStarfield: () => ({
    object: new Group(),
    update() {},
    setTheme() {},
    setReducedMotion() {},
    dispose() {},
  }),
}))
vi.mock('three', async (original) => ({
  ...(await original<typeof import('three')>()),
  WebGLRenderer: class {
    domElement = document.createElement('canvas')
    info = { render: { calls: 1, triangles: 0 } }
    getPixelRatio() {
      return 1
    }
    setSize() {}
    setPixelRatio() {}
    setClearColor() {}
    render() {}
    dispose() {}
    forceContextLoss() {}
  },
}))
const mounted: ParticleEngine[] = []
afterEach(() => {
  mounted.splice(0).forEach((e) => e.dispose())
  vi.restoreAllMocks()
})
export function spread(a: ArrayLike<number>, k = 0, stride = 3) {
  let lo = Infinity,
    hi = -Infinity
  for (let i = k; i < a.length; i += stride) {
    lo = Math.min(lo, a[i])
    hi = Math.max(hi, a[i])
  }
  return hi - lo
}
export function mountFlow(ready = true, limit = 4, n = 256) {
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null)
  const container = document.createElement('div')
  container.getBoundingClientRect = () => ({ width: 1440, height: 900 }) as DOMRect
  const brands = ['a', 'b', 'c', 'd'].slice(0, limit).map((slug) => ({ slug, label: slug }))
  const shapes = brands.map((_, j) => ({
    targets: Float32Array.from({ length: n * 3 }, (_, k) => {
      const i = Math.floor(k / 3)
      return k % 3 === 0 ? 5.8 + Math.cos(i) * (2 + j * 0.5) : k % 3 === 1 ? Math.sin(i) * 3 : 0
    }),
    strokeDepth: new Float32Array(n),
    anchorCount: n,
  }))
  const get = (slug: string) => (ready ? shapes[brands.findIndex((b) => b.slug === slug)] : null)
  const requested = new Set<string>()
  const engine = new ParticleEngine({
    container,
    brands,
    quality: { particleCount: n, starCount: 0 },
    targetSource: {
      get,
      ensure: get,
      prefetch(slug) {
        requested.add(slug)
      },
      dispose() {},
    },
    onError(e) {
      throw e
    },
  })
  mounted.push(engine)
  const { points, scene } = engine.debugScene
  const xyz = points.geometry.getAttribute('position').array as Float32Array
  const rgba = points.geometry.getAttribute('color').array as Float32Array
  return {
    container,
    shapes,
    points,
    scene,
    engine,
    n,
    xyz,
    rgba,
    requested,
    advance: (s: number) => engine.debugStep(s),
    ready() {
      ready = true
    },
  }
}