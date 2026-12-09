import { describe, it } from 'vitest'

describe('only skipped', () => {
  it.skip('is skipped', () => {})
  it.todo('is todo')
})
