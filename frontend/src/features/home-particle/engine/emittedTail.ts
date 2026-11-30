import type { Color } from 'three'
import type { EmissionTable } from './ParticleEngine'
import { COMET_VOLUME_SCALE } from './cometVisualContract'
import { writeCometFlowBasis } from './cometFlow'

function noise(i: number, salt: number): number {
  let n = Math.imul(i ^ salt, 0x45d9f3b)
  n = Math.imul(n ^ (n >>> 16), 0x45d9f3b)
  return ((n ^ (n >>> 16)) >>> 0) / 4294967296
}

/**
 * Multi-layered 3D comet nucleus + bow-shock coma aperture in local flow basis.
 * x = backward tail axis (negative is leading bow shock, positive is leeward throat),
 * y/z = transverse coma cross-section.
 */
function writeAperture(out: Float32Array, i: number, sheath: boolean): number {
  const k = i * 3
  const angle = noise(i, 307) * Math.PI * 2
  const scale = COMET_VOLUME_SCALE * 0.42

  if (!sheath) {
    // Solid-feeling incandescent particle nucleus: dense luminous spherical-teardrop
    // heart near the comet nose tapering smoothly into the outgassing throat.
    const t = Math.pow(noise(i, 277), 1.42)
    const radialU = Math.pow(noise(i, 337), 0.56)
    const profile = (0.10 + 0.44 * Math.pow(Math.sin(Math.PI * Math.pow(t, 0.76)), 0.80)) * (1 - 0.46 * t)
    const r = profile * (0.16 + 0.84 * radialU) * scale
    out[k] = ((-0.72 + 3.1 * t) * COMET_VOLUME_SCALE - 0.5) * 0.42
    out[k + 1] = r * Math.cos(angle)
    out[k + 2] = r * Math.sin(angle)
    return t
  }

  // Porous luminous outer coma, parabolic bow shock & swept outgassing sheath
  // enclosing the incandescent nucleus on all 3 axes.
  const t = Math.pow(noise(i, 277), 1.22)
  const radialU = Math.sqrt(noise(i, 337))
  const radiusFrac = 0.46 + 0.54 * radialU
  const profile = (0.08 + 0.66 * Math.pow(Math.sin(Math.PI * t), 0.85)) * (1 - 0.5 * t)
  const r = profile * radiusFrac * scale
  out[k] = ((-0.85 + 3.65 * t) * COMET_VOLUME_SCALE - 0.5) * 0.42
  out[k + 1] = r * Math.cos(angle)
  out[k + 2] = r * Math.sin(angle)
  return t
}

/** Independent real births. Camera, head and later nozzle changes cannot move old particles. */
export class EmittedTail {
  readonly positions: Float32Array
  readonly colors: Float32Array
  readonly spriteScale: Float32Array
  readonly birthTime: Float64Array
  readonly birthPosition: Float32Array
  readonly birthVelocity: Float32Array
  readonly age: Float32Array
  readonly life: Float32Array
  /** 0 = free, 1 = alive, 2 = transparent retirement upload. */
  readonly active: Uint8Array
  /** Birth-local samples also serve diagnostic reconstruction of the actual aperture. */
  readonly aperture: Float32Array
  private readonly ejection: Float32Array
  readonly birthAcceleration: Float32Array
  private readonly flowBasis = new Float64Array(9)
  private readonly birthStrength: Float32Array
  private readonly ion: Float32Array
  private readonly grain: Float32Array
  private readonly spark: Float32Array
  private readonly baseScale: Float32Array
  private cursor = 0
  private credit = 0
  private previousDeparture = 0

  constructor(readonly count: number) {
    this.positions = new Float32Array(count * 3)
    this.colors = new Float32Array(count * 4)
    this.spriteScale = new Float32Array(count).fill(1)
    this.birthTime = new Float64Array(count).fill(-1)
    this.birthPosition = new Float32Array(count * 3)
    this.birthVelocity = new Float32Array(count * 3)
    this.age = new Float32Array(count)
    this.life = new Float32Array(count)
    this.active = new Uint8Array(count)
    this.aperture = new Float32Array(count * 3)
    this.ejection = new Float32Array(count * 3)
    this.birthAcceleration = new Float32Array(count * 3)
    this.birthStrength = new Float32Array(count)
    this.ion = new Float32Array(count)
    this.grain = new Float32Array(count)
    this.spark = new Float32Array(count)
    this.baseScale = new Float32Array(count)

    for (let i = 0; i < count; i++) {
      const k = i * 3
      const ionRoll = noise(i, 103)
      const isIon = ionRoll < 0.38
      const grain = noise(i, 113)
      const sparkRoll = noise(i, 149)
      const isSpark = sparkRoll > 0.89

      this.ion[i] = isIon ? 0.82 + noise(i, 109) * 0.18 : noise(i, 109) * 0.10
      this.grain[i] = grain
      this.spark[i] = isSpark ? 0.55 + 0.45 * noise(i, 163) : 0

      // Sprayed particles emerge from the entire coma/sheath and inner core vents.
      writeAperture(this.aperture, i, !isIon && noise(i, 71) < 0.68)

      // Type I ion plasma streams faster & straighter; Type II dust fans wider with warm glow.
      this.life[i] = isIon
        ? 2.15 + noise(i, 131) * 0.72
        : isSpark
          ? 1.40 + noise(i, 131) * 0.78
          : 1.70 + noise(i, 131) * 0.82

      const speed = isIon
        ? 14.0 + noise(i, 173) * 4.0
        : isSpark
          ? 10.6 + noise(i, 173) * 3.4
          : 10.0 + noise(i, 173) * 3.5

      const skirt = !isIon && noise(i, 193) < 0.30
      const spread = (
        isSpark ? 0.088
        : skirt ? 0.072
        : isIon ? 0.013
        : 0.039
      ) * Math.pow(noise(i, 197), 1.2)

      const angle = noise(i, 229) * Math.PI * 2
      this.ejection[k] = speed
      this.ejection[k + 1] = speed * spread * Math.cos(angle)
      this.ejection[k + 2] = speed * spread * Math.sin(angle)

      // Varied cosmic spray diameters: silky fine mist + crisp luminous dust + sparkling embers.
      this.baseScale[i] = isSpark
        ? 1.24 + 0.58 * grain
        : isIon
          ? 0.64 + 0.56 * grain
          : 0.54 + 0.72 * Math.pow(grain, 0.88)
      this.spriteScale[i] = this.baseScale[i]!
    }
  }

  update(
    delta: number,
    departure: number,
    canEmit: boolean,
    table: EmissionTable,
    headX: number,
    headY: number,
    headZ: number,
    core: Color,
    accent: Color,
    light: boolean,
    birthBasis?: Float64Array
  ): void {
    // The palette arguments remain in the shared API; comet colour is independent of logo colour.
    void core
    void accent
    const dt = Number.isFinite(delta) ? Math.max(0, delta) : 0
    const moving = Math.hypot(table.vel[0], table.vel[1], table.vel[2]) > 1e-6
    const emitting = canEmit && moving && Number.isFinite(departure) && departure > 0
    if (!emitting || departure < this.previousDeparture) this.credit = 0
    const emissionDelta = emitting ? Math.min(dt, Math.max(0, departure - this.previousDeparture)) : 0
    this.previousDeparture = Number.isFinite(departure) ? departure : 0

    for (let i = 0; i < this.count; i++) {
      if (this.active[i] === 2) this.active[i] = 0
      if (this.active[i] !== 1) continue
      const age = this.age[i]! + dt
      this.age[i] = age
      const k = i * 3
      const c = i * 4
      const life = this.life[i]!
      if (age >= life) {
        this.colors[c + 3] = 0
        this.active[i] = 2
        continue
      }

      // Independent world-space ballistic spray with birth-frozen solar-wind/radiation drift.
      // Turning or camera retreat can never drag previously emitted tail particles.
      const halfAgeSq = 0.5 * age * age
      this.positions[k] = this.birthPosition[k]! + this.birthVelocity[k]! * age + this.birthAcceleration[k]! * halfAgeSq
      this.positions[k + 1] = this.birthPosition[k + 1]! + this.birthVelocity[k + 1]! * age + this.birthAcceleration[k + 1]! * halfAgeSq
      this.positions[k + 2] = this.birthPosition[k + 2]! + this.birthVelocity[k + 2]! * age + this.birthAcceleration[k + 2]! * halfAgeSq

      const u = age / life
      const rise = Math.min(1, age / 0.02)
      // Hold luminous energy through the sweeping mid-plume before dissolving seamlessly to 0.
      const fade = Math.pow(1 - u, 0.86) * rise

      // Astrophotography dual-tail thermal progression:
      // Newborn ejecta ignite white-hot at the coma nozzle, then split cleanly into
      // electric sapphire-cyan Type I ion plasma filaments and fiery Sunset Orange /
      // solar-gold Type II dust spray without additive white-out clipping.
      const hot = Math.exp(-age * 6.5)
      const cool = this.ion[i]! * (1 - Math.exp(-age * 7.2))
      const spark = this.spark[i]!
      const grain = this.grain[i]!
      const twinkle = spark > 0
        ? 0.80 + 0.34 * Math.sin(age * 16.0 + grain * 53.0)
        : 0.92 + 0.08 * Math.sin(age * 6.5 + grain * 31.0)

      const sparkLift = spark * (1 - u * 0.55)
      const r = 1.04 + (0.04 - 1.04) * cool + hot * 0.14 + sparkLift * 0.14
      const g = 0.35 + 0.54 * hot + (0.64 - 0.35) * cool + sparkLift * 0.24
      const b = 0.018 + 0.54 * hot + (1.26 - 0.018) * cool + sparkLift * 0.09

      const ink = light ? 0.54 : 0.96
      this.colors[c] = r * ink
      this.colors[c + 1] = g * ink
      this.colors[c + 2] = b * ink

      // High dynamic contrast between fine background spray dust and dazzling individual embers.
      const grainVisibility = 0.11 + 0.89 * (0.20 * grain + 0.80 * grain * grain)
      const sparkBoost = spark > 0 ? 1.38 : 0.92
      this.colors[c + 3] = Math.min(1, fade * this.birthStrength[i]! * grainVisibility * twinkle * sparkBoost)

      // Sprayed particles stay crisp and luminous across the plume, gently tapering near extinction.
      this.spriteScale[i] = this.baseScale[i]! * (0.84 + 0.36 * Math.exp(-age * 1.4)) * (1 - 0.30 * u * u)
    }

    // Dynamic multi-frequency cryo-volcanic outgassing pulses create living spray waves
    // that travel physically down the tail at particle velocity.
    const clock = Number.isFinite(departure) ? departure : 0
    const pulse = Math.pow(Math.max(0, Math.sin(clock * 8.4 + 0.58 * Math.sin(clock * 3.1))), 5)
    const gust = 0.5 + 0.5 * Math.sin(clock * 4.3 + 0.8)
    const strength = 0.74 + 0.26 * pulse
    this.credit += (emissionDelta * this.count) / 1.88 * (0.78 + 0.72 * pulse + 0.18 * gust)
    let births = Math.floor(this.credit + 1e-9)
    this.credit -= births

    const basis = birthBasis ?? this.flowBasis
    if (births > 0 && !birthBasis) writeCometFlowBasis(basis, table)
    const phase = clock * 2.3 + table.xyz[2]! * 0.018
    let searched = 0
    while (births > 0 && searched < this.count) {
      const i = this.cursor
      this.cursor = (i + 1) % this.count
      searched++
      if (this.active[i] !== 0) continue

      const k = i * 3
      const c = i * 4
      const grain = this.grain[i]!
      const isIon = this.ion[i]! > 0.5
      const spark = this.spark[i]!
      const jet = 1 + 0.26 * pulse * (0.45 + grain) + spark * 0.16

      // Multi-stranded filamentary spray: narrow braided ion streams + sweeping curved dust fan.
      const strand = phase + Math.floor(grain * 6) * 2.399963
      const ribbon = isIon ? 0.13 : spark > 0 ? 0.56 : 0.38
      const side1 = this.ejection[k + 1]! + ribbon * Math.cos(strand)
      const side2 = this.ejection[k + 2]! + ribbon * Math.sin(strand)
      // Differential radiation-pressure curve separates warm golden-orange dust from the electric cyan ion spine.
      const curveBias = isIon ? 0.02 : 0.19
      const force1 = 0.13 * Math.cos(strand + 0.7) + curveBias * (grain - 0.30)
      const force2 = 0.13 * Math.sin(strand + 0.7)

      this.birthTime[i] = departure
      this.birthStrength[i] = strength
      this.age[i] = 0
      this.active[i] = 1

      for (let j = 0; j < 3; j++) {
        const head = j === 0 ? headX : j === 1 ? headY : headZ
        this.positions[k + j] = this.birthPosition[k + j] =
          head +
          basis[j]! * this.aperture[k]! +
          basis[j + 3]! * this.aperture[k + 1]! +
          basis[j + 6]! * this.aperture[k + 2]!
        this.birthVelocity[k + j] =
          table.vel[j]! * 0.25 +
          jet * (basis[j]! * this.ejection[k]! + basis[j + 3]! * side1 + basis[j + 6]! * side2)
        this.birthAcceleration[k + j] = basis[j + 3]! * force1 + basis[j + 6]! * force2
      }

      this.colors[c] = 1.0
      this.colors[c + 1] = 0.78
      this.colors[c + 2] = 0.36
      this.colors[c + 3] = 0 // First upload is the real, transparent nozzle location.
      this.spriteScale[i] = this.baseScale[i]!
      births--
    }
  }
}

/**
 * Multi-layered incandescent particle comet body:
 * blazing white-gold solid nucleus + turbulent solar-gold mantle + porous Sunset Orange coma sheath.
 * x = tail axis, y = side1, z = side2.
 */
export function createCometBody(count: number) {
  const offsets = new Float32Array(count * 3)
  const alpha = new Float32Array(count)
  const tone = new Float32Array(count)
  const spriteSize = new Float32Array(count)
  const spriteScale = new Float32Array(count).fill(1)

  for (let i = 0; i < count; i++) {
    const sheath = noise(i, 251) >= 0.56
    const t = writeAperture(offsets, i, sheath)
    const k = i * 3
    const grain = noise(i, 367)
    const angle = Math.atan2(offsets[k + 2]!, offsets[k + 1]!)
    const seams = Math.pow(Math.abs(Math.sin(angle * 3 + offsets[k]! * 1.42)), 0.62)
    const texture = (0.34 + 0.66 * seams) * (0.68 + 0.32 * noise(i, 379))

    // Concentrate strong incandescent luminosity in the solid front nucleus, softening organically down the throat.
    const coreDensity = sheath ? 1 - 0.32 * t : 1 - 0.22 * t
    const rawAlpha = (sheath ? 0.60 : 0.69) * texture * (0.46 + 0.54 * Math.pow(grain, 1.25)) * coreDensity
    alpha[i] = Math.min(0.69, rawAlpha)

    // tone >= 0.72 is the blazing white-gold solid inner nucleus; lower values are luminous golden-orange coma.
    tone[i] = sheath ? 0.18 + 0.44 * grain : 0.74 + 0.26 * grain
    spriteSize[i] = 0.50 + 0.37 * grain + (grain > 0.985 ? 0.14 : 0)
  }

  return { offsets, alpha, tone, spriteSize, spriteScale }
}
