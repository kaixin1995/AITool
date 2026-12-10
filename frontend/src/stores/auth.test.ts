import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import * as authApi from '@/api/auth'
import { useAuthStore } from './auth'
import type { AuthStatus, TokenPair } from '@/types/api'

const sampleTokens: TokenPair = {
  accessToken: 'jwt-access-token',
  refreshToken: 'jwt-refresh-token',
  accessTokenExpiresAt: '2026-12-05T15:00:00+08:00',
  refreshTokenExpiresAt: '2026-12-12T15:00:00+08:00'
}

const initialUnsetupStatus: AuthStatus = {
  hasPassword: false,
  isAuthenticated: false,
  captchaRequired: false,
  version: '2.0.3',
  features: {
    oauthEnabled: false,
    developerEnabled: false
  }
}

const setupCompleteStatus: AuthStatus = {
  hasPassword: true,
  isAuthenticated: true,
  captchaRequired: false,
  version: '2.0.3',
  features: {
    oauthEnabled: true,
    developerEnabled: false
  }
}

beforeEach(() => {
  const storage = new Map<string, string>()
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => storage.get(key) ?? null,
    setItem: (key: string, value: string) => storage.set(key, value),
    removeItem: (key: string) => storage.delete(key)
  })
  setActivePinia(createPinia())
})

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('useAuthStore 首次设密与登录状态同步', () => {
  it('首次 setup 成功后立即同步 hasPassword=true 并刷新服务端状态，避免路由守卫拦截回 /login', async () => {
    const getStatusSpy = vi.spyOn(authApi, 'getAuthStatus')
      .mockResolvedValueOnce(initialUnsetupStatus)
      .mockResolvedValueOnce(setupCompleteStatus)
    vi.spyOn(authApi, 'setup').mockResolvedValueOnce(sampleTokens)

    const auth = useAuthStore()
    await auth.fetchStatus()
    expect(auth.status?.hasPassword).toBe(false)

    await auth.setup('secret123', 'secret123')

    expect(auth.isAuthenticated()).toBe(true)
    expect(auth.status?.hasPassword).toBe(true)
    expect(auth.status?.isAuthenticated).toBe(true)
    expect(auth.status?.features.oauthEnabled).toBe(true)
    expect(getStatusSpy).toHaveBeenCalledTimes(2)
  })

  it('setup 后即使二次拉取状态偶发失败，本地乐观状态也已置 hasPassword=true 不阻断跳转', async () => {
    vi.spyOn(authApi, 'getAuthStatus')
      .mockResolvedValueOnce(initialUnsetupStatus)
      .mockRejectedValueOnce(new Error('network blip'))
    vi.spyOn(authApi, 'setup').mockResolvedValueOnce(sampleTokens)

    const auth = useAuthStore()
    await auth.fetchStatus()
    await auth.setup('secret123', 'secret123')

    expect(auth.isAuthenticated()).toBe(true)
    expect(auth.status?.hasPassword).toBe(true)
    expect(auth.status?.isAuthenticated).toBe(true)
  })

  it('login 成功后刷新认证态并清除 captchaRequired，logout 后重置认证态', async () => {
    vi.spyOn(authApi, 'getAuthStatus')
      .mockResolvedValueOnce({ ...initialUnsetupStatus, hasPassword: true, captchaRequired: true })
      .mockResolvedValueOnce(setupCompleteStatus)
    vi.spyOn(authApi, 'login').mockResolvedValueOnce(sampleTokens)
    vi.spyOn(authApi, 'logout').mockResolvedValueOnce(undefined)

    const auth = useAuthStore()
    await auth.fetchStatus()
    await auth.login('secret123', 'cap-id', 'ABCD')

    expect(auth.isAuthenticated()).toBe(true)
    expect(auth.status?.isAuthenticated).toBe(true)
    expect(auth.status?.captchaRequired).toBe(false)

    await auth.logout()
    expect(auth.isAuthenticated()).toBe(false)
    expect(auth.status?.isAuthenticated).toBe(false)
  })
})
