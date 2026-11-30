<script setup lang="ts">
/**
 * Vue shell around the three.js particle engine.
 *
 * The shell owns mount/unmount, explicit motion preference, scroll parallax,
 * sizing, tab visibility, and the fixed cosmos palette — and nothing that is
 * the engine's. The container is `pointer-events-none`: the engine reads
 * pointer moves off `window` so the background never swallows a click meant
 * for the page.
 */
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { BRANDS } from './engine/constants'
import type { BrandDescriptor, CometPhase, EngineStats } from './engine/types'
import { ParticleEngine } from './engine/ParticleEngine'
import { probeQualityProfile, readDeviceHints } from './engine/quality'

const props = withDefaults(
  defineProps<{
    /** Pause the render loop without tearing the scene down (modal open, tab out). */
    active?: boolean
    /** Explicit reduced-motion / pause toggle controlled by the page. */
    reducedMotion?: boolean
    brands?: BrandDescriptor[]
  }>(),
  { active: true, reducedMotion: false }
)

const emit = defineEmits<{
  brandChange: [slug: string, index: number]
  phaseChange: [phase: CometPhase]
}>()

const host = ref<HTMLDivElement | null>(null)
/** WebGL unavailable or the context blew up: fall back to a static backdrop. */
const failed = ref(false)
/** The existing space photograph remains visible for both saved theme preferences. */
const skyVisible = true

let engine: ParticleEngine | null = null
let resizeObserver: ResizeObserver | null = null

function handleWindowResize(): void {
  engine?.resize()
}

function syncScrollParallax(): void {
  if (!engine || typeof window === 'undefined') return
  const maxScroll = Math.max(
    document.documentElement.scrollHeight - window.innerHeight,
    window.innerHeight,
    1
  )
  const ratio = Math.min(1, Math.max(0, window.scrollY / maxScroll))
  engine.setScrollProgress?.(ratio)
}

function handleVisibilityChange(): void {
  if (!engine || !props.active) return
  if (document.hidden) engine.stop()
  else engine.start()
}

onMounted(() => {
  const container = host.value
  if (!container) return

  // Explicit page-level motion control: do not let OS-level prefers-reduced-motion
  // silently downgrade GPU tier or freeze the signature homepage particle canvas.
  const hints = { ...readDeviceHints(), reducedMotion: props.reducedMotion }
  const quality = probeQualityProfile(window.innerWidth, hints)

  try {
    engine = new ParticleEngine({
      container,
      brands: props.brands ?? BRANDS,
      isLightTheme: false,
      reducedMotion: props.reducedMotion,
      quality,
      onBrandChange: (slug, index) => emit('brandChange', slug, index),
      onPhaseChange: (phase) => emit('phaseChange', phase),
      onError: () => {
        failed.value = true
      },
    })
  } catch {
    // No WebGL, or the driver refused a context. Degrade instead of throwing
    // inside a lifecycle hook, which would blank the whole route.
    failed.value = true
    engine = null
    return
  }

  syncScrollParallax()
  if (props.active) engine.start()

  window.addEventListener('scroll', syncScrollParallax, { passive: true })

  if (typeof ResizeObserver !== 'undefined') {
    resizeObserver = new ResizeObserver(() => engine?.resize())
    resizeObserver.observe(container)
  } else {
    window.addEventListener('resize', handleWindowResize)
  }

  // Visibility is a hard pause: the render loop is cancelled, not skipped, so a
  // hidden tab costs no CPU at all.
  document.addEventListener('visibilitychange', handleVisibilityChange)
})

watch(
  () => props.active,
  (value) => {
    if (value) engine?.start()
    else engine?.stop()
  }
)

watch(
  () => props.reducedMotion,
  (value) => {
    engine?.setReducedMotion(value)
  }
)

onBeforeUnmount(() => {
  document.removeEventListener('visibilitychange', handleVisibilityChange)
  window.removeEventListener('scroll', syncScrollParallax)

  resizeObserver?.disconnect()
  resizeObserver = null

  window.removeEventListener('resize', handleWindowResize)

  engine?.dispose()
  engine = null
})

defineExpose({
  getStats: (): EngineStats | null => engine?.getStats() ?? null,
})
</script>

<template>
  <div
    ref="host"
    class="pointer-events-none fixed inset-0 z-0 overflow-hidden"
    aria-hidden="true"
    data-testid="home-particle-background"
  >
    <div v-show="skyVisible" class="home-space-sky absolute inset-0" />

    <!-- A failed canvas leaves the existing photograph visible. -->
    <div
      v-if="failed"
      class="home-particle-fallback home-particle-fallback--on-sky absolute inset-0 bg-transparent"
    />
  </div>
</template>

<style scoped>
.home-space-sky {
  background-image: url('@/features/home-particle/assets/space/stars-milkyway.webp');
  background-size: cover;
  background-position: center;
  background-repeat: no-repeat;
}

:deep(canvas) {
  position: absolute;
  inset: 0;
}

@media (max-width: 900px), (max-resolution: 1.5dppx) {
  .home-space-sky {
    background-image: url('@/features/home-particle/assets/space/stars-milkyway-lite.webp');
  }
}

.home-particle-fallback::after {
  content: '';
  position: absolute;
  inset: 0;
  background-image: radial-gradient(circle, rgb(148 163 184 / 0.5) 1px, transparent 1px);
  background-size: 46px 46px;
  opacity: 0.35;
}

.home-particle-fallback--on-sky {
  background-color: transparent;
}

.home-particle-fallback--on-sky::after {
  display: none;
}
</style>
