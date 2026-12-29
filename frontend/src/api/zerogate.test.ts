import { describe, expect, it, vi } from 'vitest'
import { attachApprovalTokenHeader } from './http'
import * as zerogateApi from './zerogate'
import * as httpModule from './http'

describe('ZeroGate frontend integration helpers', () => {
  it('attaches X-ZeroGate-Approval-Token on plain header object', () => {
    const cfg = attachApprovalTokenHeader({ headers: { Accept: 'application/json' } }, 'jwt-token-123')
    expect((cfg.headers as Record<string, string>)['X-ZeroGate-Approval-Token']).toBe('jwt-token-123')
  })

  it('attaches X-ZeroGate-Approval-Token via Headers.set when available', () => {
    const set = vi.fn()
    attachApprovalTokenHeader({ headers: { set } as unknown as Record<string, string> }, 'jwt-token-456')
    expect(set).toHaveBeenCalledWith('X-ZeroGate-Approval-Token', 'jwt-token-456')
  })

  it('passes extended timeout and skipErrorNotify to waitZeroGateApproval', async () => {
    const getSpy = vi.spyOn(httpModule, 'httpGet').mockResolvedValueOnce({
      ticketId: 'tk-1',
      status: 'approved',
      requireBiometric: false,
      remainingSeconds: 100,
      approvalJwt: 'jwt-abc'
    })
    const res = await zerogateApi.waitZeroGateApproval('tk-1', 25)
    expect(res.status).toBe('approved')
    expect(getSpy).toHaveBeenCalledWith(
      '/api/admin/system/zerogate/approvals/tk-1/wait?timeout=25',
      expect.objectContaining({
        timeout: 40000,
        skipErrorNotify: true
      })
    )
    getSpy.mockRestore()
  })
})
