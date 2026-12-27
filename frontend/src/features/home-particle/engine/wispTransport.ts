import { ICON_CENTER_X } from '../vendor/voxspace-math'
import { WispPath } from './wispPath'
import type { BrandTargets } from './types'
import { CYCLE_SECONDS } from './constants'

function roll(i: number, salt: number) {
  let h = Math.imul(i ^ salt, 0x9e3779b1)
  h = Math.imul(h ^ (h >>> 15), 0x85ebca6b)
  h = Math.imul(h ^ (h >>> 13), 0xc2b2ae35)
  return ((h ^ (h >>> 16)) >>> 0) / 4294967296
}
// A single time coordinate per leg. The plateau at either end still carries
// the glyph's orbital motion. No individual release or arrival clocks.
function ease(t: number) {
  const x = Math.min(1, Math.max(0, t))
  return x * x * x * (10 + x * (6 * x - 15))
}

/** Identity is the vertex index, including during the common-anchor handoff. */
export class WispTransport {
  readonly positions: Float32Array
  readonly colors: Float32Array
  readonly scale: Float32Array
  readonly from: Float32Array
  readonly to: Float32Array
  readonly lengthwise: Float32Array
  progress = 0
  phone = 0
  readonly radius: Float32Array
  readonly phase: Float32Array
  readonly spin: Float32Array
  readonly section: Float32Array
  readonly path = new WispPath(0, 1, 0, 1, 1)
  private readonly sample = new Float64Array(12)
  readonly offset: Float32Array
  ready = false
  constructor(readonly count: number) {
    this.positions = new Float32Array(count * 3)
    this.colors = new Float32Array(count * 4)
    this.scale = new Float32Array(count)
    this.from = new Float32Array(count * 3)
    this.to = new Float32Array(count * 3)
    this.offset = new Float32Array(count * 3)
    this.lengthwise = new Float32Array(count)
    this.radius = new Float32Array(count)
    this.phase = new Float32Array(count)
    this.spin = new Float32Array(count)
    this.section = new Float32Array(count * 3)
    for (let i = 0; i < count; i++) {
      this.lengthwise[i] = 2 * roll(i, 2207) - 1
      this.radius[i] = Math.sqrt(-Math.log(1 - 0.995 * roll(i, 971))) * 0.345
      this.phase[i] = roll(i, 8123) * Math.PI * 2
      this.spin[i] = roll(i, 3301)
    }
  }
  bind(a: BrandTargets, b: BrandTargets, x: number, z0: number, z1: number, bend: number) {
    for (let i = 0, k = 0; i < this.count; i++, k += 3) {
      this.from[k] = a.targets[k] - ICON_CENTER_X + x
      this.from[k + 1] = a.targets[k + 1]
      this.from[k + 2] = a.targets[k + 2] + z0
      this.to[k] = b.targets[k] - ICON_CENTER_X - x
      this.to[k + 1] = b.targets[k + 1]
      this.to[k + 2] = b.targets[k + 2] + z1
    }
    this.path.reset(x, -x, z0, z1, bend)
    this.ready = true
  }

  write(leg: number, seconds: number) {
    const now = leg * CYCLE_SECONDS + seconds
    // A breeze starts as soon as the resting orbit hands off. Let it work
    // through the whole outbound half; the incoming envelope is unchanged.
    const half = CYCLE_SECONDS / 2
    const front = seconds < half
    const time = front ? seconds : CYCLE_SECONDS - seconds
    const unfurl = ease(seconds / half)
    const volume = front ? unfurl : ease((time - 0.5) / 4)
    const rest = 1 - volume
    const center = ease((seconds - 0.5) / (CYCLE_SECONDS - 1))
    this.progress = center
    const anchor = front ? this.from : this.to
    const base = front ? 0 : this.path.frames.length - 12
    const originX = this.path.frames[base], originZ = this.path.frames[base + 2]
    const dir = this.path.frames[0] < 0 ? 1 : -1
    const extent = 0.31 * Math.sin(Math.PI * center)
    // Pull a stroke into the wind before handing it to the free stream.
    // Its transverse and depth coordinates survive together, not as a flat fold.
    const drift = front ? unfurl : ease((time - 0.5) / 4.85)
    const carry = front ? 1 - ease((seconds - 1.65) / (half - 1.65)) : 1 - ease((time - 1.75) / 3.85)
    const eddy = 4 * drift * (1 - drift)
    const curlStrength = front ? 0.54 * eddy : eddy
    const reach = dir * (2.7 + 1.35 * this.phone)
    const gust = now * 0.61
    const f = this.sample, p = this.positions, s = this.section
    for (let i = 0, k = 0; i < this.count; i++, k += 3) {
      const spin = this.spin[i], seed = this.phase[i], r = this.radius[i]
      const theta = seed + now * (0.6 + spin * 0.65)
      const sinTheta = Math.sin(theta)
      if (volume === 0) {
        // At rest the common anchor is exact apart from the continuing orbit.
        p[k] = anchor[k] + 0.04 * Math.cos(theta)
        p[k + 1] = anchor[k + 1] + 0.04 * sinTheta
        p[k + 2] = anchor[k + 2] + 0.035 * Math.sin(theta * 1.35)
        s[k] = 0
        s[k + 1] = sinTheta
        s[k + 2] = 0.45 + 0.45 * spin
        continue
      }
      const dx = anchor[k] - originX, dy = anchor[k + 1]
      // A broad gust shears neighbouring strokes together. Each parcel picks
      // up a different amount of wind along the same curving streamline;
      // transverse stirring is spatial, not independent XYZ scatter.
      const grain = this.lengthwise[i]
      const axial = grain * (0.74 + 0.48 * grain * grain * grain * grain) + 0.075 * (1 - grain * grain) * Math.sin(theta + now * 0.55)
      const wake = Math.sin(1.02 * dy + 0.21 * dx - gust)
      const lift = Math.sin(0.66 * dx - 0.34 * dy + gust + wake * 0.45)
      const draft = 0.56 + 0.33 * wake + 0.19 * lift + 0.16 * grain
      // One envelope, different velocities. A few fast grains draw silk
      // from every stroke while its neighbours still describe the mark.
      const fast = Math.max(0, grain)
      const pull = 0.34 * draft + 0.4 * fast * fast * fast * fast
      const lane = drift * axial + (front ? eddy * pull : -eddy * draft * 0.61)
      const u = center + extent * lane
      this.path.sample(u, f)
      const angle = theta + u * 3.4 + 0.45 * Math.sin(u * 8 - now)
      const wave = 8 * u - now * 0.86 + (spin - 0.5) * 5
      const lane2 = grain * grain
      const width = volume * (1 - 0.31 * lane2 * lane2) *
        (1.17 + 0.15 * Math.sin(11 * u - now * 0.72) + 0.13 * Math.cos(wave))
      const a = width * (r * Math.cos(angle) + 0.59 * Math.sin(wave + lane * 2.3) + 0.28 * Math.sin(15 * u - now * 1.1))
      const b = width * (r * Math.sin(angle) + 0.36 * Math.cos(wave * 0.9 + spin))
      // Compose smooth shears rather than rotating or scaling a sheet. Eddies
      // travel across the grain and die away before the midpoint anchor swap.
      const curl = Math.sin(1.08 * dy + 0.58 * dx + 1.4 * lift + 1.6 * lane - gust)
      const swirl = Math.cos(0.77 * dx - 0.94 * dy + wake + 1.8 * lane + gust)
      p[k] = f[0] + reach * lane + carry * (dx + 0.04 * Math.cos(theta)) +
        curlStrength * dir * (0.96 * wake + 0.26 * curl) + a * f[6] + b * f[9]
      p[k + 1] = f[1] + carry * (dy + 0.04 * sinTheta) +
        curlStrength * (0.81 * lift + 0.37 * curl + 0.54 * lane * wake) + a * f[7] + b * f[10]
      p[k + 2] = f[2] + carry * (anchor[k + 2] - originZ + 0.035 * Math.sin(theta * 1.35)) +
        curlStrength * (1.68 * swirl + 0.64 * wake) + a * f[8] + b * f[11]
      s[k] = volume
      s[k + 1] = rest * sinTheta + b
      const glint = 0.66 + 0.2 * Math.cos(angle + u * 5) + 0.14 * Math.sin(13 * u - 1.2 * now + b)
      s[k + 2] = rest * (0.45 + 0.45 * spin) + volume * glint
    }
  }
}