import { describe, expect, it } from 'vitest'
import { Vector3 } from 'three'
import { createChoreography } from '../choreography'
import { createEmissionTable, fillEmissionTable } from '../ParticleEngine'
import { writeCometFlowBasis, writeCometFlowBasisFromAxis } from '../cometFlow'

const options = { brandCount: 28, amplitudeX: 2.56, swayY: 0, swayZ: 0 }

describe('world birth flow', () => {
  it.each([0, 1])('keeps leg %s oblique, right handed and continuous throughout travel', leg => {
    const choreography = createChoreography(options)
    choreography.update(leg * 12 + 0.15)
    const table = createEmissionTable(96), out = new Float64Array(9)
    const previous = new Float64Array(9)
    let samples = 0
    for (let frame = 0; frame < 360; frame++) {
      choreography.update(1 / 60)
      fillEmissionTable(table, choreography, { x: 0, y: 0, z: 0 })
      const original = [table.xyz.slice(), table.vel.slice(), table.axis.slice(), table.side1.slice(), table.side2.slice()]
      writeCometFlowBasis(out, table)
      const axis = new Vector3().fromArray(out), side1 = new Vector3().fromArray(out, 3), side2 = new Vector3().fromArray(out, 6)
      expect(Math.hypot(axis.x, axis.y)).toBeGreaterThan(0.8)
      for (const v of [axis, side1, side2]) expect(v.length()).toBeCloseTo(1, 12)
      expect(axis.dot(side1)).toBeCloseTo(0, 12)
      expect(axis.dot(side2)).toBeCloseTo(0, 12)
      expect(side1.dot(side2)).toBeCloseTo(0, 12)
      expect(axis.clone().cross(side1).distanceTo(side2)).toBeLessThan(1e-12)
      expect(Math.hypot(axis.x, axis.y)).toBeGreaterThan(0.8)
      expect(Math.abs(axis.z)).toBeGreaterThan(0.12)
      expect(Math.abs(axis.z)).toBeLessThan(0.6)
      expect(axis.x * table.axis[0]).toBeGreaterThan(0)
      if (samples++) {
        for (let j = 0; j < 9; j++) expect(Math.abs(out[j]! - previous[j]!)).toBeLessThan(0.03)
      }
      previous.set(out)
      expect([table.xyz, table.vel, table.axis, table.side1, table.side2]).toEqual(original)
    }
  })

  it('uses continuous world phase across Z boundaries with no camera or retained caller state', () => {
    const table = createEmissionTable(2), a = new Float64Array(9), b = new Float64Array(9).fill(99)
    table.axis.set([0.12, 0, -0.993]); table.vel.set([-1, 0, 8])
    let previous = new Float64Array(9)
    for (let i = 0; i < 500; i++) {
      table.xyz.set([2.56, 0, 179 + i / 100])
      writeCometFlowBasis(a, table); writeCometFlowBasis(b, table)
      expect(a).toEqual(b)
      if (i > 0) expect(Math.hypot(...a.map((v, j) => v - previous[j]!))).toBeLessThan(0.002)
      previous = a.slice()
    }
    const before = a.slice()
    table.xyz[2] += 20
    writeCometFlowBasis(a, table)
    expect(Math.hypot(...a.map((v, j) => v - before[j]!))).toBeGreaterThan(0.001)
  })

  it('flips tail flow direction >= 120 deg between opposite legs without fixed y/z bias and handles +/-up degeneracy', () => {
    const a = new Float64Array(9), b = new Float64Array(9)
    const tableA = createEmissionTable(2), tableB = createEmissionTable(2)
    // Opposite horizontal directions (+x vs -x) with zero y
    tableA.axis.set([-0.8, 0, -0.6]); tableA.xyz.set([0, 0, 10])
    tableB.axis.set([0.8, 0, -0.6]); tableB.xyz.set([0, 0, 10])
    writeCometFlowBasis(a, tableA)
    writeCometFlowBasis(b, tableB)
    // No constant y bias when axisY === 0
    expect(Math.abs(a[1]!)).toBeLessThan(1e-9)
    expect(Math.abs(b[1]!)).toBeLessThan(1e-9)
    // 2D screen-plane angle between opposite legs is 180 deg (>= 120 deg)
    const angleDeg = Math.acos(Math.max(-1, Math.min(1, a[0]! * b[0]! + a[1]! * b[1]!))) * 180 / Math.PI
    expect(angleDeg).toBeGreaterThanOrEqual(120)

    // Degenerate axis parallel to +/- world up still produces an orthonormal right-handed basis
    for (const ySign of [1, -1]) {
      const upTable = createEmissionTable(2)
      upTable.axis.set([0, ySign, 0]); upTable.xyz.set([1, 2, 3])
      const out = new Float64Array(9)
      writeCometFlowBasis(out, upTable)
      const axis = new Vector3().fromArray(out)
      const side1 = new Vector3().fromArray(out, 3)
      const side2 = new Vector3().fromArray(out, 6)
      expect(axis.y).toBeCloseTo(ySign, 12)
      expect(axis.length()).toBeCloseTo(1, 12)
      expect(side1.length()).toBeCloseTo(1, 12)
      expect(side2.length()).toBeCloseTo(1, 12)
      expect(axis.dot(side1)).toBeCloseTo(0, 12)
      expect(axis.dot(side2)).toBeCloseTo(0, 12)
      expect(side1.dot(side2)).toBeCloseTo(0, 12)
      expect(axis.clone().cross(side1).distanceTo(side2)).toBeLessThan(1e-12)
    }
  })

  it('derives zero and near-zero axis fallbacks from table chain or headX/headZ phase instead of a fixed constant', () => {
    // 1. table fallback order: axis -> vel -> side1
    const fromVel = createEmissionTable(2)
    fromVel.xyz.set([1, 0, 2])
    fromVel.axis.set([0, 0, 0])
    fromVel.vel.set([0, 0.6, 0.8])
    fromVel.side1.set([1, 0, 0])
    const velOut = new Float64Array(9)
    writeCometFlowBasis(velOut, fromVel)
    expect(velOut[1]).toBeGreaterThan(0.5)

    const fromSide1 = createEmissionTable(2)
    fromSide1.xyz.set([1, 0, 2])
    fromSide1.axis.set([0, 0, 0])
    fromSide1.vel.set([0, 0, 0])
    fromSide1.side1.set([0.6, 0.8, 0])
    const side1Out = new Float64Array(9)
    writeCometFlowBasis(side1Out, fromSide1)
    expect(side1Out[0]).toBeCloseTo(0.6, 6)
    expect(side1Out[1]).toBeCloseTo(0.8, 6)

    // 2. All-zero table & pure function zero/near-zero inputs use phase-derived unit basis, never [-1, 0, 0]
    for (const [ax, ay, az] of [[0, 0, 0], [1e-10, 0, 0]] as const) {
      const outA = new Float64Array(9)
      const outB = new Float64Array(9)
      writeCometFlowBasisFromAxis(outA, 0, 0, ax, ay, az)
      writeCometFlowBasisFromAxis(outB, 10, 5, ax, ay, az)
      // Must not be hardcoded [-1, 0, 0]
      expect(Math.hypot(outA[0]! + 1, outA[1]!, outA[2]!)).toBeGreaterThan(0.05)
      // Must vary with (headX, headZ)
      expect(Math.hypot(outA[0]! - outB[0]!, outA[1]! - outB[1]!, outA[2]! - outB[2]!)).toBeGreaterThan(0.05)
      for (const out of [outA, outB]) {
        const axis = new Vector3().fromArray(out)
        const side1 = new Vector3().fromArray(out, 3)
        const side2 = new Vector3().fromArray(out, 6)
        expect(axis.length()).toBeCloseTo(1, 12)
        expect(side1.length()).toBeCloseTo(1, 12)
        expect(side2.length()).toBeCloseTo(1, 12)
        expect(axis.dot(side1)).toBeCloseTo(0, 12)
        expect(axis.dot(side2)).toBeCloseTo(0, 12)
        expect(side1.dot(side2)).toBeCloseTo(0, 12)
        expect(axis.clone().cross(side1).distanceTo(side2)).toBeLessThan(1e-12)
      }
    }
  })
})
