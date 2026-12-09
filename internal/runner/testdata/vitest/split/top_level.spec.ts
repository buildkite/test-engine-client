import { describe, expect, it } from 'vitest'

it('runs at the top level', () => {
  expect(true).toBe(true)
})

describe('top level', () => {
  it('has a suite too', () => {
    expect(true).toBe(true)
  })
})
