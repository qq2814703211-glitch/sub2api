// Runs only in an isolated Chrome tab. Intercept the actual WebGL draw and read
// back the bound buffers, never a target, scratch array or a precomputed clock.
export function monitor() {
  const gl = window.ctx,
    stats = window.__SUB2API_PARTICLE_STATS__,
    n = stats.particleCount
  let pose = window.originPose
  const draw = gl.drawArrays.bind(gl),
    p = new Float32Array(n * 3),
    c = new Float32Array(n * 4),
    scale = new Float32Array(n)
  let draws = 0,
    verified = true,
    reading = false,
    frame = 0
  const buffers = new Map()
  function read(program, name, out) {
    const loc = gl.getAttribLocation(program, name)
    if (loc < 0) throw Error('missing attribute ' + name)
    const buf = gl.getVertexAttrib(loc, gl.VERTEX_ATTRIB_ARRAY_BUFFER_BINDING)
    if (!buffers.has(name)) buffers.set(name, buf)
    if (buffers.get(name) !== buf) throw Error('buffer replaced')
    gl.bindBuffer(gl.ARRAY_BUFFER, buf)
    if (gl.getBufferParameter(gl.ARRAY_BUFFER, gl.BUFFER_SIZE) !== out.byteLength) throw Error('buffer size')
    gl.getBufferSubData(gl.ARRAY_BUFFER, 0, out)

    for (let i = 0; i < out.length; i++) if (!Number.isFinite(out[i])) verified = false
  }
  gl.drawArrays = function (mode, start, count) {
    if (reading && mode === gl.POINTS && count === n) {
      const program = gl.getParameter(gl.CURRENT_PROGRAM),
        previous = gl.getParameter(gl.ARRAY_BUFFER_BINDING)
      try {
        read(program, 'position', p)
        read(program, 'color', c)
        read(program, 'diameter', scale)
        draws++
      } finally {
        gl.bindBuffer(gl.ARRAY_BUFFER, previous)
      }
    }
    return draw(mode, start, count)
  }
  const prev = new Float32Array(n * 3)
  let rows = [],
    coverage = 0,
    release = 1,
    arrival = 1,
    inkSpread = 0,
    visible = n,
    jump = 0,
    mid = null,
    leg = 0,
    seam = 0
  function step() {
    const k = frame % 240
    if (!k) {
      leg = Math.floor(frame / 240)
      rows = []
      release = arrival = 1
      inkSpread = 0
      coverage = 0
      visible = n
      jump = 0
      mid = null
      seam = 0
    }
    const time = (k + 1) / 20,
      z = (leg * 12 + 6.5) * 1.35,
      x = leg % 2 ? -2.56 : 2.56
    draws = 0
    reading = true
    pose = window.__homeParticleDebug.frame(0.05, 'page', window.ink)
    reading = false
    if (
      draws !== 1 ||
      !verified ||
      Math.abs(pose.seconds - (frame + 1) / 20) > 1e-5 ||
      gl.getError() !== gl.NO_ERROR
    )
      throw Error(`bad readback ${draws} ${verified} ${pose.seconds} ${frame}`)
    const target = window.samples[stats.brandSlug]
    if (!target || target.length !== p.length) throw Error('worker target missing ' + stats.brandSlug)
    const leaving = time < 6
    const transition = (time >= 1.8 && time <= 3.2) || (time >= 8.8 && time <= 10.2)
    // The endpoint samples come from actual worker replies, not the morph code.
    // Compare every point with its own stop in the world frame of that leg.
    const ax = leaving ? -x : x, az = leaving ? z - 16.2 : z
    let moving = 0, low = 1, high = 0,
      lit = 0,
      max = 0,
      sum = 0,
      sq = 0,
      hit = 0,
      inner = 0,
      outer = 0,
      radial = 0
    // Fit the mid-flight X/Z slope from the readback. Phone projection uses
    // more lateral reach; the authored Y curve remains the independent datum.
    let xx = 0, xz = 0
    if (time === 6) for (let j = 0; j < p.length; j += 3) {
      const offset = p[j + 2] - z + 8.1
      xx += offset * offset
      xz += offset * p[j]
    }
    for (let i = 0, j = 0; i < n; i++, j += 3) {
      const alpha = c[i * 4 + 3]
      if (alpha > 0 && scale[i] > 0) lit++
      if (transition || time === 11.9 || time === 0.05) {
        const error = Math.hypot(p[j] - ax - target[j] + 5.8, p[j + 1] - target[j + 1], p[j + 2] - az - target[j + 2])
        if (error > 0.12) moving++
        if (error < 0.08) hit++
        low = Math.min(low, alpha)
        high = Math.max(high, alpha)
      }
      if (time === 6) {
        const u = (p[j + 2] - z + 16.2) / 16.2
        const f = window.__section
        f[0] = (p[j + 2] - z + 8.1) * xz / (xx || 1)
        f[1] = Math.sign(x) * 1.48 * Math.sin(2 * Math.PI * u) + 0.45 * Math.sin(Math.PI * u)
        const r = Math.hypot(p[j] - f[0], p[j + 1] - f[1])
        if (r < 0.32) inner++
        if (r >= 0.64 && r < 0.96) outer++
        radial += r
      }
      if (frame) {
        const dist = Math.hypot(p[j] - prev[j], p[j + 1] - prev[j + 1], p[j + 2] - prev[j + 2])
        sum += dist
        sq += dist * dist
        max = Math.max(max, dist)
      }
    }
    if (time === 6)
      mid = {
        displacement: sum / n,
        deformation: Math.sqrt(Math.max(0, sq / n - (sum / n) ** 2)),
        inner,
        outer,
        meanRadius: radial / n,
      }
    if (time === 0.05) coverage = hit / n
    if (time === 11.9) coverage = Math.min(coverage, hit / n)
    if (transition) {
      if (leaving) release = Math.min(release, moving / n)
      else arrival = Math.min(arrival, moving / n)
      inkSpread = Math.max(inkSpread, high - low)
    }
    if (time === 12 || time === 0.05) seam = Math.max(seam, max)
    visible = Math.min(lit, visible)
    jump = Math.max(jump, max)
    prev.set(p)
    rows.push([frame + 1, pose.seconds, lit, sum / n, max, transition ? moving : null, transition ? high - low : null, stats.brandSlug])
    frame++
  }
  window.__section = new Float64Array(12)
  window.__measure = {
    advance(to) {
      while (frame < to) step()
      return [frame, pose.seconds, stats.brandSlug]
    },
    raw() {
      const binary = (a) => {
        const b = new Uint8Array(a.buffer)
        let s = ''
        for (let i = 0; i < b.length; i += 8192) s += String.fromCharCode(...b.subarray(i, i + 8192))
        return btoa(s)
      }
      return {
        frame,
        position: binary(p),
        color: binary(c),
        diameter: binary(scale),
        camera: pose.camera,
        projection: pose.projection,
        subject: pose.subject,
      }
    },
    end() {
      return {
        rows,
        seam,
        values: {
          ids: n,
          visible,
          release,
          arrival,
          inkSpread,
          coverage,
          jump,
          frames: rows.length,
          readback: verified,
          ...mid,
        },
      }
    },
  }
  return { count: n, bytes: stats.geometryBytes, programs: pose.programs }
}