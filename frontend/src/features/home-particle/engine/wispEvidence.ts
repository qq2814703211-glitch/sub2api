// The probe and deterministic regression tests share one fail-closed contract.
export interface WispEvidence {
  ids: number
  visible: number
  release: number
  arrival: number
  inkSpread: number
  meanRadius: number
  coverage: number
  isolated: number
  edge: number
  displacement: number
  deformation: number
  jump: number
  frames: number
  paired: number
  fresh: boolean
  marker: boolean
  readback: boolean
}
export function judgeWisp(m: WispEvidence) {
  if (
    !m.fresh ||
    !m.marker ||
    !m.readback ||
    !(m.frames >= 2 && m.paired >= 2 && m.ids > 0) ||
    !Number.isFinite(
      m.ids +
        m.visible +
        m.release +
        m.arrival +
        m.inkSpread +
        m.meanRadius +
        m.coverage +
        m.isolated +
        m.edge +
        m.displacement +
        m.deformation +
        m.jump +
        m.frames +
        m.paired,
    )
  )
    return 'invalid'
  if (m.visible !== m.ids) return 'transparent'
  if (m.displacement < 0.001) return 'stationary'
  if (m.jump > 0.55) return 'discontinuous'
  if (m.deformation < 0.001) return 'rigid'
  if (m.isolated > 0.1) return 'dispersed'
  if (m.edge <= 0 || m.edge >= 0.8) return 'hard edge'
  if (m.release < 0.95) return 'partial release'
  if (m.arrival < 0.95) return 'partial arrival'
  if (m.inkSpread > 0.35) return 'swept ink'
  if (m.meanRadius > 0.85) return 'wide section'
  if (m.coverage < 0.96) return 'glyph'
  return 'numeric-only'
}