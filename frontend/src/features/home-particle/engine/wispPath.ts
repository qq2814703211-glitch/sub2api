// Arc-length lookup with a parallel-transport frame (XYZ, tangent, normal, binormal).
// The dolly advances in world Z on both legs; the transverse curve is retraced.
const N = 256
const stride = 12
export class WispPath {
  readonly frames = new Float64Array((N + 1) * stride)
  readonly arc = new Float64Array(N + 1)
  length = 0
  constructor(x0: number, x1: number, z0: number, z1: number, bend: number) {
    this.reset(x0, x1, z0, z1, bend)
  }
  reset(x0: number, x1: number, z0: number, z1: number, bend: number) {
    const f = this.frames,
      dir = x1 >= x0 ? 1 : -1
    let nx = 0,
      ny = 1,
      nz = 0
    for (let i = 0; i <= N; i++) {
      const u = i / N,
        k = i * stride,
        a = 2 * Math.PI * u
      f[k] = x0 + (x1 - x0) * u
      f[k + 1] = dir * bend * Math.sin(a) + 0.45 * Math.sin(Math.PI * u)
      f[k + 2] = z0 + (z1 - z0) * u
      if (i)
        this.arc[i] =
          this.arc[i - 1] +
          Math.hypot(f[k] - f[k - stride], f[k + 1] - f[k + 1 - stride], f[k + 2] - f[k + 2 - stride])
      let tx = x1 - x0,
        ty = dir * bend * 2 * Math.PI * Math.cos(a) + 0.45 * Math.PI * Math.cos(Math.PI * u),
        tz = z1 - z0
      const len = Math.hypot(tx, ty, tz)
      if (len > 1e-8) {
        tx /= len
        ty /= len
        tz /= len
      } else {
        tx = dir
        ty = tz = 0
      }
      f[k + 3] = tx
      f[k + 4] = ty
      f[k + 5] = tz
      if (i === 0 && Math.abs(ty) > 0.95) {
        nx = 1
        ny = 0
      }
      const dot = nx * tx + ny * ty + nz * tz
      nx -= dot * tx
      ny -= dot * ty
      nz -= dot * tz
      const norm = Math.hypot(nx, ny, nz) || 1
      nx /= norm
      ny /= norm
      nz /= norm
      f[k + 6] = nx
      f[k + 7] = ny
      f[k + 8] = nz
      f[k + 9] = ty * nz - tz * ny
      f[k + 10] = tz * nx - tx * nz
      f[k + 11] = tx * ny - ty * nx
    }
    this.length = this.arc[N]
  }
  sample(u: number, out: Float64Array) {
    const d = Math.max(0, Math.min(1, u)) * this.length
    let a = 0,
      b = N
    while (b - a > 1) {
      const m = (a + b) >> 1
      if (this.arc[m] <= d) a = m
      else b = m
    }
    const p = (d - this.arc[a]) / (this.arc[b] - this.arc[a] || 1),
      f = this.frames
    for (let j = 0; j < stride; j++) {
      const k = a * stride + j
      out[j] = f[k] + p * (f[k + stride] - f[k])
    }
  }
}
