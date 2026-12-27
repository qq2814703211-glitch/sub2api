import { WispTransport } from './wispTransport'
import { createWispMaterial, shadeWisp } from './wispMaterial'
import { flowSeconds } from './flightTiming'
import { flowBrand } from './choreography'
import {
  BufferAttribute,
  BufferGeometry,
  Color,
  DynamicDrawUsage,
  PerspectiveCamera,
  Points,
  PointsMaterial,
  Scene,
  Vector3,
  WebGLRenderer,
} from 'three'

import { clamp01, isVoxSpacePointerActive } from '../vendor/voxspace-math'

import { createBrandTargetSource } from './brandTargets'

import { createChoreography } from './choreography'

import {
  installHomeParticleDebug,
  uninstallHomeParticleDebug,
  type DiagnosticLayer,
} from './homeParticleDebug'

import {
  AMPLITUDE_X,
  BRANDS,
  CAMERA_FAR,
  CAMERA_FOV,
  CAMERA_NEAR,
  CYCLE_SECONDS,
  DOLLY_FROM_Z,
  GATHER_SECONDS,
  HOLD_SECONDS,
  LEG_SECONDS,
  POINTER_RADIUS,
  SCATTER_SECONDS,
  SUBJECT_Z,
} from './constants'

import { cameraTravelAt, glyphStopZ } from './spaceMotion'
import { createQualityProfile, probeQualityProfile } from './quality'
import { GLYPH_MIN_BBOX_ASPECT, GLYPH_WORLD_HEIGHT, fitDistanceForRoster, requiredGlyphWorldSize } from './glyphSize'
import { createStarfield } from './starfield'
import type {
  BrandTargetSource,
  Choreography,
  CometPhase,
  EngineStats,
  ParticleEngineContract,
  ParticleEngineOptions,
  QualityProfile,
  Starfield,
} from './types'

const SPACE_TIMING = {
  legSeconds: LEG_SECONDS,
  gatherSeconds: GATHER_SECONDS,
  holdSeconds: HOLD_SECONDS,
  scatterSeconds: SCATTER_SECONDS,
}

const FRAME_MARGIN = 1.12
const MAX_CLOCK_STEP = 0.1
// The home shell always uses white copy over the photograph. Changing ink
// must not cover it with a white clear plane, including in the light API mode.
export function paletteFor(light: boolean) {
  return { background: light ? new Color(0.976, 0.98, 0.984) : new Color(0.012, 0.016, 0.039) }
}

export class ParticleEngine implements ParticleEngineContract {
  private readonly options: ParticleEngineOptions
  private readonly quality: QualityProfile
  private readonly roster: readonly { slug: string; label: string }[]

  private readonly container: HTMLElement
  private readonly renderer: WebGLRenderer
  private readonly scene = new Scene()
  private readonly camera: PerspectiveCamera
  private readonly points: Points
  private readonly geometry: BufferGeometry
  private readonly material: PointsMaterial
  /** Dev-observable: independent final GPU buffers, never glyph targets. */
  private debugNowMs = 0
  private readonly flow: WispTransport
  private readonly pointerPoint = new Vector3()
  private readonly ray = new Vector3()
  private readonly choreography: Choreography
  private readonly starfield: Starfield
  private readonly brandSource: BrandTargetSource
  private readonly ownsBrandSource: boolean

  /** One object, mutated in place and republished every frame (see §6 item 2). */
  private readonly stats: EngineStats

  private running = false
  private programsPrepared = false
  private rafId = 0
  private disposed = false
  private lastFrameMs = 0
  private dollySeconds = 0
  private reducedMotion: boolean
  private light: boolean
  private palette: ReturnType<typeof paletteFor>
  private width = 1
  private height = 1
  private fitGap = DOLLY_FROM_Z
  private sideShift = 0
  private readonly copyLines: DOMRect[] = []
  private copyObserver?: ResizeObserver
  private copyDirty = true
  private fitDistance = DOLLY_FROM_Z
  private readonly particleCount: number
  private readonly frameTimes = new Float64Array(30)
  private frameCount = 0
  private frameCursor = 0

  private readonly pointer = { clientX: 0, clientY: 0, active: false, lastMove: 0 }
  private pointerBound = false

  private currentBrandSlug: string | null = null
  private currentGlyphLeg = -1
  private lastPhase: CometPhase = 'travel'
  private scrollProgress = 0
  private smoothScroll = 0

  constructor(options: ParticleEngineOptions) {
    this.options = options
    this.container = options.container
    this.light = options.isLightTheme ?? false
    this.reducedMotion = options.reducedMotion ?? false
    this.palette = paletteFor(this.light)
    this.roster = options.brands.length > 0 ? options.brands : BRANDS

    const probed = probeQualityProfile(typeof window === 'undefined' ? 1280 : window.innerWidth)
    this.quality = createQualityProfile({ ...probed, ...options.quality })
    this.particleCount = Math.max(1, Math.floor(this.quality.particleCount))
    const rect = this.container.getBoundingClientRect()
    this.width = Math.max(1, Math.floor(rect.width || this.container.clientWidth || 1))
    this.height = Math.max(1, Math.floor(rect.height || this.container.clientHeight || 1))

    // If WebGL is unavailable, release the already-created model before the
    // caller shows its fallback. Factory/update failures remain visible errors.
    this.renderer = new WebGLRenderer({
      antialias: this.quality.antialias,
      alpha: true,
      powerPreference: 'high-performance',
    })
    this.renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, this.quality.maxDpr))
    this.renderer.setSize(this.width, this.height, true)
    this.renderer.setClearColor(this.palette.background, 0)

    const canvas = this.renderer.domElement
    canvas.style.display = 'block'
    canvas.style.width = '100%'
    canvas.style.height = '100%'
    canvas.setAttribute('aria-hidden', 'true')
    this.container.appendChild(canvas)

    this.camera = new PerspectiveCamera(CAMERA_FOV, this.width / this.height, CAMERA_NEAR, CAMERA_FAR)
    this.camera.position.set(0, 0, DOLLY_FROM_Z)

    this.flow = new WispTransport(this.particleCount)
    this.geometry = new BufferGeometry()
    this.geometry.setAttribute(
      'position',
      new BufferAttribute(this.flow.positions, 3).setUsage(DynamicDrawUsage),
    )
    this.geometry.setAttribute('color', new BufferAttribute(this.flow.colors, 4).setUsage(DynamicDrawUsage))
    this.geometry.setAttribute('diameter', new BufferAttribute(this.flow.scale, 1).setUsage(DynamicDrawUsage))
    this.material = createWispMaterial()
    this.points = new Points(this.geometry, this.material)
    this.points.name = 'energy-wisp'
    this.points.frustumCulled = false
    this.points.visible = false
    this.points.position.z = SUBJECT_Z
    this.scene.add(this.points)
    this.starfield = createStarfield({
      count: this.quality.starCount,
      reducedMotion: this.reducedMotion,
      isLightTheme: this.light,
    })
    this.scene.add(this.starfield.object)

    this.choreography = createChoreography({
      brandCount: this.roster.length,
      amplitudeX: AMPLITUDE_X,
      // Space motion keeps the centre on Y=0 in every viewport.
      swayY: 0,
      swayZ: 0,
      legSeconds: LEG_SECONDS,
      gatherSeconds: GATHER_SECONDS,
      holdSeconds: HOLD_SECONDS,
      scatterSeconds: SCATTER_SECONDS,
    })

    this.ownsBrandSource = !options.targetSource
    this.brandSource = options.targetSource ?? createBrandTargetSource()

    this.stats = {
      fps: 0,
      particleCount: this.particleCount,
      phase: 'travel',
      brandSlug: null,
      drawCalls: 0,
      triangles: 0,
      geometryBytes: 0,
    }

    this.updateCameraFit()
    this.advanceCamera()
    if (typeof ResizeObserver !== 'undefined') {
      this.copyObserver = new ResizeObserver(() => { this.copyDirty = true })
      this.container.closest('[data-testid="home-particle"]')
        ?.querySelectorAll('[data-testid="home-hero"] .hero-copy')
        .forEach((block) => this.copyObserver?.observe(block))
    }
    this.bindPointer()
    this.bindContextLoss()

    // Seed the opening glyph and queue the next, so the first gather never waits
    // on a rasterise.
    this.prefetchAhead()
    this.syncGlyph()

    // Dev-only handle so an acceptance script can interrogate the live scene
    // (layer counts, camera position, orbit cursor) instead of inferring its state
    // from a screenshot. Stripped from a production build by the bundler.
    if (import.meta.env.DEV) {
      const holder = window as unknown as Record<string, unknown>
      holder.__SUB2API_PARTICLE_ENGINE__ = this
    }
    // Opt-in only (`?homeParticleDebug=1`); a no-op that touches nothing otherwise.
    installHomeParticleDebug(this)
  }

  /** Dev-only: the live three.js objects, for the acceptance scripts. */
  get debugScene(): { camera: PerspectiveCamera; scene: Scene; points: Points } {
    return { camera: this.camera, scene: this.scene, points: this.points }
  }

  /**
   * Dev-only: the renderer's current clear colour as a hex string.
   *
   * Read off the renderer rather than re-deriving it from the palette, so a
   * mismatch between what the theme set and what was actually applied is visible
   * to the acceptance probes. This is the colour that decides whether the canvas
   * sits *behind* the page or paints over it, which is a light-theme-only failure
   * that nothing else would catch.
   */
  debugRendererClearHex(): string {
    // `getClearColor` writes into a caller-owned Color, so this allocates only when
    // a probe calls it, never per frame.
    const out = new Color()
    this.renderer.getClearColor(out)
    return '#' + out.getHexString()
  }

  // -------------------------------------------------------------------------
  // Public API
  // -------------------------------------------------------------------------

  start(): void {
    if (this.disposed || this.running) return
    this.running = true
    try {
      if (!this.programsPrepared) {
        // three r184 compile traverses hidden objects too. Submit the event
        // material now, without changing visibility or drawing a warmup frame.
        this.renderer.compile(this.scene, this.camera)
        // compile alone defers link-status waits and uniform/attribute reflection
        // until first use. Complete them before the animation clock starts, also
        // on drivers without KHR_parallel_shader_compile. This intentionally pays
        // the cold driver cost once at startup rather than at the first gather.
        for (const program of this.renderer.info.programs ?? []) program.getUniforms()
        this.programsPrepared = true
      }
    } catch (error) {
      this.stop()
      this.options.onError?.(error)
      return
    }
    if (this.disposed || !this.running) return
    this.lastFrameMs = 0
    this.rafId = requestAnimationFrame(this.tick)
  }

  stop(): void {
    this.running = false
    if (this.rafId) {
      // Cancelling — rather than returning early inside the callback — is what
      // makes a hidden tab cost nothing instead of a no-op frame every tick.
      cancelAnimationFrame(this.rafId)
      this.rafId = 0
    }
  }

  setTheme(isLightTheme: boolean): void {
    if (this.disposed || this.light === isLightTheme) return
    this.light = isLightTheme
    this.palette = paletteFor(isLightTheme)
    this.renderer.setClearColor(this.palette.background, 0)
    this.starfield.setTheme(isLightTheme)
    // Colours are rewritten every frame, so the next tick picks the palette up.
  }

  setReducedMotion(value: boolean): void {
    if (this.disposed || this.reducedMotion === value) return
    this.reducedMotion = value
    this.starfield.setReducedMotion(value)
    // Freeze both clocks at their current epoch. Resetting only the dolly would
    // put a later world-space glyph behind the camera, and resuming would drift.
    this.updateCameraFit()
  }

  setScrollProgress(ratio: number): void {
    if (this.disposed || !Number.isFinite(ratio)) return
    this.copyDirty = true
    this.scrollProgress = clamp01(ratio)
  }

  resize(): void {
    if (this.disposed) return
    const rect = this.container.getBoundingClientRect()
    const w = Math.max(1, Math.floor(rect.width || this.container.clientWidth || 1))
    const h = Math.max(1, Math.floor(rect.height || this.container.clientHeight || 1))
    if (w === this.width && h === this.height) return
    this.copyDirty = true
    this.width = w
    this.height = h
    this.camera.aspect = w / h
    this.camera.updateProjectionMatrix()
    this.renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, this.quality.maxDpr))
    this.renderer.setSize(w, h, true)
    this.updateCameraFit()
  }

  getStats(): EngineStats {
    return this.stats
  }

  dispose(): void {
    if (this.disposed) return
    this.disposed = true
    this.copyObserver?.disconnect()
    this.stop()
    uninstallHomeParticleDebug(this)
    this.unbindPointer()
    this.unbindContextLoss()

    this.scene.remove(this.points)
    this.scene.remove(this.starfield.object)
    this.starfield.dispose()

    this.geometry.dispose()
    this.material.dispose()
    if (import.meta.env.DEV) {
      const holder = window as unknown as Record<string, unknown>
      if (holder.__SUB2API_PARTICLE_ENGINE__ === this) delete holder.__SUB2API_PARTICLE_ENGINE__
    }

    if (this.ownsBrandSource) this.brandSource.dispose()

    const canvas = this.renderer.domElement
    canvas.parentNode?.removeChild(canvas)
    this.renderer.dispose()
    // The only way to hand the GPU budget back: without this a route change leaves
    // the context alive until the browser evicts it, and browsers cap contexts.
    this.renderer.forceContextLoss()

    if (typeof window !== 'undefined') {
      const holder = window as unknown as Record<string, unknown>
      if (holder.__SUB2API_PARTICLE_STATS__ === this.stats) {
        holder.__SUB2API_PARTICLE_STATS__ = null
      }
    }
  }

  // -------------------------------------------------------------------------
  // Wiring
  // -------------------------------------------------------------------------

  private bindPointer(): void {
    if (this.pointerBound) return
    // The canvas is pointer-events-none so the background never eats a click meant
    // for the page, so the listeners have to sit on the window.
    window.addEventListener('pointermove', this.onPointerMove, { passive: true })
    window.addEventListener('pointerleave', this.onPointerLeave)
    this.pointerBound = true
  }

  private unbindPointer(): void {
    if (!this.pointerBound) return
    window.removeEventListener('pointermove', this.onPointerMove)
    window.removeEventListener('pointerleave', this.onPointerLeave)
    this.pointerBound = false
  }

  private readonly onPointerMove = (event: PointerEvent): void => {
    // Only the raw position is recorded here: a burst of pointer events allocates
    // nothing and cannot outpace the frame that consumes the result.
    this.pointer.clientX = event.clientX
    this.pointer.clientY = event.clientY
    this.pointer.active = true
    this.pointer.lastMove = performance.now()
  }

  private readonly onPointerLeave = (): void => {
    this.pointer.active = false
  }

  private readonly onContextLost = (event: Event): void => {
    // Without preventDefault the context never comes back and the canvas stays
    // blank for the life of the page.
    event.preventDefault()
    this.stop()
    this.options.onError?.(new Error('ParticleEngine: WebGL context lost'))
  }

  private bindContextLoss(): void {
    this.renderer.domElement.addEventListener('webglcontextlost', this.onContextLost, false)
  }

  private unbindContextLoss(): void {
    this.renderer.domElement.removeEventListener('webglcontextlost', this.onContextLost, false)
  }

  /** Fit a levelled roster without scaling its sample points. */
  private updateCameraFit(): void {
    const aspect = Math.max(0.2, this.width / this.height)
    // Start from the roster fit, which is the largest distance at which the glyph
    // still clears both floors, then give the HEIGHT floor its 12% of headroom.
    //
    // Why the margin is worth having at all: sitting exactly on `fitDistanceForRoster`
    // leaves the binding floor EQUAL to the user's number, with nothing left for the
    // measured cloud. Particles orbit and settle slightly outside the anchor box, so
    // the real share reads a percent or two under the ideal — the probe measured
    // portrait viewports at 0.6497..0.6570 against a 0.6667 floor when the ideal was
    // exactly 0.6667. Being 12% nearer raises the ideal to 0.7467 and clears it.
    //
    // Why it is taken ONLY where the height floor binds, and never off the width
    // term: the two floors are bounds on the same distance in OPPOSITE directions.
    // The height floor is an upper bound (nearer is bigger, which is what it wants),
    // so headroom means coming nearer. The width floor is a lower bound (the glyph
    // must not overhang the frame), so coming nearer makes it WORSE. Applying 12% to
    // the whole fit therefore helped portrait viewports, where the height binds, and
    // hurt landscape ones, where the width binds — it widened the widest brand's
    // overhang from 0.249 to 1.383 world units on 16:9. So the margin is computed on
    // the height-only distance and only adopted when that is what binds.
    //
    // `requiredGlyphWorldSize` is asked which floor binds rather than re-deriving the
    // two candidates here, so this decision keeps agreeing with `glyphSize.ts` if the
    // floors or the roster's narrowest aspect are ever retuned.
    const roster = fitDistanceForRoster(aspect, CAMERA_FOV)
    const binding = requiredGlyphWorldSize(aspect, CAMERA_FOV, roster, GLYPH_MIN_BBOX_ASPECT)
    this.fitGap = binding.binding === 'height' ? roster / FRAME_MARGIN : roster
    // On phones the original height floor crops the side marks. Fit the widest
    // levelled glyph plus the lateral offset without changing its world anchors.
    const widthGap = (8.25 + AMPLITUDE_X + 0.35) / (Math.tan((CAMERA_FOV * Math.PI) / 360) * aspect)
    this.fitDistance = Math.max(this.fitGap, widthGap - 6.5) + SUBJECT_Z
    // Keep the sky and the worker's world coordinates intact. Solve the
    // subject plane for a phone-sized silhouette, then move the *whole* cloud
    // to opposite screen margins, including when the phone turns sideways.
    const mobile = Math.max(clamp01((1 - aspect) / 0.18), clamp01((1024 - this.width) / 160))
    const focal = this.height / (2 * Math.tan((CAMERA_FOV * Math.PI) / 360))
    const gap = this.fitDistance - SUBJECT_Z - glyphStopZ(-1, SPACE_TIMING)
    const mark = Math.min(this.width * 0.31, this.height * 0.47)
    const extra = mobile * Math.max(0, (focal * GLYPH_WORLD_HEIGHT) / mark - gap)
    const units = (gap + extra) / focal
    this.points.position.z = SUBJECT_Z - extra
    // The intro wraps onto an extra line on the narrowest phones. Keep the
    // centre in the 45–55% band, interpolating between the two side gutters.
    this.points.position.y = mobile * this.height * (0.1 * clamp01((this.width - 340) / 50) - 0.05) * units
    this.flow.phone = mobile
    this.sideShift = mobile * (this.width * 0.36 * units - AMPLITUDE_X)
  }

  // -------------------------------------------------------------------------
  // Frame loop
  // -------------------------------------------------------------------------

  private readonly tick = (): void => {
    if (!this.running || this.disposed) return
    this.rafId = requestAnimationFrame(this.tick)

    const now = performance.now()
    const delta = this.lastFrameMs === 0 ? 1 / 60 : (now - this.lastFrameMs) / 1000
    this.lastFrameMs = now
    this.renderFrame(delta, now)
  }

  /** One frame of the loop. `tick` feeds it real time; debug stepping feeds it a fixed step. */
  private renderFrame(delta: number, now: number): void {
    // Frame-rate independence: per-particle physics is expressed per 60 Hz frame,
    // and the step is clamped so a stall cannot fling the cloud across the scene.
    const frameStep = Math.min(Math.max(delta * 60, 0.0001), 2)
    const clockStep = Math.min(Math.max(delta, 0), MAX_CLOCK_STEP)

    try {
      this.advanceClock(clockStep)
      // Pointer unprojection must use this frame's camera matrix.
      this.advanceCamera()
      this.integrate(frameStep)
      this.upload()
      this.starfield.update(clockStep, this.camera.position.z, now / 1000)
      this.renderer.render(this.scene, this.camera)
      this.publishStats(now)
    } catch (error) {
      // A throw inside a rAF callback would otherwise repeat every frame forever.
      this.stop()
      this.options.onError?.(error)
    }
  }

  // -------------------------------------------------------------------------
  // Debug surface (used only by `homeParticleDebug.ts` when explicitly enabled)
  // -------------------------------------------------------------------------

  /** Advance the scene by exactly `seconds` of simulated time, in 60 Hz frames, and render. */
  debugStep(seconds: number): void {
    if (this.disposed) return
    const frames = Math.max(1, Math.round(seconds * 60))
    if (this.debugNowMs === 0) this.debugNowMs = performance.now()
    for (let i = 0; i < frames; i++) {
      this.debugNowMs += 1000 / 60
      this.renderFrame(1 / 60, this.debugNowMs)
    }
  }

  /** Phase clock and timing, for the debug seek. */
  debugPhase(): { phase: CometPhase; progress: number; seconds: Record<CometPhase, number> } {
    const s = this.choreography.state
    return {
      phase: s.phase,
      progress: s.phaseProgress,
      seconds: { travel: LEG_SECONDS, gather: GATHER_SECONDS, hold: HOLD_SECONDS, scatter: SCATTER_SECONDS },
    }
  }

  /** Paint the canvas opaque black so the photograph behind it cannot be mistaken for the flow. */
  debugOpaqueBackground(): void {
    if (this.disposed) return
    this.renderer.setClearColor(0x000000, 1)
  }

  /** Opt-in diagnostic controls only. Use the shipping clock and draw path;
   * no raw engine or WebGL wrapper is exposed by the release build. */
  debugFrame(delta: number, layer: DiagnosticLayer, light: boolean) {
    const isolated = layer === 'solo' || layer === 'empty'
    this.setTheme(light)
    this.starfield.object.visible = !isolated
    this.renderer.setClearColor(isolated ? (light ? 0xf4f4f4 : 0) : this.palette.background, isolated ? 1 : 0)
    if (delta > 0 || !this.flow.ready || this.dollySeconds === 0) {
      this.renderFrame(Math.max(0, delta), performance.now())
    } else if (this.flow.ready) {
      this.updateCometVisual()
      this.upload()
    }
    this.points.visible = this.flow.ready && layer !== 'off' && layer !== 'empty'
    if (!delta || !this.points.visible) this.renderer.render(this.scene, this.camera)
    return {
      seconds: this.dollySeconds,
      ready: this.flow.ready,
      camera: this.camera.matrixWorld.elements,
      projection: this.camera.projectionMatrix.elements,
      subject: this.points.matrixWorld.elements,
      programs: this.renderer.info.programs?.length ?? 0,
      dpr: this.renderer.getPixelRatio(),
    }
  }

  debugMeasure() {
    const { positions, colors, count } = this.flow
    let min = Infinity,
      max = -Infinity,
      visible = 0
    for (let i = 0; i < count; i++) {
      if (colors[4 * i + 3] > 0 && this.points.visible) visible++
      min = Math.min(min, positions[i * 3])
      max = Math.max(max, positions[i * 3])
    }
    return { count, visible, span: max - min }
  }

  private advanceClock(delta: number) {
    const state = this.choreography.state
    if (this.currentGlyphLeg !== state.legIndex) this.syncGlyph()
    if (this.flow.ready && !this.reducedMotion) {
      this.choreography.update(delta)
      this.dollySeconds += delta
    }
    if (this.flow.ready && this.currentGlyphLeg !== state.legIndex) {
      this.prefetchAhead()
      this.syncGlyph()
    }
    if (state.phase !== this.lastPhase) {
      this.lastPhase = state.phase
      this.options.onPhaseChange?.(state.phase)
    }
    const index = flowBrand(state.legIndex + (this.seconds() >= CYCLE_SECONDS / 2 ? 1 : 0), this.roster.length)
    const slug = this.roster[index].slug
    if (this.flow.ready && this.currentBrandSlug !== slug) {
      this.currentBrandSlug = slug
      this.options.onBrandChange?.(slug, index)
    }
  }
  private seconds() {
    const s = this.choreography.state
    return flowSeconds(s.phase, s.phaseProgress, LEG_SECONDS, GATHER_SECONDS, HOLD_SECONDS, SCATTER_SECONDS)
  }
  private prefetchAhead() {
    const leg = this.choreography.state.legIndex
    for (let i = 0; i <= 3; i++) {
      const slug = this.roster[flowBrand(leg + i, this.roster.length)].slug
      this.brandSource.prefetch(slug, this.particleCount, this.quality.iconCanvasSize)
    }
  }
  private syncGlyph() {
    const { legIndex: leg, fromX } = this.choreography.state
    const a = this.brandSource.get(this.roster[flowBrand(leg, this.roster.length)].slug)
    const b = this.brandSource.get(this.roster[flowBrand(leg + 1, this.roster.length)].slug)
    if (
      !a ||
      !b ||
      a.targets.length !== this.particleCount * 3 ||
      b.targets.length !== this.particleCount * 3
    ) {
      this.flow.ready = false
      return
    }
    this.flow.bind(a, b, fromX, glyphStopZ(leg - 1, SPACE_TIMING), glyphStopZ(leg, SPACE_TIMING), 1.48)
    this.currentGlyphLeg = leg
  }
  private integrate(frameStep: number) {
    const pool = this.flow
    // During a late worker response retain the last committed pose. No noise glyph.
    if (!pool.ready) return
    const { legIndex, fromX } = this.choreography.state
    const seconds = this.seconds()
    pool.write(legIndex, seconds)
    this.points.position.x = Math.sign(fromX) * this.sideShift * (1 - 2 * pool.progress)
    this.applyPointer(frameStep)
    this.updateCometVisual()
  }
  private applyPointer(step: number) {
    const active =
      !this.reducedMotion &&
      isVoxSpacePointerActive(this.pointer.active, this.pointer.lastMove, performance.now())
    const p = this.flow.positions,
      o = this.flow.offset
    const ray = this.ray,
      eye = this.camera.position
    if (active) {
      const rect = this.renderer.domElement.getBoundingClientRect()
      if (!rect.width || !rect.height) return
      this.pointerPoint
        .set(
          ((this.pointer.clientX - rect.left) * 2) / rect.width - 1,
          1 - ((this.pointer.clientY - rect.top) * 2) / rect.height,
          0.5,
        )
        .unproject(this.camera)
      ray.copy(this.pointerPoint).sub(eye).normalize()
    }
    const mix = this.reducedMotion ? 0 : 1 - Math.exp(-0.12 * step)
    for (let k = 0; k < p.length; k += 3) {
      let dx = 0,
        dy = 0,
        push = 0
      if (active && ray.z < 0) {
        const d = (this.points.position.z + p[k + 2] - eye.z) / ray.z
        dx = p[k] + this.points.position.x - eye.x - ray.x * d
        dy = p[k + 1] + this.points.position.y - eye.y - ray.y * d
        push = 0.85 * Math.max(0, 1 - (dx * dx + dy * dy) / (POINTER_RADIUS * POINTER_RADIUS)) ** 2
      }
      o[k] += (dx * push - o[k]) * mix
      o[k + 1] += (dy * push - o[k + 1]) * mix
      p[k] += o[k]
      p[k + 1] += o[k + 1]
    }
  }
  private updateCometVisual() {
    shadeWisp(this.flow, this.light)
    if (this.flow.phone && !this.light) this.yieldToCopy()
    this.points.visible = true
  }

  // Sample the actual inline text runs, not the paragraph box. Light can still
  // pass through the gutters, between lines and beyond a short wrapped line.
  private yieldToCopy() {
    const lines = this.copyLines
    if (this.copyDirty) {
      this.copyDirty = false
      lines.length = 0
      const root = this.container.closest('[data-testid="home-particle"]')
      root?.querySelectorAll('[data-testid="home-hero"] .hero-copy .hero-phrase').forEach((phrase) => {
        const range = document.createRange()
        range.selectNodeContents(phrase)
        for (const rect of Array.from(range.getClientRects())) {
          if (rect.width && rect.height) lines.push(rect)
        }
      })
    }
    if (!lines.length) return
    const { positions: p, colors: c, phone } = this.flow
    const origin = this.points.position, eye = this.camera.position
    const focal = this.height * this.camera.projectionMatrix.elements[5] * 0.5
    for (let k = 0, j = 0; k < p.length; k += 3, j += 4) {
      const scale = focal / (eye.z - origin.z - p[k + 2])
      const x = this.width * 0.5 + (p[k] + origin.x - eye.x) * scale
      const y = this.height * 0.5 - (p[k + 1] + origin.y - eye.y) * scale
      let distance = 1
      for (let i = 0; i < lines.length; i++) {
        const line = lines[i]
        const dy = (y - line.y - line.height * 0.5) / (line.height * 0.5 + 9)
        if (Math.abs(dy) >= 1) continue
        const dx = Math.max(0, line.x - x, x - line.right) / 18
        distance = Math.min(distance, dx * dx + dy * dy)
      }
      // Local radiance, not opacity: preserve every orbit and its soft edge.
      const light = 1 - 0.7 * phone * (1 - distance * distance * (3 - 2 * distance))
      c[j] *= light
      c[j + 1] *= light
      c[j + 2] *= light
    }
  }

  private upload() {
    this.geometry.getAttribute('position').needsUpdate = true
    this.geometry.getAttribute('color').needsUpdate = true
    this.geometry.getAttribute('diameter').needsUpdate = true
  }

  private advanceCamera(): void {
    const cameraZ = this.fitDistance + cameraTravelAt(this.dollySeconds)
    const targetScroll = Number.isFinite(this.scrollProgress) ? this.scrollProgress : 0
    const currentScroll = Number.isFinite(this.smoothScroll) ? this.smoothScroll : 0
    if (targetScroll === 0 && Math.abs(currentScroll) < 1e-5) {
      this.smoothScroll = 0
      this.camera.position.set(0, 0, cameraZ)
    } else {
      this.smoothScroll = currentScroll + (targetScroll - currentScroll) * (this.reducedMotion ? 1 : 0.14)
      this.camera.position.set(0, -this.smoothScroll * 1.35, cameraZ)
    }
    // A fixed -Z view also works when cameraZ crosses the world origin.
    this.camera.quaternion.identity()
    this.camera.updateMatrixWorld()
  }

  private publishStats(now: number): void {
    // Sliding mean over the last 30 frames, in a preallocated ring so the
    // diagnostic itself does not allocate per frame.
    this.frameTimes[this.frameCursor] = now
    this.frameCursor = (this.frameCursor + 1) % this.frameTimes.length
    if (this.frameCount < this.frameTimes.length) this.frameCount += 1
    if (this.frameCount > 1) {
      const oldest =
        this.frameCount < this.frameTimes.length ? this.frameTimes[0] : this.frameTimes[this.frameCursor]
      const span = now - oldest
      if (span > 0) this.stats.fps = ((this.frameCount - 1) * 1000) / span
    }

    const info = this.renderer.info
    this.stats.particleCount = this.particleCount
    this.stats.phase = this.choreography.state.phase
    this.stats.brandSlug = this.currentBrandSlug
    this.stats.drawCalls = info.render.calls
    this.stats.triangles = info.render.triangles
    // Include per-point coverage as well as the position/colour buffers.
    this.stats.geometryBytes =
      this.geometry.getAttribute('position').array.byteLength +
      this.geometry.getAttribute('color').array.byteLength +
      this.geometry.getAttribute('diameter').array.byteLength

    if (typeof window !== 'undefined') {
      // The external acceptance harness reads this. It is the same object every
      // frame, so publishing it allocates nothing.
      const holder = window as unknown as Record<string, unknown>
      holder.__SUB2API_PARTICLE_STATS__ = this.stats
    }
  }
}