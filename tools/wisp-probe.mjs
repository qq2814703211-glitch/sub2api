#!/usr/bin/env node
import { mkdirSync, writeFileSync, readFileSync, existsSync } from 'node:fs'
import { resolve, join } from 'node:path'
import { gzipSync } from 'node:zlib'
import { createServer } from 'node:net'
import { launchChrome, connect, CDP, sleep } from './tail-probe-lib/cdp.mjs'
import { encodePng, percentile } from './tail-probe-lib/png.mjs'
import { markerOK, profile, delta } from './wisp-pixels.mjs'
import { monitor } from './wisp-page.mjs'
import { judgeWisp } from '../frontend/src/features/home-particle/engine/wispEvidence.ts'
const opts = Object.fromEntries(
  process.argv.slice(2).map((x) => {
    const [k, ...v] = x.slice(2).split('=')
    return [k, v.join('=') || true]
  }),
)
function pixelVerdict(p) {
  return !(p.n > 100 && p.peak > 45)
    ? 'blank'
    : p.clipped > 0.015
      ? 'overexposed'
      : p.softShare < 0.05
        ? 'hard'
        : 'visible'
}
function self() {
  const valid = {
    ids: 100,
    visible: 100,
    release: 1,
    arrival: 1,
    inkSpread: 0.25,
    meanRadius: 0.4,
    coverage: 1,
    isolated: 0.01,
    edge: 0.2,
    displacement: 0.2,
    deformation: 0.02,
    jump: 0.25,
    frames: 240,
    paired: 8,
    fresh: true,
    marker: true,
    readback: true,
  }
  const cases = {
    stationary: { displacement: 0 },
    transparent: { visible: 0 },
    discontinuous: { jump: 5 },
    rigid: { deformation: 0 },
    dispersed: { isolated: 0.8 },
    'partial release': { release: 0.3 },
    'partial arrival': { arrival: 0.5 },
    'swept ink': { inkSpread: 0.81 },
    'wide section': { meanRadius: 5 },
    glyph: { coverage: 0 },
    invalid: { marker: false },
    'hard edge': { edge: 1 },
    'numeric-only': {},
  }
  for (const [expected, v] of Object.entries(cases))
    if (judgeWisp({ ...valid, ...v }) !== expected) throw Error(expected)
  for (const v of [{ fresh: false }, { readback: false }, { frames: 0 }, { paired: 0 }, { edge: NaN }])
    if (judgeWisp({ ...valid, ...v }) !== 'invalid') throw Error('invalid accepted')
  const rgb = Buffer.alloc(128 * 96 * 3)
  const png = () => encodePng(128, 96, rgb)
  if (pixelVerdict(profile(png())) !== 'blank') throw Error('black')
  for (let y = 0; y < 18; y++)
    for (let x = 0; x < 32; x++) {
      const k = (y * 128 + x) * 3
      rgb[k] = 255
      rgb[k + 2] = 173
    }
  if (!markerOK(png(), 1) || markerOK(png(), 2)) throw Error('DPR')
  for (let y = 0; y < 96; y++)
    for (let x = 0; x < 128; x++) {
      const k = y * 128 + x,
        r = Math.hypot(x - 42, y - 48)
      rgb.fill(r < 14 ? 255 : Math.round(120 * Math.exp(-((y - 48) ** 2) / 40 - x / 90)), 3 * k, 3 * k + 3)
    }
  if (pixelVerdict(profile(png())) !== 'overexposed') throw Error('nucleus')
  console.log(
    'self: positive, black, comet, stationary, discontinuous, transparent, rigid, dispersed, hard edge, synchronized release/arrival, ink, section, coverage, missing, stale, DPR, readback OK',
  )
}
self()
if (opts.baseline) {
  const p = profile(readFileSync(opts.baseline))
  console.log(p, pixelVerdict(p))
  process.exit(pixelVerdict(p) === 'visible' ? 0 : 1)
}
if (opts['self-test']) process.exit(0)
const port = Number(opts.port),
  out = resolve(opts.out),
  chrome = process.env.CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  cycles = Number(opts.cycles || 2)
if (
  !existsSync(chrome) ||
  !Number.isInteger(port) ||
  port < 1024 ||
  !Number.isInteger(cycles) ||
  cycles < 1 ||
  !['localhost', '127.0.0.1'].includes(new URL(opts.url).hostname)
)
  throw Error('isolated local target and Chrome required')
await new Promise((ok, no) => {
  const s = createServer()
  s.on('error', no)
  s.listen(port, '127.0.0.1', () => s.close(ok))
})
mkdirSync(out, { recursive: true })
const write = (file, value) => writeFileSync(join(out, file), JSON.stringify(value, null, 2))
const proc = launchChrome({
  port,
  profile: resolve(opts.profile),
  chrome,
  w: 1440,
  h: 900,
  extra: ['--enable-gpu', ...(process.platform === 'darwin' ? ['--use-angle=metal'] : [])],
})
let ws
const results = []
try {
  ws = new WebSocket(await connect(port))
  await new Promise((ok, no) => {
    ws.onopen = ok
    ws.onerror = no
  })
  const c = new CDP(ws)
  const ev = async (s) => {
    const x = await c.eval(s)
    if (x?.__error) throw Error(x.__error)
    return x
  }
  const snap = async (file) => {
    const b = Buffer.from(await c.shot(), 'base64')
    if (file) writeFileSync(join(out, file + '.png'), b)
    return b
  }
  await c.send('Page.enable')
  for (const size of (opts.viewports || '1440x900,390x844').split(','))
    for (const theme of (opts.themes || 'light,dark').split(',')) {
      const [width, height] = size.split('x').map(Number),
        light = theme === 'light',
        dpr = width < 500 ? 2 : 1,
        name = size + '-' + theme
      mkdirSync(join(out, name), { recursive: true })
      const key = (f) => name + '/' + f
      await c.send('Emulation.setDeviceMetricsOverride', {
        width,
        height,
        deviceScaleFactor: dpr,
        mobile: false,
      })
      await c.send('Emulation.setEmulatedMedia', {
        features: [{ name: 'prefers-color-scheme', value: theme }],
      })
      await c.send('Page.navigate', { url: opts.url + '?wispSample=' + name })
      await sleep(450)
      for (let i = 0; i < 100; i++) {
        if (await ev('!!window.__SUB2API_PARTICLE_STATS__?.brandSlug')) break
        await sleep(150)
      }
      const gpu = await ev(
        `(()=>{const canvas=document.querySelector('[data-testid="home-particle-background"] canvas'),g=canvas.getContext('webgl2');return [g.getParameter(g.getExtension('WEBGL_debug_renderer_info').UNMASKED_RENDERER_WEBGL),devicePixelRatio,canvas.width/innerWidth,location.href,!!window.__SUB2API_PARTICLE_ENGINE__,!!window.__homeParticleDebug]})()`,
      )
      if (gpu[4] || gpu[5]) throw Error('plain built homepage required, no dev/debug handle')
      if (!gpu[0] || /swiftshader|software|llvmpipe/i.test(gpu[0]) || gpu[1] !== dpr)
        throw Error('GPU/DPR invalid')
      const perf = await ev(
        `new Promise(r=>{let a=[];function tick(t){a.push(t);if(t-a[0]<${opts.quick ? 600 : 12500})requestAnimationFrame(tick);else r(a)}requestAnimationFrame(tick)})`,
      )
      const dt = perf.slice(1).map((v, i) => v - perf[i])
      write(key('native.json'), { gpu, perf })
      const timing = {
        p50: percentile(dt, 0.5),
        p95: percentile(dt, 0.95),
        over50: dt.filter((x) => x > 50).length,
        max: Math.max(...dt),
        frames: dt.length,
      }
      // Reload with a queued rAF from document creation: no clock rewrites. Worker jobs
      // are independent of rAF. Take evidence only once the real glyphs are ready.
      const guard = await c.send('Page.addScriptToEvaluateOnNewDocument', {
        source: `window.realRAF=window.requestAnimationFrame;window.requestAnimationFrame=()=>0;window.samples=Object.create(null);window.Worker=class extends Worker {constructor(...a){super(...a);this.addEventListener('message',({data})=>{if(data.result?.targets instanceof Float32Array)samples[data.slug]=data.result.targets.slice()})}}`,
      })
      const debugUrl = new URL('/home', opts.url)
      debugUrl.searchParams.set('homeParticleDebug', '1')
      await c.send('Page.navigate', { url: debugUrl.href })
      await sleep(650)
      await c.send('Page.removeScriptToEvaluateOnNewDocument', { identifier: guard.identifier })
      for (let i = 0; i < 100; i++) {
        if (await ev('!!window.samples?.claude&&!!window.__homeParticleDebug')) break
        await sleep(150)
      }
      await ev(
        `(async()=>{await document.fonts.ready;window.ink=${light};window.originPose=__homeParticleDebug.frame(0,'page',ink);if(!originPose.ready||originPose.seconds!==0)throw Error('clock origin');window.ctx=document.querySelector('[data-testid="home-particle-background"] canvas').getContext('webgl2');window.requestAnimationFrame=window.realRAF;window.paint=(layer='page')=>{window.still=__homeParticleDebug.frame(0,layer,ink);return new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(()=>r(true))))};window.mask=document.createElement('style');mask.textContent='body *{visibility:hidden!important} canvas{visibility:visible!important}';window.marker=document.createElement('div');marker.style.cssText='position:fixed;z-index:2147483647;left:3px;top:3px;width:32px;height:18px;background:#ff00ad;visibility:visible!important';document.body.append(marker);return paint()})()`,
      )
      const marker = markerOK(await snap(key('marker')), dpr)
      await ev('marker.remove();paint()')
      if (!marker || markerOK(await snap(), dpr)) throw Error('marker/DPR/stale')
      const meta = await ev(`(${monitor.toString()})()`)
      console.log(name, gpu, timing, meta)
      for (let leg = 0; leg < cycles * 2; leg++) {
        const pairs = []
        let last,
          mid,
          fresh = true
        for (const tick of [1, 60, 100, 120, 145, 178, 209, 238, 240]) {
          const id = leg * 240 + tick,
            f = key(String(id).padStart(4, '0'))
          const state = await ev(`__measure.advance(${id})`)
          if (state[0] !== id) throw Error('missing step')
          const raw = await ev('__measure.raw()')
          writeFileSync(join(out, f + '.json.gz'), gzipSync(JSON.stringify(raw), { level: 1 }))
          await ev('paint()')
          const full = await snap(f + '-full')
          let pageChange = null
          if (tick === 120) {
            await ev("paint('off')")
            pageChange = delta(full, await snap(f + '-off'))
            if (pageChange < 100) throw Error('page occluded')
          }
          await ev(`document.head.append(mask);paint('solo')`)
          const solo = await snap(f + '-solo'),
            p = profile(solo),
            diff = last ? delta(last, solo) : null
          last = solo
          if (tick === 120) {
            mid = p
            await ev("paint('empty')")
            const off = await snap(f + '-empty')
            await ev("paint('solo')")
            const again = await snap(f + '-restored')
            fresh =
              profile(off).n === 0 &&
              delta(off, solo) > 100 &&
              again.equals(solo) &&
              delta(solo, await snap()) === 0
          }
          await ev(`mask.remove();paint()`)
          if ((await ev('still.seconds')) !== state[1]) throw Error('phase changed')
          pairs.push({ state, p, diff, pageChange, verdict: pixelVerdict(p) })
        }
        const data = await ev('__measure.end()')
        writeFileSync(join(out, key('leg' + leg + '.json.gz')), gzipSync(JSON.stringify(data)))
        const m = {
          ...data.values,
          paired: pairs.length,
          marker,
          fresh,
          isolated: mid.isolated,
          edge: mid.edge,
        }
        let verdict = judgeWisp(m)
        if (
          pairs.some((x) => x.verdict !== 'visible' || x.diff === 0) ||
          m.frames !== 240 ||
          data.seam > 0.01 ||
          m.inner * 5 <= m.outer
        )
          verdict = 'pixels/section/seam'
        const report = { name, leg, gpu, timing, meta, pairs, m, seam: data.seam, verdict }
        results.push(report)
        write(key('leg' + leg + '.json'), report)
        console.log(name, leg, verdict, m, data.seam)
      }
    }
  const complete =
    cycles >= 2 &&
    !opts.quick &&
    ['1440x900', '390x844'].every((s) =>
      ['dark', 'light'].every((t) => results.filter((x) => x.name === s + '-' + t).length === cycles * 2),
    )
  const pass = results.every((x) => x.verdict === 'numeric-only')
  write('report.json', { complete, pass: pass && complete, manualReviewRequired: true, results })
  process.exitCode = !pass ? 1 : complete ? 0 : 2
} catch (err) {
  console.error(err)
  write('invalid.json', { error: String(err) })
  process.exitCode = 2
} finally {
  ws?.close()
  proc.kill()
}