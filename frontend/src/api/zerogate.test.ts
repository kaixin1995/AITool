import { describe, expect, it, vi } from 'vitest'
import { attachApprovalTokenHeader } from './http'
import * as authApi from './auth'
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

  it('calls offline trust sync and offline approval endpoints with skipErrorNotify', async () => {
    const postSpy = vi.spyOn(httpModule, 'httpPost')
      .mockResolvedValueOnce({ enabled: true, ready: true, deviceCount: 1, ttlDays: 30, pendingAuditCount: 0 })
      .mockResolvedValueOnce({ cid: 'c1', pollToken: 'pt1', qrPayload: 'zg-offline://auth?d=abc', act: 'approve', title: 't', host: 'h', expiresAt: '', expiresIn: 120 })
      .mockResolvedValueOnce({ cid: 'c1', act: 'approve', status: 'verified', remainingSeconds: 0, approvalToken: 'zgoff_appr:tok' })
      .mockResolvedValueOnce({ ok: true, cid: 'c1', act: 'approve', status: 'verified', deviceId: 'd1', deviceName: 'Phone', actor: 'alice', approvalToken: 'zgoff_appr:tok' })

    const syncRes = await zerogateApi.syncZeroGateOfflineTrust()
    expect(syncRes.ready).toBe(true)
    expect(postSpy).toHaveBeenNthCalledWith(1, '/api/admin/system/zerogate/offline-trust/sync', {}, { skipErrorNotify: true })

    const ch = await zerogateApi.startZeroGateOfflineApproval({ actionKey: 'sites.delete', method: 'DELETE', path: '/api/admin/sites/1' })
    expect(ch.cid).toBe('c1')
    expect(postSpy).toHaveBeenNthCalledWith(
      2,
      '/api/admin/system/zerogate/approvals/offline',
      { actionKey: 'sites.delete', method: 'DELETE', path: '/api/admin/sites/1' },
      { skipErrorNotify: true }
    )

    const polled = await zerogateApi.pollZeroGateOfflineApproval('c1', 'pt1')
    expect(polled.approvalToken).toBe('zgoff_appr:tok')

    const submitted = await zerogateApi.submitZeroGateOfflineApproval('zgoff1.abc', 'pt1')
    expect(submitted.approvalToken).toBe('zgoff_appr:tok')
    expect(postSpy).toHaveBeenNthCalledWith(
      4,
      '/api/admin/system/zerogate/approvals/offline/submit',
      { code: 'zgoff1.abc', pollToken: 'pt1' },
      { skipErrorNotify: true }
    )
    postSpy.mockRestore()
  })

  it('calls offline login challenge, submit and exchange endpoints cleanly', async () => {
    const postSpy = vi.spyOn(httpModule, 'httpPost')
      .mockResolvedValueOnce({ cid: 'c2', pollToken: 'pt2', qrPayload: 'zg-offline://auth?d=xyz', act: 'login', title: 't', host: 'h', expiresAt: '', expiresIn: 120 })
      .mockResolvedValueOnce({ ok: true, cid: 'c2', act: 'login', status: 'verified', deviceId: 'd1', deviceName: 'Phone', actor: 'alice', exchangeCode: 'ex-1' })
      .mockResolvedValueOnce({ accessToken: 'acc', refreshToken: '', accessTokenExpiresAt: '2026-12-31T17:00:00+08:00', refreshTokenExpiresAt: '2026-12-31T17:00:00+08:00' })

    const ch = await authApi.startOfflineLoginChallenge()
    expect(ch.cid).toBe('c2')
    const sub = await authApi.submitOfflineProof('zgoff1.xyz', 'pt2')
    expect(sub.exchangeCode).toBe('ex-1')
    const tok = await authApi.exchangeOfflineLoginCode('ex-1')
    expect(tok.accessToken).toBe('acc')
    expect(tok.refreshToken).toBe('')
    postSpy.mockRestore()
  })
})
