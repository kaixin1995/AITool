import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  clearTokens,
  getAccessTokenExpiresAt,
  getAuthSessionKey,
  isAccessTokenExpiringSoon,
  saveTokens,
  isApiResponse,
  isRequestCanceled,
  prepareRequestForTokenRefreshRetry,
  unwrapResponseData
} from './http'

afterEach(() => vi.unstubAllGlobals())

describe('HTTP 会话标识', () => {
  it('changes on login, token refresh and logout, even when tokens are reused', () => {
    const values = new Map<string, string>()
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => values.get(key) ?? null,
      setItem: (key: string, value: string) => values.set(key, value),
      removeItem: (key: string) => values.delete(key)
    })
    const tokens = { accessToken: 'access', refreshToken: 'refresh', accessTokenExpiresAt: '', refreshTokenExpiresAt: '' }
    const before = getAuthSessionKey()
    saveTokens(tokens)
    const login = getAuthSessionKey()
    expect(login).not.toBe(before)
    saveTokens(tokens)
    const refresh = getAuthSessionKey()
    expect(refresh).not.toBe(login)
    clearTokens()
    expect(getAuthSessionKey()).not.toBe(before)
    expect(getAuthSessionKey()).not.toBe(refresh)
    const afterLogout = getAuthSessionKey()
    values.set('aitool.accessToken', 'external')
    expect(getAuthSessionKey()).not.toBe(afterLogout)
  })
})

describe('HTTP 响应识别', () => {
  it('识别标准 ApiResponse 包装', () => {
    expect(isApiResponse({
      success: true,
      data: { id: '1' },
      message: null
    })).toBe(true)
    expect(isApiResponse({
      success: false,
      message: '操作失败',
      errorCode: 'failed'
    })).toBe(true)
  })

  it('识别主动取消的请求错误', () => {
    expect(isRequestCanceled({ code: 'ERR_CANCELED' })).toBe(true)
    expect(isRequestCanceled(new Error('网络失败'))).toBe(false)
  })

  it('刷新 access token 后重试时移除旧 Authorization', () => {
    const request = {
      headers: { Authorization: 'Bearer expired-access-token' }
    }

    prepareRequestForTokenRefreshRetry(request)

    expect(request.headers.Authorization).toBeUndefined()
  })

  it('不把带 success 字段的领域对象误判为 ApiResponse', () => {
    const resetCredits = {
      availableCount: 1,
      credits: [],
      success: true,
      error: null,
      rawJson: '{}'
    }

    expect(isApiResponse(resetCredits)).toBe(false)
    expect(unwrapResponseData(resetCredits)).toEqual(resetCredits)
  })
})

describe('Access Token 临期预刷新判断', () => {
  function stubStorage() {
    const values = new Map<string, string>()
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => values.get(key) ?? null,
      setItem: (key: string, value: string) => values.set(key, value),
      removeItem: (key: string) => values.delete(key)
    })
    return values
  }

  it('持久化并在退出时清理 accessTokenExpiresAt，临期 60s 内判定需预刷新', () => {
    stubStorage()
    const now = Date.parse('2026-12-30T08:00:00Z')
    saveTokens({
      accessToken: 'tok-fresh',
      refreshToken: 'ref-1',
      accessTokenExpiresAt: '2026-12-30T08:15:00Z',
      refreshTokenExpiresAt: '2027-01-06T08:00:00Z'
    })
    expect(getAccessTokenExpiresAt()).toBe('2026-12-30T08:15:00Z')
    expect(isAccessTokenExpiringSoon(now)).toBe(false)
    expect(isAccessTokenExpiringSoon(Date.parse('2026-12-30T08:14:30Z'))).toBe(true)

    clearTokens()
    expect(getAccessTokenExpiresAt()).toBe('')
    expect(isAccessTokenExpiringSoon(now)).toBe(false)
  })

  it('无缓存过期时间时自动回退解析 JWT exp 字段', () => {
    const values = stubStorage()
    const expSec = Math.floor(Date.parse('2026-12-30T08:00:30Z') / 1000)
    const header = btoa(JSON.stringify({ alg: 'HS256', typ: 'JWT' })).replace(/=+$/, '')
    const payload = btoa(JSON.stringify({ sub: 'admin', exp: expSec })).replace(/=+$/, '')
    values.set('aitool.accessToken', `${header}.${payload}.sig`)

    expect(isAccessTokenExpiringSoon(Date.parse('2026-12-30T07:50:00Z'))).toBe(false)
    expect(isAccessTokenExpiringSoon(Date.parse('2026-12-30T07:59:45Z'))).toBe(true)
  })
})
