import { describe, expect, it, vi } from 'vitest'
import { isChunkLoadError, recoverFromChunkError } from './chunkRecovery'

describe('chunkRecovery', () => {
  it('recognizes Vite and browser dynamic import chunk failures', () => {
    expect(isChunkLoadError(new TypeError('Failed to fetch dynamically imported module: https://example.com/assets/UsageLogsView-abc.js'))).toBe(true)
    expect(isChunkLoadError(new Error('Importing a module script failed.'))).toBe(true)
    expect(isChunkLoadError(new Error('error loading dynamically imported module'))).toBe(true)
    expect(isChunkLoadError(new Error('Unable to preload CSS for /assets/foo.css'))).toBe(true)
    expect(isChunkLoadError(new Error('Ordinary business error'))).toBe(false)
    expect(isChunkLoadError(null)).toBe(false)
  })

  it('navigates to target route once and blocks reload loops within cooldown', () => {
    const store = new Map<string, string>()
    const storage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => { store.set(k, v) }
    }
    const nav = vi.fn()

    expect(recoverFromChunkError('/usage-logs?page=2', 100_000, storage, nav)).toBe(true)
    expect(nav).toHaveBeenCalledTimes(1)
    expect(nav).toHaveBeenCalledWith('/usage-logs?page=2')

    // 15s 冷却期内不重复触发，防止死循环
    expect(recoverFromChunkError('/usage-logs?page=2', 105_000, storage, nav)).toBe(false)
    expect(nav).toHaveBeenCalledTimes(1)

    // 超过 15s 冷却期后允许再次自动恢复
    expect(recoverFromChunkError('/access-keys', 120_000, storage, nav)).toBe(true)
    expect(nav).toHaveBeenCalledTimes(2)
    expect(nav).toHaveBeenLastCalledWith('/access-keys')
  })
})
