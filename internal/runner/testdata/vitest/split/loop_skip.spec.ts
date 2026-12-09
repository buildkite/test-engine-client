import { describe, it } from 'vitest'

describe('loop skip', () => {
  for (const n of [1, 2, 3]) {
    it.skipIf(n === 2)(`case ${n}`, () => {})
  }
})
