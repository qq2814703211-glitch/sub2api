import { NormalBlending, PointsMaterial } from 'three'
import type { WispTransport } from './wispTransport'

// Normal (source-over) transmission bounds luminance even where many IDs cross.
export function createWispMaterial() {
  const material = new PointsMaterial({
    vertexColors: true,
    transparent: true,
    depthWrite: false,
    depthTest: false,
    blending: NormalBlending,
    size: 1,
  })
  material.onBeforeCompile = (shader) => {
    shader.vertexShader = `attribute float diameter;\n${shader.vertexShader}`.replace(
      'gl_PointSize = size;',
      'gl_PointSize = size * diameter;',
    )
    shader.fragmentShader = shader.fragmentShader.replace(
      '#include <map_particle_fragment>',
      `
   vec2 r=2.0*gl_PointCoord-1.0;
   float d=dot(r,r);
   diffuseColor.a *= exp(-4.6*d)*(1.0-smoothstep(0.62,1.0,d));`,
    )
  }
  material.customProgramCacheKey = () => 'soft-density-v1'
  return material
}
export function shadeWisp(pool: WispTransport, ink: boolean) {
  const { colors: c, section: s, scale, count } = pool
  const coverage = Math.sqrt(18000 / Math.max(3000, count))
  for (let i = 0, k = 0, j = 0; i < count; i++, k += 3, j += 4) {
    const v = s[k],
      z = s[k + 1],
      glint = s[k + 2],
      r = pool.radius[i],
      grain = pool.spin[i]
    const tone = Math.max(0.08, Math.min(1, 0.32 + 0.45 * glint + 0.21 * z + 0.13 * grain))
    const haze = 0.38 + 0.62 * grain
    // Keep a fine grain as strokes loosen. Expanding every sprite while it
    // still has the opacity of a stroke produces a bright flash at each turn.
    const bloom = v * v
    scale[i] = coverage * ((1 - bloom) * (0.144 + 0.088 * pool.phone) + bloom * (0.21 + 0.39 * haze)) * (ink ? 1.12 : 1)
    const rim = Math.max(0, grain - 0.58) * 1.65
    const warmth = (1 - v) * 0.35 + v * Math.max(0, 0.5 + 0.48 * Math.sin(glint * 2.6 + grain * 4.7 + z))
    // Boost cool light against the grey centre of the galaxy on small screens.
    const cool = (1 - v + 0.85 * v * glint) * pool.phone
    c[j] = ink ? 0.015 + 0.045 * tone + rim * 0.39 : 0.038 + 0.33 * tone + 0.56 * warmth
    c[j + 1] = ink ? 0.035 + 0.062 * tone + rim * 0.63 : 0.19 + 0.49 * tone + 0.07 * warmth + 0.18 * cool
    c[j + 2] = ink ? 0.12 + 0.12 * tone + rim * 0.85 : Math.min(1, 0.47 + 0.5 * tone - 0.32 * warmth + 0.28 * cool)
    c[j + 3] =
      (1 - v) * (0.62 + 0.22 * grain) +
      v * (0.008 + 0.145 * glint) * Math.exp(-1.8 * r * r) * (0.65 + 0.35 * grain)
  }
}