import { beforeEach, describe, expect, it, vi } from 'vitest'
import { httpGet, httpPost } from './http'
import { createAccessKey, getAccessKeyPlain, listAccessKeys } from './accessKeys'

vi.mock('./http', () => ({ httpGet: vi.fn(), httpPost: vi.fn() }))
beforeEach(() => vi.resetAllMocks())

describe('access keys api', () => {
  it('lists access keys', async () => {
    await listAccessKeys()
    expect(httpGet).toHaveBeenCalledWith('/api/admin/access-keys')
  })

  it('creates an access key with optional route restrictions', async () => {
    await createAccessKey('prod', ['main'])
    expect(httpPost).toHaveBeenCalledWith('/api/admin/access-keys/create', { keyName: 'prod', allowedRouteNames: ['main'] })
  })

  it('fetches plain key on demand for a key id', async () => {
    await getAccessKeyPlain('key-1')
    expect(httpGet).toHaveBeenCalledWith('/api/admin/access-keys/key-1/plain')
  })
})
