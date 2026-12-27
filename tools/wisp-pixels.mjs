import { decodePng, luminance, percentile } from './tail-probe-lib/png.mjs'

export function markerOK(png, dpr) {
  const { w, h, chans, data } = decodePng(png)
  let count = 0
  for (let y = 0; y < Math.min(60 * dpr, h); y++)
    for (let x = 0; x < Math.min(90 * dpr, w); x++) {
      const j = (y * w + x) * chans
      if (data[j] === 255 && data[j + 1] === 0 && data[j + 2] === 173) count++
    }
  return count === Math.round(32 * dpr) * Math.round(18 * dpr)
}
export function delta(a, b) {
  const x = decodePng(a),
    y = decodePng(b)
  if (x.w !== y.w || x.h !== y.h || x.chans !== y.chans) throw Error('capture changed size')
  let changed = 0
  for (let k = 0; k < x.data.length; k += x.chans)
    if (
      Math.abs(x.data[k] - y.data[k]) +
        Math.abs(x.data[k + 1] - y.data[k + 1]) +
        Math.abs(x.data[k + 2] - y.data[k + 2]) >
      15
    )
      changed++
  return changed
}
// Measure density transverse to the local silhouette via high/low level sets.
// Isolated = no 8-connected neighbour above the same low threshold.
export function profile(png) {
  const { w, h, L } = luminance(decodePng(png)),
    bg = L[0]
  const levels = []
  let isolated = 0,
    clipped = 0,
    energy = 0,
    xSum = 0,
    ySum = 0,
    core = 0,
    soft = 0,
    softSum = 0
  let left = w,
    right = 0,
    top = h,
    bottom = 0
  for (let i = 0; i < L.length; i++) L[i] = Math.abs(L[i] - bg)
  for (let i = w + 1; i < L.length - w - 1; i++) {
    const v = L[i]
    if (v < 6) continue
    const x = i % w,
      y = Math.floor(i / w)
    left = Math.min(left, x)
    right = Math.max(right, x)
    top = Math.min(top, y)
    bottom = Math.max(bottom, y)
    xSum += x * v
    ySum += y * v
    energy += v
    levels.push(v)
    if (v > 248) clipped++
    if (
      Math.max(
        L[i - w - 1],
        L[i - w],
        L[i - w + 1],
        L[i - 1],
        L[i + 1],
        L[i + w - 1],
        L[i + w],
        L[i + w + 1],
      ) < 6
    )
      isolated++
    if (v > 90) core++
    if (v < 48) {
      soft++
      softSum += v
    }
  }
  const n = levels.length,
    peak = percentile(levels, 0.995)
  return {
    bg,
    n,
    peak,
    clipped: clipped / n,
    isolated: isolated / n,
    core,
    soft,
    edge: softSum / soft / peak,
    softShare: soft / n,
    bbox: [left, top, right, bottom],
    cx: xSum / energy,
    cy: ySum / energy,
  }
}
