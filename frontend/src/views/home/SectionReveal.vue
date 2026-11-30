<script setup lang="ts">
/** A single layout-preserving wrapper; all visual state comes from scroll progress. */
import { computed, watch } from 'vue'
import { useReveal } from './useHomeMotion'

const props = withDefaults(
  defineProps<{
    /** Legacy ms value: mapped to spatial stagger capped at 32px. */
    delay?: number
  }>(),
  { delay: 0 },
)

const { target, progress } = useReveal<HTMLDivElement>(props.delay)

function easeOutCubic(t: number): number {
  const c = Math.min(1, Math.max(0, t))
  return 1 - Math.pow(1 - c, 3)
}

const motionStyle = computed(() => {
  const raw = progress.value
  const eased = easeOutCubic(raw)
  const remaining = 1 - eased
  return {
    opacity: String(Number(eased.toFixed(4))),
    // Clear the transform at rest so card backdrop/compositing is unaffected.
    transform:
      remaining === 0
        ? 'none'
        : `translateY(${Number((36 * remaining).toFixed(2))}px) scale(${Number((1 - 0.03 * remaining).toFixed(4))})`,
    willChange: raw > 0 && raw < 1 ? 'opacity, transform' : '',
    pointerEvents: raw === 0 ? ('none' as const) : undefined,
  }
})

// Vue normally patches on a microtask. Focus must expose the wrapper in the
// focusin call itself; use the same progress-derived style for that sync write.
// Scroll updates still arrive only after the shared batch of layout reads.
watch([target, motionStyle], ([element, style]) => {
  if (element) Object.assign(element.style, { ...style, pointerEvents: style.pointerEvents ?? '' })
}, { flush: 'sync' })
</script>

<template>
  <div ref="target" :style="motionStyle">
    <slot />
  </div>
</template>
