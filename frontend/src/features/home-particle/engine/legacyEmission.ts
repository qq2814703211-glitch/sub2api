// Historical arithmetic for standalone reference tests. Never imported by the renderer.
import { Matrix4, Quaternion, Vector3 } from 'three'

import {
  clamp01,
  createInitialScatterTargets,
  createVoxSpaceIconOrbitField,
  smootherStep,
  type VoxSpaceIconHoldPose,
  type VoxSpaceIconOrbitField,
  type VoxSpacePointerField,
} from '../vendor/voxspace-math'

import { EmittedTail, createCometBody } from './emittedTail'
import { type Point3 } from './choreography'

import {
  AMPLITUDE_X,
  GATHER_SECONDS,
  HEAD_CORE_RADIUS,
  HEAD_CORE_SHARE,
  HOLD_SECONDS,
  LEG_SECONDS,
  POINTER_RADIUS,
  SCATTER_SECONDS,
  TAIL_DUST_LIFE_MAX,
  TAIL_DUST_LIFE_MIN,
  TAIL_DUST_REACH_MAX,
  TAIL_DUST_REACH_MIN,
  TAIL_ENTRAIN,
  TAIL_FADE_POWER,
  TAIL_FILL,
  TAIL_ION_LIFE_MAX,
  TAIL_ION_LIFE_MIN,
  TAIL_ION_NARROW,
  TAIL_ION_REACH_MAX,
  TAIL_ION_REACH_MIN,
  TAIL_ION_SHARE,
  TAIL_SECONDS,
  TAIL_SPEED_JITTER,
  TAIL_SPREAD,
} from './constants'

import type { ChoreographyOptions, CometPhase } from './types'

const SPACE_TIMING = {
  legSeconds: LEG_SECONDS,
  gatherSeconds: GATHER_SECONDS,
  holdSeconds: HOLD_SECONDS,
  scatterSeconds: SCATTER_SECONDS,
}

const FOLLOW_TRAVEL = 0.055
const FOLLOW_GATHER = 0.1
const FOLLOW_HOLD = 0.105
const FOLLOW_SCATTER = 0.085

interface EngineScratch {
  emittedTail: EmittedTail
  body: ReturnType<typeof createCometBody>
  /** Current flow frame; the upcoming frame is latched before scatter infall. */
  bodyBasis: Float64Array
  targetBasis: Float64Array
  /** Exact direction sampling uses the same timings and the state's live X amplitude. */
  flowMotionOptions: ChoreographyOptions
  /** Keeps departure births and the body on the analytic path after a scatter seam. */
  departureFrameReady: boolean
  /** Persistent particle → body identity; assigned only at the scatter seam. */
  coreAssignment: Uint32Array
  sourceOrder: Uint32Array
  coreOrder: Uint32Array
  sourceRadii: Float64Array
  coreRadii: Float64Array
  localReassemblies: number
  bodyRotation: Quaternion
  bodyTargetRotation: Quaternion
  bodyFrame: Matrix4
  bodyFrameReady: boolean
  positions: Float32Array
  velocities: Float32Array
  /** RGBA vertex colours; alpha is the actual lifetime visibility channel. */
  colors: Float32Array
  tailBirthPosition: Float32Array
  tailBirthVelocity: Float32Array
  tailReady: Uint8Array
  shapeFrom: Float32Array
  shapeAlpha: Float32Array
  /** Reused transition result: XYZ, alpha, glyph commitment, fragment warmth. */
  transitionOut: Float64Array
  pointerOffset: Float32Array
  /**
   * Seconds since each tail particle was born, and how long it gets to live.
   *
   * This pair *is* the model. Age advances by the frame's own delta, and when it
   * reaches `tailLife` the particle dies and is recycled at the nucleus — which is
   * why the plume has a moving population instead of a fixed set of slots. There is
   * no ring buffer and no allocation: the death is a reset of one float.
   */
  tailLife: Float32Array
  tailAge: Float32Array
  /**
   * World units a particle covers along its own birth axis over its whole life.
   *
   * Stored as a reach rather than a speed so the plume's length cannot re-couple to
   * lifetime (see `TAIL_DUST_REACH_MIN`). The speed is `reach / life`, recomputed
   * where it is used.
   */
  tailReach: Float32Array
  /**
   * The particle's ejection direction, baked as a unit vector in the birth frame:
   * `(cos θ, sin θ·cos φ, sin θ·sin φ)`, `count * 3`.
   *
   * Baked in the birth frame, not in world space, because the frame rotates with the
   * head — the cone has to be carried along and re-referenced each frame, and storing
   * world-space directions would freeze the spray in the direction the comet happened
   * to be facing when the particle was born.
   */
  tailCone: Float32Array
  /** `1` for the ion population, `0` for dust. Selects the tint and the cone width. */
  tailIon: Uint8Array
  /** Stable per-particle phase for the shimmer term. */
  tailSeed: Float32Array
  /**
   * Offsets inside the nucleus, `count * 3`.
   *
   * Every particle's birth point sits somewhere in this ball rather than at one exact
   * point. For the core particles that is what stops the nucleus drawing as a flat
   * machined disc; for the tail particles it is the emission aperture, and it is what
   * keeps the plume's root from being a single bright pixel.
   */
  headOffset: Float32Array
  /** Glyph anchors in subject space for the brand being assembled. */
  glyphTargets: Float32Array
  glyphStrokeDepth: Float32Array
  /** The emission table the tail particles index by age. See {@link EmissionTable}. */
  tailTable: EmissionTable
  /** Per-frame radial drift of the internal glyph flow. */
  iconOrbitOffsets: Float32Array
  iconOrbitField: VoxSpaceIconOrbitField
  iconHoldPose: VoxSpaceIconHoldPose
  pointerField: VoxSpacePointerField
  /** Reused vectors — the frame loop must not construct any. */
  vecA: Vector3
  vecB: Vector3
  /** Reused sample target for the emission table walk. */
  probePoint: Point3
  inverseRotation: Quaternion
}

/**
 * The head's past, baked per frame into everything a tail particle needs to know
 * about the instant it was born.
 *
 * Uniform TIME, and deliberately no longer uniform arc length. The arc-length
 * resampling the old tail used existed to give a rigid ribbon a length that did not
 * depend on the head's speed; under V2 that job belongs to the inherited birth
 * velocity (see `TAIL_ENTRAIN`), so this table only has to answer two questions —
 * where was the head, and how fast was it moving, when this particle left it.
 *
 * Every array is `probeCount * 3` and preallocated; `writeEmissionTable` refills them
 * in place. Split out of `EngineScratch` so the emission kernel can be unit-tested
 * against a synthetic path with no WebGL anywhere near it.
 */
export interface EmissionTable {
  /** Absolute subject-space head position at each probe, newest first. */
  xyz: Float32Array
  /** **Forward** head velocity at each probe, from a central difference. */
  vel: Float32Array
  /** Unit backward tangent — the axis the spray opens around. */
  axis: Float32Array
  /** First basis vector of the plane normal to `axis`. */
  side1: Float32Array
  /** Second basis vector, `cross(axis, side1)`. */
  side2: Float32Array
  /** Probes actually populated, `2 <= probeCount <= TAIL_PROBE_COUNT`. */
  probeCount: number
  /** Seconds of the past the table spans. Always `TAIL_SECONDS`. */
  spanSeconds: number
}

/**
 * A decorrelated 0..1 roll for a particle, from an integer index and a salt.
 *
 * The obvious way to scatter a per-particle attribute is another golden-ratio
 * term — `frac(i * 3 * PHI)`, `frac(i * 7 * PHI)` and so on. That is wrong, and
 * wrong in a way that looks fine in every scalar test: `frac(i * k * PHI)` is a
 * *deterministic function of* `frac(i * PHI)`, because `3 * frac(i*PHI)` differs
 * from `frac(3*i*PHI)` by an integer. So the tail's radius, angle, spin and
 * shimmer all ended up being functions of its position. The result was a perfectly
 * ordered helix — the on-screen read was a stack of concentric ellipse outlines, a
 * machined coil, and the only way to see it was to look at a rendered frame.
 *
 * An avalanche hash gives what the golden ratio cannot: a roll that is
 * independent of the position roll and of the other attributes.
 */
function hash01(index: number, salt: number): number {
  let h = Math.imul(index ^ salt, 0x9e3779b1)
  h ^= h >>> 15
  h = Math.imul(h, 0x85ebca6b)
  h ^= h >>> 13
  h = Math.imul(h, 0xc2b2ae35)
  h ^= h >>> 16
  return (h >>> 0) / 4294967296
}

export function createEngineScratch(count: number, tailSampleCount: number): EngineScratch {
  const tailLife = new Float32Array(count)
  const tailAge = new Float32Array(count)
  const tailReach = new Float32Array(count)
  const tailCone = new Float32Array(count * 3)
  const tailIon = new Uint8Array(count)
  const tailSeed = new Float32Array(count)
  const headOffset = new Float32Array(count * 3)
  const golden = 0.6180339887498949
  const coreCount = Math.floor(count * HEAD_CORE_SHARE)

  // Distinct salts, so no two attributes can fall into step with each other. The
  // earlier version of this file derived every attribute from the same golden-ratio
  // sequence, which made the radius, angle and spin all functions of the particle's
  // position — the tail rendered as a machined helix. Any two attributes that must be
  // independent need different salts.
  const LIFE_SALT = 0x7feb352d
  const REACH_SALT = 0xa511e9b3
  const THETA_SALT = 0x1b56c4e9
  const PHI_SALT = 0x27d4eb2f
  const ION_SALT = 0x68e31da4
  const JITTER_SALT = 0x846ca68b
  const SEED_SALT = 0x9e3779b9
  const CORE_X_SALT = 0x2545f491
  const CORE_Y_SALT = 0x9e3779b1
  const CORE_Z_SALT = 0x85ebca6b

  for (let i = 0; i < count; i++) {
    tailSeed[i] = hash01(i, SEED_SALT)

    if (i < coreCount) {
      // A concentrated nucleus inside a sparse coma, with no uniform bright rim.
      const r = HEAD_CORE_RADIUS * Math.pow(hash01(i, CORE_X_SALT), 0.72)
      const cosTheta = hash01(i, CORE_Y_SALT) * 2 - 1
      const phi = hash01(i, CORE_Z_SALT) * Math.PI * 2
      const sinTheta = Math.sqrt(Math.max(0, 1 - cosTheta * cosTheta))
      headOffset[i * 3] = r * sinTheta * Math.cos(phi)
      headOffset[i * 3 + 1] = r * sinTheta * Math.sin(phi)
      headOffset[i * 3 + 2] = r * cosTheta
      // Core particles live forever and never move under the emission model: they are
      // the nucleus, not the plume. A zero life with a zero reach leaves them parked
      // on the birth point, and `integrate()` blends the core in by index instead.
      tailLife[i] = 0
      tailReach[i] = 0
      continue
    }

    const ion = hash01(i, ION_SALT) < TAIL_ION_SHARE
    tailIon[i] = ion ? 1 : 0

    // Uniform lives within the class. A single shared lifetime would make every
    // particle the same age, and the plume would pulse as one slab breathing in and
    // out instead of showing newborn and dying material at once.
    const lifeMin = ion ? TAIL_ION_LIFE_MIN : TAIL_DUST_LIFE_MIN
    const lifeMax = ion ? TAIL_ION_LIFE_MAX : TAIL_DUST_LIFE_MAX
    const life = lifeMin + hash01(i, LIFE_SALT) * (lifeMax - lifeMin)
    tailLife[i] = life

    // A reach, not a speed — see `TAIL_DUST_REACH_MIN`. Jittered so the fade edge is
    // a soft band rather than a mathematically exact disc.
    const reachMin = ion ? TAIL_ION_REACH_MIN : TAIL_DUST_REACH_MIN
    const reachMax = ion ? TAIL_ION_REACH_MAX : TAIL_DUST_REACH_MAX
    const reach = reachMin + hash01(i, REACH_SALT) * (reachMax - reachMin)
    tailReach[i] = reach * (1 + (hash01(i, JITTER_SALT) - 0.5) * 2 * TAIL_SPEED_JITTER)

    // Age starts spread uniformly through life, which is the steady state the running
    // engine converges to. Starting every particle at age 0 would open the page with
    // one synchronised wave of newborns collapsing to nothing 2.5 s in — a visible
    // pulse on first paint, exactly where nobody is watching for a defect.
    tailAge[i] = (((i - coreCount) * golden + 0.5) % 1) * life

    // The ejection cone. `sin(theta)` is raised to `TAIL_FILL` so the angles crowd
    // toward the axis — a bright spine inside a thinning envelope, rather than the
    // uniform-density cloud a plain `sqrt` gives or the hollow shell a uniform roll
    // in `sin(theta)` gives. Ion particles get a proportionally narrower cone.
    const spread = TAIL_SPREAD * (ion ? TAIL_ION_NARROW : 1)
    const sinTheta = spread * Math.pow(hash01(i, THETA_SALT), TAIL_FILL)
    const cosTheta = Math.sqrt(Math.max(0, 1 - sinTheta * sinTheta))
    const phi = hash01(i, PHI_SALT) * Math.PI * 2
    tailCone[i * 3] = cosTheta
    tailCone[i * 3 + 1] = sinTheta * Math.cos(phi)
    tailCone[i * 3 + 2] = sinTheta * Math.sin(phi)

    // The emission aperture: a ball around the nucleus, so the plume's root is a
    // volume and not one bright pixel. Uniform in direction, cubed-root in radius.
    const r = HEAD_CORE_RADIUS * Math.cbrt(hash01(i, CORE_X_SALT))
    const cosY = hash01(i, CORE_Y_SALT) * 2 - 1
    const phiY = hash01(i, CORE_Z_SALT) * Math.PI * 2
    const sinY = Math.sqrt(Math.max(0, 1 - cosY * cosY))
    headOffset[i * 3] = r * sinY * Math.cos(phiY)
    headOffset[i * 3 + 1] = r * sinY * Math.sin(phiY)
    headOffset[i * 3 + 2] = r * cosY
  }

  return {
    emittedTail: new EmittedTail(Math.max(1, Math.floor(count * 2.7))),
    body: createCometBody(count),
    bodyBasis: new Float64Array([1, 0, 0, 0, 1, 0, 0, 0, 1]),
    targetBasis: new Float64Array(9),
    flowMotionOptions: { ...SPACE_TIMING, brandCount: 1, amplitudeX: AMPLITUDE_X, swayY: 0, swayZ: 0 },
    departureFrameReady: false,
    coreAssignment: Uint32Array.from({ length: count }, (_, i) => i),
    sourceOrder: new Uint32Array(count),
    coreOrder: new Uint32Array(count),
    sourceRadii: new Float64Array(count),
    coreRadii: new Float64Array(count),
    localReassemblies: 0,
    bodyRotation: new Quaternion(),
    bodyTargetRotation: new Quaternion(),
    bodyFrame: new Matrix4(),
    bodyFrameReady: false,
    // The opening frame is a wide scatter that the spring pulls into the first
    // comet, so the background assembles itself instead of popping into being.
    positions: createInitialScatterTargets(count),
    velocities: new Float32Array(count * 3),
    colors: new Float32Array(count * 4),
    tailBirthPosition: new Float32Array(count * 3),
    tailBirthVelocity: new Float32Array(count * 3),
    tailReady: new Uint8Array(count),
    shapeFrom: new Float32Array(count * 3),
    shapeAlpha: new Float32Array(count),
    transitionOut: new Float64Array(6),
    pointerOffset: new Float32Array(count * 3),
    tailLife,
    tailAge,
    tailReach,
    tailCone,
    tailIon,
    tailSeed,
    headOffset,
    glyphTargets: new Float32Array(count * 3),
    glyphStrokeDepth: new Float32Array(count),
    tailTable: createEmissionTable(tailSampleCount),
    iconOrbitOffsets: new Float32Array(count * 3),
    iconOrbitField: createVoxSpaceIconOrbitField(count),
    iconHoldPose: { rotationX: 0, rotationY: 0, rotationZ: 0, toneScale: 0 },
    pointerField: {
      localX: 0,
      localY: 0,
      localZ: 0,
      radius: POINTER_RADIUS,
      radiusSq: POINTER_RADIUS * POINTER_RADIUS,
      time: 0,
    },
    vecA: new Vector3(),
    vecB: new Vector3(),
    probePoint: { x: 0, y: 0, z: 0 },
    inverseRotation: new Quaternion(),
  }
}

/**
 * Allocate an emission table. Every buffer is allocated here and only here, so the
 * frame loop can refill it without touching the allocator.
 *
 * `probeCount` comes from the quality profile's `tailSampleCount`, which the ladder
 * already varies from 48 to 96. Those numbers used to be "how many points along the
 * rigid ribbon", which needed to be dense because the ribbon's shape was drawn by
 * linear interpolation between them. Now they are the resolution of the emission
 * table's *time* axis, and what needs to be dense is the sampling of the head's
 * velocity, since a coarse table makes a particle born mid-turn inherit a velocity
 * from a different part of the curve. 48 is still enough: the fastest the head moves
 * is 5.0 u/s, and 3.2 s / 48 probes is a 0.067 s step, over which the head travels at
 * most 0.33 units — an order of magnitude below the plume's own width, so the
 * misinheritance is smaller than the tail.
 */
export function createEmissionTable(probeCount: number): EmissionTable {
  const n = Math.max(2, Math.floor(probeCount))
  return {
    xyz: new Float32Array(n * 3),
    vel: new Float32Array(n * 3),
    axis: new Float32Array(n * 3),
    side1: new Float32Array(n * 3),
    side2: new Float32Array(n * 3),
    probeCount: n,
    spanSeconds: TAIL_SECONDS,
  }
}

/** The blend weight between the comet shape and the glyph shape, for a phase. */
export function glyphMixFor(phase: CometPhase, progress: number): number {
  switch (phase) {
    case 'travel':
      return 0
    case 'gather':
      return smootherStep(clamp01(progress))
    case 'hold':
      return 1
    default:
      return 1 - smootherStep(clamp01(progress))
  }
}

/** Spring stiffness for a phase. Exported so the tests can pin the ordering that
 *  makes a held glyph read as solid: hold > gather > scatter > travel. */
export function followSpeedFor(phase: CometPhase): number {
  switch (phase) {
    case 'hold':
      return FOLLOW_HOLD
    case 'gather':
      return FOLLOW_GATHER
    case 'scatter':
      return FOLLOW_SCATTER
    default:
      return FOLLOW_TRAVEL
  }
}

/**
 * Fill `table` with the head's recent past, newest first, at uniform TIME.
 *
 * `source` is the choreography's `sampleTrail(delay, out)`. Working through a
 * callback rather than reaching for the engine's own choreography is what lets the
 * whole emission kernel be tested against a synthetic path in jsdom — and the kernel
 * is where every interesting number in the new tail lives.
 *
 * `probePoint` is a caller-owned scratch `Point3`, so this allocates nothing.
 *
 * Three passes, all in place:
 *   1. positions, at uniform time back from the head
 *   2. **forward** velocities, from a central difference — forward because the tail
 *      particle's position is `birthPos + birthVelocity * age`, and getting this sign
 *      wrong turns the plume inside out (it trails at twice the head speed instead of
 *      co-moving, and the visible length collapses to a few units)
 *   3. per-probe unit backward tangent and an orthonormal basis normal to it, which is
 *      the frame the ejection cone is expressed in
 *
 * The basis is built from a fixed reference vector chosen per probe rather than from
 * the world up axis unconditionally: at the S-curve's extremes the tangent is nearly
 * parallel to `+X`, and crossing that with `+Y` would still work, but the cross
 * degenerates to zero on a path that happened to be vertical. Picking whichever of
 * `+Y` / `+X` is further from parallel keeps the basis well-conditioned everywhere the
 * head can go, at the cost of one comparison.
 */
export function fillEmissionTable(
  table: EmissionTable,
  source: { sampleTrail(delaySeconds: number, out: Point3): void },
  probePoint: Point3,
): void {
  const n = table.probeCount
  const { xyz, vel, axis, side1, side2 } = table
  const span = table.spanSeconds
  const step = span / Math.max(1, n - 1)

  // Pass 1: the path at uniform time.
  for (let k = 0; k < n; k++) {
    source.sampleTrail(k * step, probePoint)
    xyz[k * 3] = probePoint.x
    xyz[k * 3 + 1] = probePoint.y
    xyz[k * 3 + 2] = probePoint.z
  }

  // Pass 2 + 3 in one walk: the central difference needs neighbours, and the axis is
  // just the negated unit velocity, so both come out of the same three points.
  for (let k = 0; k < n; k++) {
    const hi = (k === 0 ? 0 : k - 1) * 3
    const lo = (k === n - 1 ? n - 1 : k + 1) * 3
    // `hi` is the *newer* probe (smaller delay) and `lo` the older, so
    // (newer - older) / elapsed is the forward velocity. The endpoints reuse their
    // single available neighbour, which halves the span; both are so far down the
    // tail (>= 2 s old) that the difference is invisible.
    const elapsed = (k === 0 || k === n - 1 ? 1 : 2) * step
    const vx = (xyz[hi] - xyz[lo]) / elapsed
    const vy = (xyz[hi + 1] - xyz[lo + 1]) / elapsed
    const vz = (xyz[hi + 2] - xyz[lo + 2]) / elapsed
    vel[k * 3] = vx
    vel[k * 3 + 1] = vy
    vel[k * 3 + 2] = vz

    const speed = Math.sqrt(vx * vx + vy * vy + vz * vz)
    let ax: number
    let ay: number
    let az: number
    if (speed > 1e-6) {
      // Backward: the plume is left behind the direction of travel.
      ax = -vx / speed
      ay = -vy / speed
      az = -vz / speed
    } else {
      // A held glyph pins the head, so its velocity is genuinely zero and there is no
      // tangent to derive. Fall back to the world X axis rather than dividing by ~0 —
      // any unit vector is as good as any other here, because the emission model is
      // gated off by `glyphMix` in exactly these phases (see `integrate`).
      ax = -1
      ay = 0
      az = 0
    }
    axis[k * 3] = ax
    axis[k * 3 + 1] = ay
    axis[k * 3 + 2] = az

    // An orthonormal pair spanning the plane normal to the axis.
    const rx = Math.abs(ay) < 0.9 ? 0 : 1
    const ry = Math.abs(ay) < 0.9 ? 1 : 0
    const rz = 0
    let s1x = ry * az - rz * ay
    let s1y = rz * ax - rx * az
    let s1z = rx * ay - ry * ax
    const s1Len = Math.sqrt(s1x * s1x + s1y * s1y + s1z * s1z)
    if (s1Len > 1e-6) {
      s1x /= s1Len
      s1y /= s1Len
      s1z /= s1Len
    } else {
      s1x = 1
      s1y = 0
      s1z = 0
    }
    side1[k * 3] = s1x
    side1[k * 3 + 1] = s1y
    side1[k * 3 + 2] = s1z
    // The second basis vector is a cross product of two unit, orthogonal vectors, so
    // it is already unit length and needs no normalisation.
    side2[k * 3] = ay * s1z - az * s1y
    side2[k * 3 + 1] = az * s1x - ax * s1z
    side2[k * 3 + 2] = ax * s1y - ay * s1x
  }
}

/**
 * The lifetime falloff: 1 at birth, exactly 0 at the end of life, monotone between.
 *
 * `(1 - u) ** TAIL_FADE_POWER` rather than a smoothstep or a linear ramp because the
 * requirement is a *gradual* fade to nothing, and this form cannot overshoot: the
 * value is 0 at `u = 1` by construction, so a recycled particle is invisible on the
 * frame it is reused rather than popping. The exponent below 1 front-loads the decay,
 * which reads as material already cooling as it leaves the nucleus.
 *
 * Clamped on both sides: `u` comes from a division by `life`, and a recycled particle
 * whose `life` was somehow 0 would otherwise push a negative base into `Math.pow` and
 * write a NaN into the colour buffer, which blanks the whole cloud for a frame.
 */
export function tailFade(u: number): number {
  // Non-finite `u` cannot be clamped meaningfully, and returning 1 for a NaN would
  // leave a permanently bright particle stuck in the plume. Invisible is the safe
  // failure: the worst case is one missing point, not a glowing artefact.
  if (!Number.isFinite(u)) return 0
  const w = 1 - clamp01(u)
  return w <= 0 ? 0 : Math.pow(w, TAIL_FADE_POWER)
}

/**
 * Where one tail particle sits, in subject space, from its own baked numbers.
 *
 *     p = head(age) + headVelocity(age)·age·ENTRAIN
 *       + apertureOffset
 *       + (axis·cosθ + side1·sinθcosφ + side2·sinθsinφ) · reach · (age/life)
 *
 * Extracted so the emission model — the thing the user actually complained about — is
 * asserted as arithmetic rather than inspected in a screenshot. Nothing here touches
 * WebGL, and the axial profile and age histogram in the acceptance data are produced
 * by running this function over the scratch arrays.
 *
 * Writes `out[0..2]`. Allocation-free.
 */
export function writeTailParticlePosition(
  table: EmissionTable,
  age: number,
  life: number,
  reach: number,
  coneX: number,
  coneY: number,
  coneZ: number,
  jitterX: number,
  jitterY: number,
  jitterZ: number,
  out: Float32Array,
): void {
  const n = table.probeCount
  const { xyz, vel, axis, side1, side2 } = table
  const span = table.spanSeconds
  const step = span / Math.max(1, n - 1)

  // Sanitise every scalar first. These come from a float accumulator in the frame loop,
  // and a single NaN reaching the colour buffer blanks the entire cloud for a frame —
  // so the failure has to be local to one particle, not global. `age` is clamped into
  // the table rather than rejected, since 0 is a legitimate "just born" reading.
  const safeAge = Number.isFinite(age) ? clampTo(age, span) : 0
  const safeLife = Number.isFinite(life) ? life : 0
  const safeReach = Number.isFinite(reach) ? reach : 0

  // Locate the birth instant on the table's time axis, then lerp. The clamp is the
  // reason `TAIL_SECONDS` has to exceed the longest life: a clamped probe would pin a
  // whole column of dying particles onto a *fresher* point of the path and they would
  // visibly snap toward the head as they faded.
  const f = safeAge / step
  const k = Math.min(n - 2, Math.floor(f))
  const t = f - k
  const a = k * 3
  const b = (k + 1) * 3

  const px = xyz[a] + (xyz[b] - xyz[a]) * t
  const py = xyz[a + 1] + (xyz[b + 1] - xyz[a + 1]) * t
  const pz = xyz[a + 2] + (xyz[b + 2] - xyz[a + 2]) * t

  // The inherited birth velocity. This is what keeps the plume's visible length from
  // tracking the head's speed — see `TAIL_ENTRAIN`.
  const vx = vel[a] + (vel[b] - vel[a]) * t
  const vy = vel[a + 1] + (vel[b + 1] - vel[a + 1]) * t
  const vz = vel[a + 2] + (vel[b + 2] - vel[a + 2]) * t
  const drift = safeAge * TAIL_ENTRAIN

  // The ejection cone, re-referenced into the birth frame every frame: the cone turns
  // with the comet instead of staying frozen in the direction it was pointing.
  const sx = axis[a] + (axis[b] - axis[a]) * t
  const sy = axis[a + 1] + (axis[b + 1] - axis[a + 1]) * t
  const sz = axis[a + 2] + (axis[b + 2] - axis[a + 2]) * t
  const ux = side1[a] + (side1[b] - side1[a]) * t
  const uy = side1[a + 1] + (side1[b + 1] - side1[a + 1]) * t
  const uz = side1[a + 2] + (side1[b + 2] - side1[a + 2]) * t
  const wx = side2[a] + (side2[b] - side2[a]) * t
  const wy = side2[a + 1] + (side2[b + 1] - side2[a + 1]) * t
  const wz = side2[a + 2] + (side2[b + 2] - side2[a + 2]) * t

  // Distance covered along the birth axis, in world units: the particle's own reach,
  // reached at its own death, so `life` drops out and the fade edge stays coherent.
  const travelled = safeLife > 1e-6 ? safeReach * clamp01(safeAge / safeLife) : 0

  out[0] = px + vx * drift + jitterX + (sx * coneX + ux * coneY + wx * coneZ) * travelled
  out[1] = py + vy * drift + jitterY + (sy * coneX + uy * coneY + wy * coneZ) * travelled
  out[2] = pz + vz * drift + jitterZ + (sz * coneX + uz * coneY + wz * coneZ) * travelled
}

/** Advance a particle from its latched birth frame, never from its previous glyph pose. */
export function advanceEmittedTail(s: EngineScratch, i: number, delta: number, out: Float32Array): number {
  const life = s.tailLife[i]
  if (!(life > 0)) return 0
  const idx = i * 3
  let age = s.tailAge[i] + Math.max(0, delta)
  const recycled = age >= life
  if (recycled) age %= life
  s.tailAge[i] = age

  if (!s.tailReady[i] || recycled) {
    const table = s.tailTable
    const f = Math.min(table.probeCount - 1, (age / table.spanSeconds) * (table.probeCount - 1))
    const a = Math.min(table.probeCount - 2, Math.floor(f)) * 3
    const t = f - a / 3
    const speed = s.tailReach[i] / life
    for (let j = 0; j < 3; j++) {
      const k = a + j
      const b = k + 3
      const origin = table.xyz[k] + (table.xyz[b] - table.xyz[k]) * t
      const velocity = table.vel[k] + (table.vel[b] - table.vel[k]) * t
      const axis = table.axis[k] + (table.axis[b] - table.axis[k]) * t
      const side1 = table.side1[k] + (table.side1[b] - table.side1[k]) * t
      const side2 = table.side2[k] + (table.side2[b] - table.side2[k]) * t
      s.tailBirthPosition[idx + j] = origin + s.headOffset[idx + j]
      s.tailBirthVelocity[idx + j] =
        velocity * TAIL_ENTRAIN +
        speed * (axis * s.tailCone[idx] + side1 * s.tailCone[idx + 1] + side2 * s.tailCone[idx + 2])
      s.pointerOffset[idx + j] = 0
      s.velocities[idx + j] = 0
    }
    s.tailReady[i] = 1
  }
  for (let j = 0; j < 3; j++) {
    out[j] = s.tailBirthPosition[idx + j] + s.tailBirthVelocity[idx + j] * age
  }
  return tailFade(age / life)
}

/** Clamp `v` into `[0, hi]`, mapping NaN and negatives to 0. */
function clampTo(v: number, hi: number): number {
  if (!(v > 0)) return 0
  return v < hi ? v : hi
}
