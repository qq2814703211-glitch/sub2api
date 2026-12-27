import { expect, it } from 'vitest'
import { mountFlow } from './flowFixture'

// A hollow mark sampled out of spatial order. Compare each point to ITS OWN
// resting upload. A sector wipe leaves whole sectors parked while others move.
it.each([0, 1, 2, 3])('moves the entire outline together in both transitions on leg %i', (leg) => {
  const h = mountFlow()
  h.advance(leg * 12 + 0.1)
  const source = h.xyz.slice()
  const samples = []
  let last = 0.1
  for (const t of [1.8, 2.5, 3.2, 8.8, 9.5, 10.2]) {
    h.advance(t - last)
    last = t
    samples.push({ t, pos: h.xyz.slice(), alpha: h.rgba.filter((_, k) => k % 4 === 3) })
  }
  h.advance(1.7)
  for (const { t, pos, alpha } of samples) {
    const ref = t < 6 ? source : h.xyz
    let moving = 0
    for (let k = 0; k < pos.length; k += 3) {
      if (Math.hypot(pos[k] - ref[k], pos[k + 1] - ref[k + 1], pos[k + 2] - ref[k + 2]) > 0.12) moving++
    }
    expect.soft(moving / h.n, `active at ${t}`).toBeGreaterThan(0.95)
    // No region switches to the travel ink while another is still at rest.
    expect.soft(Math.max(...alpha) - Math.min(...alpha), `ink spread at ${t}`).toBeLessThan(0.35)
  }
})
