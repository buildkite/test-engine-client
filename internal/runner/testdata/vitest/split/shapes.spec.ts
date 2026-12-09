import { describe, expect, it, test } from 'vitest'

describe('shapes', () => {
  describe('nested', () => {
    it('is deep', () => {
      expect(1).toBe(1)
    })
  })

  test.each([1, 2])('row %i', (n) => {
    expect(n).toBeGreaterThan(0)
  })

  for (const name of ['a', 'b']) {
    it(`loop ${name}`, () => {
      expect(name).toBeTruthy()
    })
  }

  it('compares a > b', () => {
    expect(2).toBeGreaterThan(1)
  })

  it.skip('is skipped', () => {})
})
