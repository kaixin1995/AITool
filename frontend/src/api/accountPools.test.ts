import { beforeEach, describe, expect, it, vi } from 'vitest'
import { httpPost, notify } from './http'
import { autoGenerateAccountPools, previewAutoAccountPools, syncAllAccountPools } from './accountPools'

vi.mock('./http', () => ({ httpGet: vi.fn(), httpPost: vi.fn(), httpPut: vi.fn(), httpDelete: vi.fn(), notify: vi.fn() }))

beforeEach(() => vi.resetAllMocks())

describe('syncAllAccountPools', () => {
  it('does not warn when synchronization succeeds', async () => {
    vi.mocked(httpPost).mockResolvedValueOnce(undefined)
    await expect(syncAllAccountPools()).resolves.toBeUndefined()
    expect(httpPost).toHaveBeenCalledWith('/api/admin/account-pools/sync-all')
    expect(notify).not.toHaveBeenCalled()
  })

  it('warns with a manual retry path and preserves the rejection on failure', async () => {
    const error = new Error('network error')
    vi.mocked(httpPost).mockRejectedValueOnce(error)
    await expect(syncAllAccountPools()).rejects.toBe(error)
    expect(notify).toHaveBeenCalledWith('warning', expect.stringContaining('号池同步失败'))
    expect(notify).toHaveBeenCalledWith('warning', expect.stringContaining('路由管理'))
    expect(notify).toHaveBeenCalledWith('warning', expect.stringContaining('逐个点击「同步」'))
    expect(notify).toHaveBeenCalledWith('warning', expect.stringContaining('此前操作的结果不受影响'))
  })
})

describe('auto account pools API', () => {
  it('posts preview request to auto-preview endpoint', async () => {
    const mockRes = { items: [], unclassifiedUnmappedSites: [] }
    vi.mocked(httpPost).mockResolvedValueOnce(mockRes)
    await expect(previewAutoAccountPools({ priorityMode: 'oauth_first' })).resolves.toEqual(mockRes)
    expect(httpPost).toHaveBeenCalledWith('/api/admin/account-pools/auto-preview', { priorityMode: 'oauth_first' })
  })

  it('posts generate request to auto-generate endpoint', async () => {
    const mockRes = {
      createdCount: 1,
      updatedCount: 0,
      pools: [],
      bootstrap: { bootstrappedAccounts: 2, bootstrappedSites: 1, importedModels: 10, warnings: [] },
    }
    vi.mocked(httpPost).mockResolvedValueOnce(mockRes)
    await expect(autoGenerateAccountPools({
      autoImportModels: true,
      priorityMode: 'oauth_first',
      claimExistingRoutes: true,
    })).resolves.toEqual(mockRes)
    expect(httpPost).toHaveBeenCalledWith('/api/admin/account-pools/auto-generate', {
      autoImportModels: true,
      priorityMode: 'oauth_first',
      claimExistingRoutes: true,
    })
  })
})
