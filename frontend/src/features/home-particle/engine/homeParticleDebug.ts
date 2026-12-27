/**
 * Opt-in debug mode for the homepage flow: `?homeParticleDebug=1` or
 * `localStorage.homeParticleDebug = '1'`.
 *
 * When on, it
 *   - hides the Milky Way photograph (`html.home-particle-debug` + a rule in
 *     `style.css`) and paints the canvas opaque black, so what is on screen is only
 *     what the engine draws;
 *   - exposes `window.__homeParticleDebug` to seek the choreography, freeze it and
 *     inspect the submitted vertex attributes (pixels are checked separately via CDP);
 *   - honours `?homeParticlePhase=gather|travel|scatter` by seeking there and freezing.
 *
 * When off, `installHomeParticleDebug` returns after reading two flags: no class,
 * no DOM, no global, no listener.
 */
import type { CometPhase } from './types'
export interface FlowMeasurement {
  count: number
  visible: number
  span: number
}

export type DiagnosticLayer = 'page' | 'off' | 'solo' | 'empty'
export interface DiagnosticFrame {
  seconds: number
  ready: boolean
  camera: number[]
  projection: number[]
  subject: number[]
  programs: number
  dpr: number
}
export interface HomeParticleDebugTarget {
  debugFrame(delta: number, layer: DiagnosticLayer, light: boolean): DiagnosticFrame
  start(): void
  stop(): void
  debugStep(seconds: number): void
  debugPhase(): { phase: CometPhase; progress: number; seconds: Record<CometPhase, number> }
  debugOpaqueBackground(): void
  debugMeasure(): FlowMeasurement
}

export interface HomeParticleDebugApi {
  setPhase(phase: CometPhase): ReturnType<HomeParticleDebugApi['info']>
  setProgress(q: number): ReturnType<HomeParticleDebugApi['info']>
  /** Seek to `phase` at progress `q`, shifted by `offsetSeconds`; leaves the scene frozen. */
  seek(phase: CometPhase, q?: number, offsetSeconds?: number): ReturnType<HomeParticleDebugApi['info']>
  /** Advance a frozen scene by `seconds` of simulated time and render. */
  step(seconds: number): ReturnType<HomeParticleDebugApi['info']>
  freeze(): void
  resume(): void
  frame: HomeParticleDebugTarget['debugFrame']
  measure(): FlowMeasurement
  info(): { phase: CometPhase; progress: number; frozen: boolean }
}

const PHASES: readonly CometPhase[] = ['travel', 'gather', 'hold', 'scatter']

let installedFor: HomeParticleDebugTarget | null = null
let forcedTimer = 0

/** Undo `installHomeParticleDebug` for the engine that installed it (no-op otherwise). */
export function uninstallHomeParticleDebug(engine: HomeParticleDebugTarget): void {
  if (installedFor !== engine) return
  installedFor = null
  if (forcedTimer) window.clearTimeout(forcedTimer)
  forcedTimer = 0
  document.documentElement.classList.remove('home-particle-debug')
  delete (window as unknown as Record<string, unknown>).__homeParticleDebug
}

export function isHomeParticleDebugRequested(): boolean {
  if (typeof window === 'undefined') return false
  try {
    if (new URLSearchParams(window.location.search).get('homeParticleDebug') === '1') return true
  } catch {
    /* no location */
  }
  try {
    return window.localStorage?.getItem('homeParticleDebug') === '1'
  } catch {
    return false
  }
}

export function installHomeParticleDebug(engine: HomeParticleDebugTarget): HomeParticleDebugApi | null {
  if (!isHomeParticleDebugRequested()) return null

  installedFor = engine
  document.documentElement.classList.add('home-particle-debug')
  engine.debugOpaqueBackground()

  let frozen = false
  let targetPhase: CometPhase = 'travel'
  let targetProgress = 0.5

  const info = () => {
    const p = engine.debugPhase()
    return { phase: p.phase, progress: p.progress, frozen }
  }
  const freeze = () => {
    frozen = true
    engine.stop()
  }
  const seek = (phase: CometPhase, q = 0.5, offsetSeconds = 0) => {
    if (!PHASES.includes(phase)) throw new Error('unknown phase ' + phase)
    freeze()
    targetPhase = phase
    targetProgress = q
    const duration = engine.debugPhase().seconds[phase]
    const goal = Math.min(0.999, Math.max(0, q + offsetSeconds / duration))
    let p = engine.debugPhase()
    // Already inside the phase but past the goal: go round the cycle once.
    let armed = !(p.phase === phase && p.progress > goal)
    for (let i = 0; i < 60 * 30; i++) {
      if (armed && p.phase === phase && p.progress >= goal) break
      engine.debugStep(1 / 60)
      p = engine.debugPhase()
      if (p.phase !== phase) armed = true
    }
    return info()
  }

  const api: HomeParticleDebugApi = {
    setPhase: (phase) => seek(phase, targetProgress),
    setProgress: (q) => seek(targetPhase, q),
    seek,
    step: (seconds) => {
      freeze()
      engine.debugStep(seconds)
      return info()
    },
    freeze,
    resume: () => {
      frozen = false
      engine.start()
    },
    frame(delta, layer, light) {
      freeze()
      document.documentElement.classList.toggle('home-particle-debug', layer === 'solo' || layer === 'empty')
      return engine.debugFrame(delta, layer, light)
    },
    measure: () => engine.debugMeasure(),
    info,
  }
  ;(window as unknown as Record<string, unknown>).__homeParticleDebug = api

  let forced: string | null = null
  try {
    forced = new URLSearchParams(window.location.search).get('homeParticlePhase')
  } catch {
    forced = null
  }
  if (forced && (PHASES as readonly string[]).includes(forced)) {
    // Let the shell start the loop first, then take the clock over.
    forcedTimer = window.setTimeout(() => {
      forcedTimer = 0
      if (installedFor === engine) seek(forced as CometPhase, 0.5)
    }, 1200)
  }
  return api
}
