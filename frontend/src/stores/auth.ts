import { defineStore } from 'pinia'
import { ref } from 'vue'
import * as authApi from '@/api/auth'
import { clearTokens, getAccessToken, getRefreshToken, saveTokens, setTokenChangeListener } from '@/api/http'
import type { AuthStatus } from '@/types/api'

export const useAuthStore = defineStore('auth', () => {
  const accessToken = ref<string>(getAccessToken())
  const status = ref<AuthStatus | null>(null)
  const loading = ref(false)

  setTokenChangeListener((token) => {
    accessToken.value = token
  })

  const isAuthenticated = () => !!accessToken.value

  async function fetchStatus(): Promise<AuthStatus> {
    const s = await authApi.getAuthStatus()
    status.value = s
    return s
  }

  async function login(password: string, captchaId?: string, captchaCode?: string): Promise<void> {
    loading.value = true
    try {
      const tokens = await authApi.login(password, captchaId, captchaCode)
      saveTokens(tokens)
      accessToken.value = tokens.accessToken
    } finally {
      loading.value = false
    }
  }

  async function setup(password: string, confirmPassword: string): Promise<void> {
    loading.value = true
    try {
      const tokens = await authApi.setup(password, confirmPassword)
      saveTokens(tokens)
      accessToken.value = tokens.accessToken
    } finally {
      loading.value = false
    }
  }

  async function logout(): Promise<void> {
    const refreshToken = getRefreshToken()
    try {
      await authApi.logout(refreshToken)
    } catch {
      // 即使登出请求失败也清除本地 token。
    }
    clearTokens()
    accessToken.value = ''
  }

  async function changePassword(
    currentPassword: string,
    newPassword: string,
    confirmPassword: string
  ): Promise<void> {
    loading.value = true
    try {
      const tokens = await authApi.changePassword(currentPassword, newPassword, confirmPassword)
      saveTokens(tokens)
      accessToken.value = tokens.accessToken
    } finally {
      loading.value = false
    }
  }

  async function completeOidcLogin(code: string): Promise<void> {
    loading.value = true
    try {
      const tokens = await authApi.exchangeOidcCode(code)
      saveTokens(tokens)
      accessToken.value = tokens.accessToken
    } finally {
      loading.value = false
    }
  }

  async function completeOfflineLogin(code: string): Promise<void> {
    loading.value = true
    try {
      const tokens = await authApi.exchangeOfflineLoginCode(code)
      saveTokens(tokens)
      accessToken.value = tokens.accessToken
    } finally {
      loading.value = false
    }
  }

  return {
    accessToken,
    status,
    loading,
    isAuthenticated,
    fetchStatus,
    login,
    setup,
    logout,
    changePassword,
    completeOidcLogin,
    completeOfflineLogin
  }
})
