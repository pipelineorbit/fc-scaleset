import { describe, expect, it } from 'vitest'
import { safeWebURL } from './format'
import { closestSample, drawPath } from './samples'

describe('sample chart', () => {
  it('uses time distance even when samples were collected at irregular intervals', () => {
    const points = [{ at: 30 }, { at: 50 }, { at: 61 }, { at: 203 }]
    expect(closestSample(points, 57)).toBe(2)
    expect(closestSample(points, 0)).toBe(0)
    expect(closestSample(points, 250)).toBe(3)
  })

  it('preserves spikes and gaps when reducing crowded sections of a line', () => {
    const points = [
      { x: 0, y: 10 }, { x: 1, y: 9 }, { x: 2, y: 0 }, { x: 3, y: 12 },
      { x: 4, y: null }, { x: 5, y: 8 }, { x: 6, y: 11 },
    ]
    expect(drawPath(points, 1)).toBe('M0.00,10.00 L2.00,0.00 L3.00,12.00 M5.00,8.00 L6.00,11.00')
  })
})

describe('external workflow links', () => {
  it('supports GitHub Enterprise Server links without activating non-web schemes or credentials', () => {
    expect(safeWebURL('https://git.example.org/org/repo/actions/runs/42')).toBe('https://git.example.org/org/repo/actions/runs/42')
    expect(safeWebURL('javascript:alert(1)')).toBeUndefined()
    expect(safeWebURL('https://user:pass@git.example.org')).toBeUndefined()
  })
})
