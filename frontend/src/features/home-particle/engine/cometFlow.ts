import type { EmissionTable } from './ParticleEngine'

/**
 * World solar wind bends the depth-heavy path tangent into an oblique jet.
 * Absolute birth position supplies a continuous phase, including across beats.
 * No camera, retained orientation, table mutation or per-call allocation.
 */
export function writeCometFlowBasis(out: Float64Array, table: EmissionTable): void {
  writeCometFlowBasisFromAxis(out, table.xyz[0], table.xyz[2], table.axis[0], table.axis[1], table.axis[2])
}

/** Same wind/roll frame for an exact path tangent, independent of actual speed. */
export function writeCometFlowBasisFromAxis(
  out: Float64Array, headX: number, headZ: number, axisX: number, axisY: number, axisZ: number
): void {
  const phase = headZ * 0.028 + headX * 0.065
  // Keep the full signed 3D tangent direction (no constant y/z bias), while
  // compressing extreme Z-only camera-pursuit dominance gently so the oblique
  // jet stays legible on screen and still flips cleanly (>=120 deg) when X reverses.
  const lateral = Math.hypot(axisX, axisY)
  const x = axisX
  const y = axisY
  let z = axisZ
  if (lateral > 1e-6 && Math.abs(axisZ) > lateral * 0.55) {
    // Compress excessive Z-depth dominance while strictly preserving the sign of (axisX, axisY, axisZ)
    // and never injecting any constant bias on y or z.
    z = Math.sign(axisZ) * lateral * 0.55
  }
  const rawLen = Math.hypot(x, y, z)
  let ax: number
  let ay: number
  let az: number
  if (rawLen > 1e-9) {
    ax = x / rawLen
    ay = y / rawLen
    az = z / rawLen
  } else {
    ax = -1
    ay = 0
    az = 0
  }
  // Construct orthonormal transverse basis via cross(worldUp, axis).
  // When axis is nearly parallel to +/-worldUp, switch to a backup reference axis (1, 0, 0).
  let ux: number
  let uy: number
  let uz: number
  const upCrossLen = Math.hypot(az, ax)
  if (upCrossLen > 1e-6) {
    ux = az / upCrossLen
    uy = 0
    uz = -ax / upCrossLen
  } else {
    // cross((1, 0, 0), axis) = (0, -az, ay)
    const refLen = Math.hypot(az, ay) || 1
    ux = 0
    uy = -az / refLen
    uz = ay / refLen
  }
  // Right-handed third axis: v = cross(axis, u)
  const vx = ay * uz - az * uy
  const vy = az * ux - ax * uz
  const vz = ax * uy - ay * ux
  const roll = 0.18 * Math.sin(phase * 0.7)
  const c = Math.cos(roll), s = Math.sin(roll)
  out[0] = ax; out[1] = ay; out[2] = az
  out[3] = ux * c + vx * s; out[4] = uy * c + vy * s; out[5] = uz * c + vz * s
  out[6] = vx * c - ux * s; out[7] = vy * c - uy * s; out[8] = vz * c - uz * s
}
