/**
 * The comet's visible plume: a dense particle nucleus and the two tails sprayed
 * backwards from it.
 *
 * Why a separate layer. The engine's body pool has to be able to become any of 28
 * brand glyphs, so in flight it can only ever be "the glyph's atoms, loosely
 * packed" — on screen that read as a thin diagonal stream with no head and no
 * fan (round-1 review: 没有可辨认的致密彗核，也没有向后张开的锥形喷洒彗尾). This
 * layer is the comet itself: one extra `Points` draw whose every particle position
 * is a closed form of (seed, age) evaluated on the GPU, so it costs no per-frame
 * CPU work and no per-frame allocation.
 *
 *   - nucleus: a packed ball of bright grains, 2–4% of the frame width across, with
 *     a sharp edge — the bright region ends within 1.5 radii of the centre;
 *   - coma: a fainter halo just outside the nucleus, slightly swept back;
 *   - ion tail: blue-white grains streaming straight back along a narrow cone
 *     (half-angle ~10°), bunched into a few filaments;
 *   - dust tail: warm gold/orange grains on a wide cone (half-angle ~30°) whose axis
 *     sits to one side of the ion tail and curves away from it, so the two tails
 *     separate on screen the way they do on a real comet.
 *
 * Every tail grain is born in the nucleus, flies out and fades with age, so the
 * tail is a spray, not a rigid ribbon. Lengths are authored in SCREEN PIXELS
 * (fractions of the frame width) and converted to world units at the nucleus's
 * depth each frame, so the camera dolly cannot shrink the comet below the
 * requested proportions.
 *
 * Transitions are causal rather than cross-faded: when a gather begins, emission
 * stops — grains already in flight keep flying out and fading, so the tail detaches
 * and dissipates while the nucleus loosens into the forming glyph. When a scatter
 * releases the glyph, the nucleus condenses first and the tail then grows out of it
 * grain by grain, because only grains born after emission restarted are drawn.
 */
import {
  AdditiveBlending,
  BufferAttribute,
  BufferGeometry,
  Points,
  ShaderMaterial,
  Vector3,
  type PerspectiveCamera,
} from 'three'

/** Authored proportions. Fractions are of the frame (canvas) width. */
export const PLUME = {
  /** Nucleus diameter / frame width. Target band 0.02–0.04. */
  nucleusDiameter: 0.036,
  /** Reach of the ion tail / frame width. Target ≥ 0.40. */
  ionReach: 0.62,
  /** Reach of the dust tail / frame width. */
  dustReach: 0.54,
  /** Cone half-angles, degrees. */
  ionHalfAngle: 8,
  dustHalfAngle: 26,
  /** The dust cone's axis is turned this far off the ion axis, degrees. */
  dustAxisOffset: 18,
  /** Grain lifetimes, seconds. */
  ionLife: 2.2,
  dustLife: 3.4,
  /** How fast the plume's axis follows a change of heading (1/s). */
  headingFollow: 2.4,
} as const

export const PLUME_COUNTS = { nucleus: 2400, coma: 2400, ion: 8800, dust: 10400 } as const

const KIND_NUCLEUS = 0
const KIND_COMA = 1
const KIND_ION = 2
const KIND_DUST = 3

const vertexShader = /* glsl */ `
  attribute float aKind;
  attribute vec4 aSeed;
  uniform vec3 uHead;
  uniform vec3 uBack;
  uniform vec3 uSide;
  uniform float uUnit;       // world units per CSS pixel at the nucleus depth
  uniform float uFrameW;     // frame width, CSS pixels
  uniform float uPixelRatio;
  uniform float uTime;
  uniform float uEnvelope;   // 0 = no comet (glyph), 1 = full comet
  uniform float uEmitStart;  // grains born before this are not drawn
  uniform float uEmitStop;   // grains born after this are not drawn
  uniform float uGrowStart;  // clock at which the tail started growing out again
  uniform float uDustSign;   // which side of the ion tail the dust tail sits on
  uniform float uNucleusD;
  uniform float uIonReach;
  uniform float uDustReach;
  uniform float uIonTan;
  uniform float uDustTan;
  uniform float uDustAxis;   // radians
  uniform float uIonLife;
  uniform float uDustLife;
  varying vec3 vColor;
  varying float vAlpha;
  varying float vHard;

  void main() {
    float R = uNucleusD * uFrameW * 0.5;           // nucleus radius, px
    vec2 p = vec2(0.0);                            // (along back, along side), px
    float size = 2.0;
    vec3 color = vec3(1.0);
    float alpha = 0.0;
    float hard = 1.0;
    float loosen = 1.0 + (1.0 - uEnvelope) * 2.4;  // the ball opens up as the glyph forms

    if (aKind < 0.5) {
      // Nucleus: dense, bright, crisp-edged disc with sharp brightness gradient.
      // Outer edge softens cleanly so the sphere feels solid rather than pixelated.
      float rNorm = pow(aSeed.x, 0.54);
      float r = R * rNorm * loosen;
      float a = aSeed.y * 6.2831853 + uTime * (0.35 + aSeed.z * 0.5);
      float boil = 1.0 + 0.035 * sin(uTime * 3.1 + aSeed.w * 40.0);
      p = vec2(cos(a), sin(a)) * r * boil;
      size = 2.8 + aSeed.z * 2.6 + (1.0 - rNorm) * 2.8;
      float hot = pow(1.0 - rNorm, 0.7);
      color = mix(vec3(0.96, 0.91, 0.80), vec3(1.0, 0.99, 0.97), hot);
      alpha = (0.50 + hot * 0.50) * pow(uEnvelope, 1.4);
      hard = 0.82;
    } else if (aKind < 1.5) {
      // Coma: smooth glowing envelope from 0.65R to 2.6R bridging nucleus into tails.
      float u = aSeed.x;
      float r = R * (0.65 + 1.95 * pow(u, 1.3)) * loosen;
      float a = aSeed.y * 6.2831853 + uTime * 0.12;
      p = vec2(cos(a), sin(a)) * r;
      // Gently swept downstream (positive x = uBack) with zero forward protrusion.
      p.x += max(0.0, p.x) * 0.45 + R * 0.25 * u;
      bool glow = fract(aSeed.w * 17.3) < 0.45;
      size = glow ? 8.5 + aSeed.z * 7.5 : 2.2 + aSeed.z * 2.2;
      color = mix(vec3(0.76, 0.90, 1.0), vec3(1.0, 0.88, 0.68), aSeed.w * 0.65);
      alpha = (glow ? 0.14 : 0.22) * pow(1.0 - u, 1.35) * uEnvelope;
      hard = glow ? 0.0 : 0.35;
    } else {
      bool ion = aKind < 2.5;
      float life = (ion ? uIonLife : uDustLife) * (0.8 + aSeed.w * 0.4);
      float age = fract(uTime / life + aSeed.x);
      float born = uTime - age * life;
      float live = step(uEmitStart, born) * step(born, uEmitStop);
      // Per-grain reach jitter (0.72..1.28) eliminates any uniform cutoff edge.
      float reachJitter = 0.72 + fract(aSeed.w * 7.13 + aSeed.y * 3.71) * 0.56;
      float L = (ion ? uIonReach : uDustReach) * uFrameW * reachJitter;
      // Larger soft volumetric grains blend the spray into a continuous luminous plume;
      // crisp smaller grains keep the particle texture vivid.
      bool soft = fract(aSeed.w * 13.7) < 0.28;
      // Grains accelerate away from the nucleus (radiation pressure / solar wind),
      // so equal-age bins thin out with distance: density falls naturally along the tail.
      float d = L * pow(age, ion ? 1.45 : 1.28) + R * 0.5;
      // Smoothly widen cone as the tail grows out after scatter so early regrowth is streamlined.
      float growElapsed = max(0.0, uTime - uGrowStart);
      float fanGrow = 0.45 + 0.55 * smoothstep(0.0, 1.35, growElapsed);
      float s;
      if (ion) {
        // Organic filamentary strands with Gaussian-like lateral scatter (no hard top/bottom edge).
        float strand = floor(aSeed.y * 5.0) / 4.0 * 2.0 - 1.0;
        float g1 = (aSeed.z + fract(aSeed.w * 11.3)) - 1.0;
        s = strand * 0.52 + g1 * 0.75;
        s += 0.07 * sin(d * 0.016 - uTime * 1.6 + strand * 4.2);
        float lateral = d * uIonTan * fanGrow * s;
        p = vec2(d, lateral + R * g1 * 0.65);
        size = soft ? 8.5 + aSeed.z * 8.0 : 1.9 + aSeed.z * 2.1;
        color = mix(vec3(0.86, 0.95, 1.0), vec3(0.36, 0.66, 1.0), pow(age, 0.65));
        float edgeFeather = exp(-s * s * 0.85);
        alpha = (soft ? 0.20 : 0.95) * pow(1.0 - age, 1.1) * (0.35 + 0.65 * edgeFeather);
      } else {
        // Wide warm dust fan curving away from the ion axis; Irwin-Hall (sum of 3 uniforms)
        // gives a smooth bell-shaped cross-section with zero straight-line cone edges.
        float g3 = (aSeed.y + aSeed.z + fract(aSeed.w * 5.31)) / 1.5 - 1.0;
        s = g3 * 1.18;
        // Older grains lag further behind the ion line: that lag is the natural curve.
        float axis = uDustSign * (uDustAxis * fanGrow * (0.45 + 0.95 * age));
        float lateral = d * uDustTan * fanGrow * s;
        vec2 dir = vec2(cos(axis), sin(axis));
        vec2 nrm = vec2(-dir.y, dir.x);
        p = dir * d + nrm * (lateral + R * (aSeed.w - 0.5) * 0.9);
        size = soft ? 10.0 + aSeed.w * 9.0 : 2.0 + aSeed.w * 2.2;
        color = mix(vec3(1.0, 0.88, 0.60), vec3(1.0, 0.54, 0.18), pow(age, 0.65));
        float edgeFeather = exp(-g3 * g3 * 1.35);
        alpha = (soft ? 0.18 : 0.88) * pow(1.0 - age, 1.08) * edgeFeather;
      }
      // Growth front: after a scatter the tail streams out of the nucleus instead of
      // appearing at full length. Detached grains (born before emission stopped)
      // fade out over ~0.75 s so they dissolve cleanly during gather.
      float front = growElapsed * uFrameW * 1.15;
      float detached = 1.0 - smoothstep(0.0, 0.75, uTime - uEmitStop);
      // Softly feather the growth front with per-grain jitter so regrowing tails
      // never show a flat vertical cutoff edge.
      float frontJitter = front * (0.76 + 0.42 * fract(aSeed.w * 19.7 + aSeed.z * 7.3));
      alpha *= live * smoothstep(0.0, 0.04, age) * (1.0 - smoothstep(frontJitter - 140.0, frontJitter, d)) * detached;
      hard = soft ? 0.0 : 0.55;
    }

    vec3 world = uHead + (uBack * p.x + uSide * p.y) * uUnit;
    vec4 mv = modelViewMatrix * vec4(world, 1.0);
    gl_Position = projectionMatrix * mv;
    gl_PointSize = size * uPixelRatio;
    vColor = color;
    vAlpha = alpha;
    vHard = hard;
  }
`

const fragmentShader = /* glsl */ `
  varying vec3 vColor;
  varying float vAlpha;
  varying float vHard;
  void main() {
    if (vAlpha <= 0.002) discard;
    float d = length(gl_PointCoord - 0.5) * 2.0;
    if (d > 1.0) discard;
    float core = exp(-d * d * (3.0 + vHard * 3.0));
    float a = clamp(vAlpha * core, 0.0, 1.0);
    if (a <= 0.002) discard;
    gl_FragColor = vec4(vColor * a, a);
  }
`

export interface CometPlumeFrame {
  /** Comet head, world space. */
  headX: number
  headY: number
  headZ: number
  /** 0 = pure glyph, 1 = pure comet. */
  glyphMix: number
  /** Seconds since the last frame; 0 freezes the plume. */
  delta: number
  /** CSS pixels of the canvas. */
  width: number
  height: number
  pixelRatio: number
  camera: PerspectiveCamera
  light: boolean
  /** Analytic forward direction in world space (optional; breaks 180° antipodal stall on leg reversal). */
  dirX?: number
  dirY?: number
  dirZ?: number
}

export interface CometPlume {
  readonly object: Points
  readonly geometryBytes: number
  update(frame: CometPlumeFrame): void
  /** Screen-space axis of the tail (unit, +y down), for the debug measurement. */
  readonly screenBack: { x: number; y: number }
  dispose(): void
}

function hash(i: number, salt: number): number {
  const x = Math.sin(i * 12.9898 + salt * 78.233) * 43758.5453
  return x - Math.floor(x)
}

export function createCometPlume(scale = 1): CometPlume {
  const n = {
    nucleus: Math.round(PLUME_COUNTS.nucleus * scale),
    coma: Math.round(PLUME_COUNTS.coma * scale),
    ion: Math.round(PLUME_COUNTS.ion * scale),
    dust: Math.round(PLUME_COUNTS.dust * scale),
  }
  const total = n.nucleus + n.coma + n.ion + n.dust
  const kinds = new Float32Array(total)
  const seeds = new Float32Array(total * 4)
  // Positions are computed in the vertex shader; three still needs a position attribute.
  const positions = new Float32Array(total * 3)
  let k = 0
  const fill = (count: number, kind: number) => {
    for (let i = 0; i < count; i++, k++) {
      kinds[k] = kind
      for (let c = 0; c < 4; c++) seeds[k * 4 + c] = hash(k, c + 1)
    }
  }
  fill(n.nucleus, KIND_NUCLEUS)
  fill(n.coma, KIND_COMA)
  fill(n.ion, KIND_ION)
  fill(n.dust, KIND_DUST)

  const geometry = new BufferGeometry()
  geometry.setAttribute('position', new BufferAttribute(positions, 3))
  geometry.setAttribute('aKind', new BufferAttribute(kinds, 1))
  geometry.setAttribute('aSeed', new BufferAttribute(seeds, 4))
  geometry.boundingSphere = null

  const uniforms = {
    uHead: { value: new Vector3() },
    uBack: { value: new Vector3(-1, 0, 0) },
    uSide: { value: new Vector3(0, 1, 0) },
    uUnit: { value: 0.01 },
    uFrameW: { value: 1440 },
    uPixelRatio: { value: 1 },
    uTime: { value: 0 },
    uEnvelope: { value: 1 },
    uEmitStart: { value: -1e9 },
    uEmitStop: { value: 1e9 },
    uGrowStart: { value: -1e9 },
    uDustSign: { value: 1 },
    uNucleusD: { value: PLUME.nucleusDiameter },
    uIonReach: { value: PLUME.ionReach },
    uDustReach: { value: PLUME.dustReach },
    uIonTan: { value: Math.tan((PLUME.ionHalfAngle * Math.PI) / 180) },
    uDustTan: { value: Math.tan(((PLUME.dustHalfAngle - 6) * Math.PI) / 180) },
    uDustAxis: { value: (PLUME.dustAxisOffset * Math.PI) / 180 },
    uIonLife: { value: PLUME.ionLife },
    uDustLife: { value: PLUME.dustLife },
  }
  const material = new ShaderMaterial({
    uniforms,
    vertexShader,
    fragmentShader,
    transparent: true,
    depthWrite: false,
    depthTest: false,
    blending: AdditiveBlending,
  })
  const object = new Points(geometry, material)
  object.name = 'comet-plume'
  object.frustumCulled = false
  object.renderOrder = 10

  let clock = 0
  let prevX = NaN
  let prevY = NaN
  let prevZ = NaN
  // Smoothed screen-plane heading of travel, as (right, up) components.
  let headR = 1
  let headU = 0
  let dustSign = 1
  let emitting = true
  const screenBack = { x: -1, y: 0 }
  const right = new Vector3()
  const up = new Vector3()
  const toHead = new Vector3()
  const forward = new Vector3()

  return {
    object,
    screenBack,
    geometryBytes: kinds.byteLength + seeds.byteLength + positions.byteLength,
    update(frame) {
      const dt = Math.max(0, frame.delta)
      clock += dt
      const cam = frame.camera
      cam.updateMatrixWorld()
      const e = cam.matrixWorld.elements
      right.set(e[0], e[1], e[2]).normalize()
      up.set(e[4], e[5], e[6]).normalize()
      forward.set(-e[8], -e[9], -e[10]).normalize()

      // Heading from the head's own motion, projected into the screen plane.
      // When the head reverses 180° across legs, linear blending (target - current) * f
      // crosses through (0, 0) where normalization stalls or flips back; rotate via
      // signed angle or snap immediately on >90° reversals instead.
      let targetR = NaN
      let targetU = NaN
      if (Number.isFinite(prevX) && dt > 0) {
        const vx = (frame.headX - prevX) / dt
        const vy = (frame.headY - prevY) / dt
        const vz = (frame.headZ - prevZ) / dt
        const r = vx * right.x + vy * right.y + vz * right.z
        const u = vx * up.x + vy * up.y + vz * up.z
        const speed = Math.hypot(r, u)
        if (speed > 1e-3) {
          targetR = r / speed
          targetU = u / speed
        }
      }
      if (!Number.isFinite(targetR) && Number.isFinite(frame.dirX) && Number.isFinite(frame.dirY) && Number.isFinite(frame.dirZ)) {
        const r = frame.dirX! * right.x + frame.dirY! * right.y + frame.dirZ! * right.z
        const u = frame.dirX! * up.x + frame.dirY! * up.y + frame.dirZ! * up.z
        const speed = Math.hypot(r, u)
        if (speed > 1e-4) {
          targetR = r / speed
          targetU = u / speed
        }
      }
      if (Number.isFinite(targetR)) {
        const dot = headR * targetR + headU * targetU
        // Snap immediately while the tail is not emitting, on first frame, or on >90° reversal
        // so antipodal linear interpolation can never stall at (0, 0) and stay stuck on the old direction.
        if (!emitting || !Number.isFinite(prevX) || dot < 0) {
          headR = targetR
          headU = targetU
        } else {
          const follow = 1 - Math.exp(-PLUME.headingFollow * dt)
          const curAngle = Math.atan2(headU, headR)
          const tgtAngle = Math.atan2(targetU, targetR)
          let diff = tgtAngle - curAngle
          if (diff > Math.PI) diff -= Math.PI * 2
          else if (diff < -Math.PI) diff += Math.PI * 2
          const nextAngle = curAngle + diff * follow
          headR = Math.cos(nextAngle)
          headU = Math.sin(nextAngle)
        }
      }
      prevX = frame.headX
      prevY = frame.headY
      prevZ = frame.headZ

      // Tail points away from the heading; side is the in-plane normal.
      const bR = -headR
      const bU = -headU
      uniforms.uBack.value.set(0, 0, 0).addScaledVector(right, bR).addScaledVector(up, bU)
      uniforms.uSide.value.set(0, 0, 0).addScaledVector(right, -bU).addScaledVector(up, bR)
      screenBack.x = bR
      screenBack.y = -bU
      // Dust hangs on the screen-lower side of the ion tail; blended so a vertical
      // heading crosses over smoothly instead of flipping.
      const targetSign = Math.max(-1, Math.min(1, -bR * 4)) || 1
      dustSign += (targetSign - dustSign) * (1 - Math.exp(-1.5 * dt))
      if (!Number.isFinite(dustSign) || Math.abs(dustSign) < 0.35) dustSign = dustSign < 0 ? -0.35 : 0.35

      uniforms.uHead.value.set(frame.headX, frame.headY, frame.headZ)
      toHead.copy(uniforms.uHead.value).sub(cam.position)
      const depth = Math.max(0.01, toHead.dot(forward))
      const fov = (cam.fov * Math.PI) / 180
      uniforms.uUnit.value = (2 * depth * Math.tan(fov / 2)) / Math.max(1, frame.height)
      uniforms.uFrameW.value = frame.width
      uniforms.uPixelRatio.value = frame.pixelRatio
      uniforms.uTime.value = clock
      uniforms.uDustSign.value = dustSign

      const presence = Math.min(1, Math.max(0, 1 - frame.glyphMix))
      const envelope = presence * presence * (3 - 2 * presence)
      uniforms.uEnvelope.value = (frame.light ? 0.55 : 1) * envelope
      // Emission is a state, not a fade: it stops the moment the glyph starts to
      // take hold and restarts once the nucleus has condensed again.
      if (emitting && frame.glyphMix > 0.08) {
        emitting = false
        uniforms.uEmitStop.value = clock
      } else if (!emitting && frame.glyphMix < 0.32) {
        emitting = true
        uniforms.uEmitStart.value = clock - PLUME.dustLife * 1.3
        uniforms.uGrowStart.value = clock
        uniforms.uEmitStop.value = 1e9
      }
      object.visible = envelope > 0.001 || uniforms.uEmitStop.value > clock - PLUME.dustLife * 1.2
    },
    dispose() {
      geometry.dispose()
      material.dispose()
      object.removeFromParent()
    },
  }
}
