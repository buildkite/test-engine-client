import { describe, expect, it, test } from 'vitest'

describe('failing each', () => {
  test.each([1, 2])('row %i', (n) => {
    expect(n).toBe(1)
  })

  it('passes', () => {
    expect(true).toBe(true)
  })
})
