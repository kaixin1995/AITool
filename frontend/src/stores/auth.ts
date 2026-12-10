import { defineStore } from 'pinia'
import { ref } from 'vue'
import * as authApi from '@/api/auth'
import { clearTokens, getAccessToken, getRefreshToken, saveTokens } from '@/api/http'
import type { AuthStatus } from '@/types/api'

export const useAuthStore = defineStore('auth', () => {
  const accessToken = ref<string>(getAccessToken())
  const status = ref<AuthStatus | null>(null)
  const loading = ref(false)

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
      if (status.value) {
        status.value = {
          ...status.value,
          hasPassword: true,
          isAuthenticated: true,
          captchaRequired: false
        }
      }
      try {
        await fetchStatus()
      } catch {
        // 保留已更新的本地登录态，不阻断页面跳转。
      }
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
      // 立即更新 hasPassword，避免 router.beforeEach 读到旧的 false 后重定向回 /login。
      if (status.value) {
        status.value = {
          ...status.value,
          hasPassword: true,
          isAuthenticated: true,
          captchaRequired: false
        }
      }
      try {
        await fetchStatus()
      } catch {
        // 保留本地乐观状态，不阻断首次设密后的首页跳转。
      }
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
    if (status.value) {
      status.value = {
        ...status.value,
        isAuthenticated: false
      }
    }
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

  return { accessToken, status, loading, isAuthenticated, fetchStatus, login, setup, logout, changePassword }
})
