/**
 * Measures the comet from rendered pixels (debug only).
 *
 * Input is a `readPixels` dump of the frame just drawn (rows bottom-up, RGBA8),
 * the nucleus's projected screen position and the tail's screen axis. Nothing is
 * read back from the plume's own parameters: every number here is a property of
 * the image, so a shader bug that shrinks the head or truncates the tail shows up.
 *
 * Method:
 *   - luminance  L = 0.2126 R + 0.7152 G + 0.0722 B (0..255);
 *   - nucleus centre: L-weighted centroid of pixels with L ≥ 0.9 × the brightest
 *     pixel within 6% of the frame width of the projected head;
 *   - nucleus diameter: from that centre, walk outward (3 px wide band) along the
 *     two directions perpendicular to the tail and straight ahead of the comet;
 *     each radius ends at the first sample with L < 0.5 × peak. Diameter = the two
 *     perpendicular radii summed. The tail side is excluded because it is lit by
 *     design;
 *   - edge falloff: 1 − mean L at 1.5 R in those three directions / peak;
 *   - tail length: march from the nucleus along the tail axis in 2 px steps. Each
 *     step scans a slice across the axis (±60°, clipped to the frame) and is lit when
 *     at least 4 samples have L ≥ 24. Length = the last lit step reached without a
 *     gap longer than 20 px (continuous occupancy; isolated stars cannot extend it);
 *   - tail half-angles: between 15% and 70% of the tail length, pixels with L ≥ 20
 *     are classed ion (B > 1.12 R) or dust (R > 1.25 B). For each slice the class's
 *     centre is its median offset across the axis and its half-width the 90th
 *     percentile of |offset − centre|; the half-angle is atan(half-width / distance),
 *     reported as the median over slices. `axisSeparationDeg` is the median angle
 *     between the two classes' centres.
 */

export interface PlumeMeasureInput {
  pixels: Uint8Array
  width: number
  height: number
  cssWidth: number
  ratio: number
  headPx: { x: number; y: number }
  back: { x: number; y: number }
  phase: string
  progress: number
}

export interface PlumeMeasurement {
  phase: string
  progress: number
  frameWidthPx: number
  nucleusDiameterPx: number
  nucleusFraction: number
  falloffAt1_5R: number
  peakLuminance: number
  peakIsFrameMax: boolean
  nucleusPx: { x: number; y: number }
  tailLengthPx: number
  tailFraction: number
  tailReachesFrameEdge: boolean
  ionHalfAngleDeg: number | null
  dustHalfAngleDeg: number | null
  axisSeparationDeg: number | null
}

function median(values: number[]): number | null {
  if (values.length === 0) return null
  const v = values.slice().sort((a, b) => a - b)
  return v[Math.floor(v.length / 2)]
}

function percentile(values: number[], q: number): number {
  const v = values.slice().sort((a, b) => a - b)
  return v[Math.min(v.length - 1, Math.floor(v.length * q))]
}

export function measurePlume(input: PlumeMeasureInput): PlumeMeasurement {
  const { pixels, width: w, height: h, ratio } = input
  const lum = (x: number, y: number): number => {
    const xi = Math.round(x)
    const yi = Math.round(y)
    if (xi < 0 || yi < 0 || xi >= w || yi >= h) return -1
    const o = ((h - 1 - yi) * w + xi) * 4
    return 0.2126 * pixels[o] + 0.7152 * pixels[o + 1] + 0.0722 * pixels[o + 2]
  }
  const rgb = (x: number, y: number): [number, number, number] | null => {
    const xi = Math.round(x)
    const yi = Math.round(y)
    if (xi < 0 || yi < 0 || xi >= w || yi >= h) return null
    const o = ((h - 1 - yi) * w + xi) * 4
    return [pixels[o], pixels[o + 1], pixels[o + 2]]
  }

  let frameMax = 0
  for (let i = 0; i < w * h; i++) {
    const o = i * 4
    const l = 0.2126 * pixels[o] + 0.7152 * pixels[o + 1] + 0.0722 * pixels[o + 2]
    if (l > frameMax) frameMax = l
  }

  const win = Math.max(8, Math.round(w * 0.06))
  let peak = 0
  for (let y = input.headPx.y - win; y <= input.headPx.y + win; y++) {
    for (let x = input.headPx.x - win; x <= input.headPx.x + win; x++) peak = Math.max(peak, lum(x, y))
  }
  let cx = 0
  let cy = 0
  let cw = 0
  for (let y = input.headPx.y - win; y <= input.headPx.y + win; y++) {
    for (let x = input.headPx.x - win; x <= input.headPx.x + win; x++) {
      const l = lum(x, y)
      if (l >= peak * 0.9) {
        cx += x * l
        cy += y * l
        cw += l
      }
    }
  }
  if (cw > 0) {
    cx /= cw
    cy /= cw
  } else {
    cx = input.headPx.x
    cy = input.headPx.y
  }

  const bl = Math.hypot(input.back.x, input.back.y) || 1
  const bx = input.back.x / bl
  const by = input.back.y / bl
  const nx = -by
  const ny = bx

  const band = (x: number, y: number, dx: number, dy: number): number => {
    // 3 px band across the walking direction.
    const px = -dy
    const py = dx
    let sum = 0
    let n = 0
    for (let k = -1; k <= 1; k++) {
      const l = lum(x + px * k, y + py * k)
      if (l >= 0) {
        sum += l
        n++
      }
    }
    return n ? sum / n : 0
  }
  const radiusAlong = (dx: number, dy: number): number => {
    for (let r = 0; r < w * 0.2; r += 0.5) {
      if (band(cx + dx * r, cy + dy * r, dx, dy) < peak * 0.5) return r
    }
    return w * 0.2
  }
  const rPlus = radiusAlong(nx, ny)
  const rMinus = radiusAlong(-nx, -ny)
  const rFront = radiusAlong(-bx, -by)
  const diameter = rPlus + rMinus
  const R = diameter / 2
  const at = (dx: number, dy: number) => band(cx + dx * R * 1.5, cy + dy * R * 1.5, dx, dy)
  const falloff = peak > 0 ? 1 - (at(nx, ny) + at(-nx, -ny) + at(-bx, -by)) / 3 / peak : 0

  // Tail length by continuous occupancy along the axis.
  const tan60 = Math.tan(Math.PI / 3)
  let tail = 0
  let lastLit = 0
  let reachedEdge = false
  for (let s = Math.max(2, R); s < w * 1.5; s += 2) {
    const ax = cx + bx * s
    const ay = cy + by * s
    if (ax < 0 || ay < 0 || ax >= w || ay >= h) {
      reachedEdge = true
      break
    }
    const half = s * tan60
    let lit = 0
    for (let t = -half; t <= half; t += 1) {
      if (lum(ax + nx * t, ay + ny * t) >= 24) {
        lit++
        if (lit >= 4) break
      }
    }
    if (lit >= 4) {
      lastLit = s
      tail = s
    } else if (s - lastLit > 20) {
      break
    }
  }
  if (reachedEdge && tail < lastLit) tail = lastLit

  // Per-class cone half-angles.
  const ionHalf: number[] = []
  const dustHalf: number[] = []
  const sep: number[] = []
  for (let s = tail * 0.15; s <= tail * 0.7; s += 8) {
    const ax = cx + bx * s
    const ay = cy + by * s
    const half = s * tan60
    const ion: number[] = []
    const dust: number[] = []
    for (let t = -half; t <= half; t += 1) {
      const c = rgb(ax + nx * t, ay + ny * t)
      if (!c) continue
      const l = 0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2]
      if (l < 20) continue
      if (c[2] > c[0] * 1.12) ion.push(t)
      else if (c[0] > c[2] * 1.25) dust.push(t)
    }
    let ionCentre: number | null = null
    let dustCentre: number | null = null
    if (ion.length >= 6) {
      ionCentre = median(ion) as number
      const spread = percentile(ion.map((t) => Math.abs(t - (ionCentre as number))), 0.9)
      ionHalf.push((Math.atan(spread / s) * 180) / Math.PI)
    }
    if (dust.length >= 6) {
      dustCentre = median(dust) as number
      const spread = percentile(dust.map((t) => Math.abs(t - (dustCentre as number))), 0.9)
      dustHalf.push((Math.atan(spread / s) * 180) / Math.PI)
    }
    if (ionCentre !== null && dustCentre !== null) {
      sep.push((Math.abs(Math.atan(dustCentre / s) - Math.atan(ionCentre / s)) * 180) / Math.PI)
    }
  }

  const css = (v: number) => Math.round((v / ratio) * 10) / 10
  const round = (v: number | null) => (v === null ? null : Math.round(v * 10) / 10)
  void rFront
  return {
    phase: input.phase,
    progress: Math.round(input.progress * 1000) / 1000,
    frameWidthPx: input.cssWidth,
    nucleusDiameterPx: css(diameter),
    nucleusFraction: Math.round((diameter / w) * 10000) / 10000,
    falloffAt1_5R: Math.round(falloff * 1000) / 1000,
    peakLuminance: Math.round(peak),
    peakIsFrameMax: peak >= frameMax - 0.5,
    nucleusPx: { x: css(cx), y: css(cy) },
    tailLengthPx: css(tail),
    tailFraction: Math.round((tail / w) * 10000) / 10000,
    tailReachesFrameEdge: reachedEdge,
    ionHalfAngleDeg: round(median(ionHalf)),
    dustHalfAngleDeg: round(median(dustHalf)),
    axisSeparationDeg: round(median(sep)),
  }
}
