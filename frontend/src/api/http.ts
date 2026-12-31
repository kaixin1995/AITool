import axios, { type AxiosInstance, type AxiosRequestConfig, type AxiosResponse } from 'axios'
import type { ApiResponse, TokenPair } from '@/types/api'

const ACCESS_TOKEN_KEY = 'aitool.accessToken'
const REFRESH_TOKEN_KEY = 'aitool.refreshToken'
const ACCESS_TOKEN_EXPIRES_AT_KEY = 'aitool.accessTokenExpiresAt'
const ACCESS_TOKEN_REFRESH_LEAD_MS = 60_000
let authSessionVersion = 0
let tokenChangeListener: ((accessToken: string) => void) | null = null

export function setTokenChangeListener(fn: typeof tokenChangeListener): void {
  tokenChangeListener = fn
}

// 同一页面内的登录、登出及跨标签页令牌变化都使会话相关缓存失效。
if (typeof window !== 'undefined') {
  window.addEventListener('storage', event => {
    if (
      event.key === ACCESS_TOKEN_KEY
      || event.key === REFRESH_TOKEN_KEY
      || event.key === ACCESS_TOKEN_EXPIRES_AT_KEY
      || event.key === null
    ) {
      authSessionVersion++
      tokenChangeListener?.(getAccessToken())
    }
  })
}

export function getAuthSessionKey(): string {
  // 同时读取当前令牌，覆盖 storage 事件尚未送达或令牌被其他代码更改的情况。
  return JSON.stringify([authSessionVersion, getAccessToken(), getRefreshToken()])
}

// token 读写（localStorage，刷新页面后仍保留）
export function getAccessToken(): string {
  return localStorage.getItem(ACCESS_TOKEN_KEY) ?? ''
}
export function getRefreshToken(): string {
  return localStorage.getItem(REFRESH_TOKEN_KEY) ?? ''
}
export function getAccessTokenExpiresAt(): string {
  return localStorage.getItem(ACCESS_TOKEN_EXPIRES_AT_KEY) ?? ''
}
export function saveTokens(tokens: TokenPair): void {
  authSessionVersion++
  localStorage.setItem(ACCESS_TOKEN_KEY, tokens.accessToken)
  localStorage.setItem(REFRESH_TOKEN_KEY, tokens.refreshToken)
  if (tokens.accessTokenExpiresAt) {
    localStorage.setItem(ACCESS_TOKEN_EXPIRES_AT_KEY, tokens.accessTokenExpiresAt)
  } else {
    localStorage.removeItem(ACCESS_TOKEN_EXPIRES_AT_KEY)
  }
  tokenChangeListener?.(tokens.accessToken)
}
export function clearTokens(): void {
  authSessionVersion++
  localStorage.removeItem(ACCESS_TOKEN_KEY)
  localStorage.removeItem(REFRESH_TOKEN_KEY)
  localStorage.removeItem(ACCESS_TOKEN_EXPIRES_AT_KEY)
  tokenChangeListener?.('')
}

function decodeJwtExpMs(token: string): number | null {
  const parts = token.split('.')
  if (parts.length !== 3 || !parts[1]) return null
  try {
    const base64 = parts[1].replace(/-/g, '+').replace(/_/g, '/')
    const padded = base64 + '='.repeat((4 - (base64.length % 4)) % 4)
    const raw = typeof atob === 'function' ? atob(padded) : ''
    if (!raw) return null
    const payload = JSON.parse(raw) as { exp?: unknown }
    if (typeof payload.exp === 'number' && Number.isFinite(payload.exp)) {
      return payload.exp * 1000
    }
  } catch {
    // 非标准 JWT 或解码失败时忽略
  }
  return null
}

// 判断当前 access token 是否已过期或距离过期不足 leadMs（默认 60s），用于发业务请求前静默预刷新，
// 避免首屏先撞一次 401 再重试的额外跨境往返与控制台红字。
export function isAccessTokenExpiringSoon(
  nowMs = Date.now(),
  leadMs = ACCESS_TOKEN_REFRESH_LEAD_MS
): boolean {
  const token = getAccessToken()
  if (!token) return false
  const stored = getAccessTokenExpiresAt()
  let expiresMs = stored ? Date.parse(stored) : Number.NaN
  if (!Number.isFinite(expiresMs)) {
    const jwtExp = decodeJwtExpMs(token)
    if (jwtExp === null) return false
    expiresMs = jwtExp
  }
  return expiresMs - nowMs <= leadMs
}

function shouldSkipProactiveRefresh(url?: string): boolean {
  if (!url) return false
  const path = url.split('?')[0]
  return path === '/api/auth/login'
    || path === '/api/auth/refresh'
    || path === '/api/auth/logout'
    || path === '/api/auth/setup'
    || path === '/api/auth/status'
    || path === '/api/auth/captcha'
    || path.startsWith('/api/auth/oidc/')
    || path.startsWith('/api/auth/offline/')
}

// 全局消息回调（由 App.vue 注入，避免这里直接依赖 naive-ui 的 useMessage）。
// 注入失败时降级到 console.warn。
let messageHandler: ((type: 'success' | 'error' | 'warning', content: string) => void) | null = null
export function setMessageHandler(fn: typeof messageHandler): void {
  messageHandler = fn
}
export function notify(type: 'success' | 'error' | 'warning', content: string): void {
  if (messageHandler) {
    messageHandler(type, content)
  } else {
    console.warn(`[${type}] ${content}`)
  }
}

export interface ZeroGateApprovalPrompt {
  actionKey: string
  actionTitle: string
  riskLevel: string
  method: string
  path: string
  targetResource: string
}

// 全局 ZeroGate 高危审批处理器（由 ZeroGateApprovalModal.vue 注入）。
let approvalHandler: ((prompt: ZeroGateApprovalPrompt) => Promise<string>) | null = null
export function setApprovalHandler(fn: typeof approvalHandler): void {
  approvalHandler = fn
}

export function attachApprovalTokenHeader(config: AxiosRequestConfig, approvalJwt: string): AxiosRequestConfig {
  const headers = (config.headers ?? {}) as {
    set?: (name: string, value: string) => void
    [key: string]: unknown
  }
  if (typeof headers.set === 'function') {
    headers.set('X-ZeroGate-Approval-Token', approvalJwt)
  } else {
    headers['X-ZeroGate-Approval-Token'] = approvalJwt
    config.headers = headers as AxiosRequestConfig['headers']
  }
  return config
}

const instance: AxiosInstance = axios.create({
  baseURL: '',
  timeout: 30000,
  headers: { 'Content-Type': 'application/json' }
})

// 请求拦截器：临期自动预刷新 + 自动注入 Authorization Bearer
instance.interceptors.request.use(async (config) => {
  if (
    !config.headers.Authorization
    && !shouldSkipProactiveRefresh(config.url)
    && getAccessToken()
    && getRefreshToken()
    && isAccessTokenExpiringSoon()
  ) {
    await refreshAccessToken()
  }
  const token = getAccessToken()
  if (token && !config.headers.Authorization) {
    config.headers.Authorization = `Bearer ${token}`
  }
  return config
})

// 刷新 token 的并发保护：同一时刻只允许一个刷新请求，其他请求排队等待结果。
let refreshPromise: Promise<boolean> | null = null
async function refreshAccessToken(): Promise<boolean> {
  if (refreshPromise) return refreshPromise
  const refreshToken = getRefreshToken()
  if (!refreshToken) return false

  refreshPromise = (async () => {
    try {
      // 注意：这里用裸 axios.post（不经过实例拦截器），因为拦截器在 401 时会递归触发刷新。
      // 后端返回 ApiResponse 包装：{ success: true, data: { accessToken, refreshToken, ... } }
      // token 在 resp.data.data 里，不是 resp.data 里。
      const resp = await axios.post<{ success: boolean; data?: { accessToken: string; refreshToken: string; accessTokenExpiresAt: string; refreshTokenExpiresAt: string } }>('/api/auth/refresh', { refreshToken })
      const tokenData = resp.data?.data
      if (resp.data?.success && tokenData?.accessToken) {
        saveTokens({
          accessToken: tokenData.accessToken,
          refreshToken: tokenData.refreshToken,
          accessTokenExpiresAt: tokenData.accessTokenExpiresAt,
          refreshTokenExpiresAt: tokenData.refreshTokenExpiresAt
        })
        return true
      }
      return false
    } catch {
      return false
    } finally {
      refreshPromise = null
    }
  })()

  return refreshPromise
}

const apiResponseKeys = new Set([
  'success',
  'data',
  'message',
  'errorCode'
])

// 仅识别统一包装允许的字段，避免把领域对象中的 success 误判为响应包装。
export function isRequestCanceled(error: unknown): boolean {
  return axios.isCancel(error)
    || (typeof error === 'object'
      && error !== null
      && 'code' in error
      && error.code === 'ERR_CANCELED')
}

export function isApiResponse(raw: unknown): raw is ApiResponse {
  if (
    raw === null
    || typeof raw !== 'object'
    || typeof (raw as ApiResponse).success !== 'boolean'
  ) {
    return false
  }

  return Object.keys(raw).every(key => apiResponseKeys.has(key))
}

// 刷新后重试时清除请求配置中的旧令牌，让请求拦截器重新注入刚换发的 access token。
export function prepareRequestForTokenRefreshRetry(config: AxiosRequestConfig): AxiosRequestConfig {
  const headers = config.headers as { Authorization?: string; delete?: (name: string) => boolean } | undefined
  if (!headers) return config

  if (typeof headers.delete === 'function') headers.delete('Authorization')
  else delete headers.Authorization
  return config
}

// 响应拦截器：统一解包 ApiResponse + 401 自动刷新重试 + 错误提示
instance.interceptors.response.use(
  // 成功响应（HTTP 2xx）
  async (response: AxiosResponse) => {
    // 非标准 ApiResponse（老 API 直接返回数据对象，或导出等纯数据端点）：原样返回。
    // 判据：response.data 没有 success 字段，或 success 字段不是 boolean。
    const data = response.data
    if (!isApiResponse(data)) {
      return response
    }

    // 标准 ApiResponse：业务失败时抛错（让调用方走 catch），成功时返回 data 字段。
    const apiResp = data as ApiResponse
    if (!apiResp.success) {
      const err = new ApiError(apiResp.message ?? '操作失败', apiResp.errorCode ?? '', response.status)
      notify('error', err.message)
      return Promise.reject(err)
    }

    // 成功：有 message 时弹成功提示（除非调用方关闭）。
    // 注意：这里把整个 response 返回，调用方通过 .then(r => r.data.data) 取业务数据。
    // 为了简化调用方代码，我们包装一层：见下方 request 辅助函数。
    return response
  },
  // 错误响应（HTTP 4xx/5xx）
  async (error) => {
    // 主动取消属于预期控制流，不转换为业务错误，也不弹全局错误提示。
    if (isRequestCanceled(error)) {
      return Promise.reject(error)
    }

    const originalRequest = error.config as (AxiosRequestConfig & { _retried?: boolean; _approvalRetried?: boolean }) | undefined
    const status = error.response?.status

    // 428 ZeroGate 高危审批拦截：自动弹出审批确认框，手机批准后携带一次性 approvalJwt 透明重试原请求。
    const respData = error.response?.data
    const respErrorCode =
      (respData && typeof respData === 'object' && (respData as ApiResponse).errorCode) ||
      respData?.error?.code ||
      ''
    if (
      status === 428
      && respErrorCode === 'zerogate_approval_required'
      && originalRequest
      && !originalRequest._approvalRetried
      && approvalHandler
    ) {
      const rawPrompt = (respData as ApiResponse<ZeroGateApprovalPrompt>)?.data
      if (rawPrompt && rawPrompt.actionKey && rawPrompt.method && rawPrompt.path) {
        originalRequest._approvalRetried = true
        try {
          const approvalJwt = await approvalHandler(rawPrompt)
          return instance(attachApprovalTokenHeader(originalRequest, approvalJwt))
        } catch (approvalErr) {
          if (approvalErr instanceof ApiError) {
            return Promise.reject(approvalErr)
          }
          const msg = approvalErr instanceof Error ? approvalErr.message : 'ZeroGate 审批未通过或已取消'
          return Promise.reject(new ApiError(msg, 'zerogate_approval_aborted', 428))
        }
      }
    }

    // 401 且未重试过：尝试刷新 token 后重试一次。
    if (status === 401 && originalRequest && !originalRequest._retried) {
      originalRequest._retried = true
      const ok = await refreshAccessToken()
      if (ok) {
        return instance(prepareRequestForTokenRefreshRetry(originalRequest))
      }
      // 刷新失败：清 token，跳登录。
      clearTokens()
      // 避免在登录页本身触发跳转死循环。
      if (!window.location.pathname.startsWith('/login')) {
        const returnUrl = encodeURIComponent(window.location.pathname + window.location.search)
        window.location.href = `/login?returnUrl=${returnUrl}`
      }
      return Promise.reject(new ApiError('登录已过期，请重新登录', 'unauthenticated', 401))
    }

    // 401 已重试或非 401：提取错误信息。
    const message =
      (respData && typeof respData === 'object' && (respData as ApiResponse).message) ||
      respData?.error?.message ||
      error.message ||
      '请求失败'
    const errorCode = respErrorCode
    const apiError = new ApiError(message, errorCode, status ?? 0)
    // 401 不重复弹提示（已在上方处理跳转）。
    // skipErrorNotify：调用方声明自行处理该错误（如可选功能未启用），不弹全局提示。
    if (status !== 401 && !originalRequest?.skipErrorNotify) {
      notify('error', message)
    }
    return Promise.reject(apiError)
  }
)

// 业务错误类型，调用方可按 errorCode 精确分支。
export class ApiError extends Error {
  errorCode: string
  status: number
  constructor(message: string, errorCode: string, status: number) {
    super(message)
    this.name = 'ApiError'
    this.errorCode = errorCode
    this.status = status
  }
}

// 扩展 axios 配置：skipErrorNotify=true 时，响应拦截器不弹全局错误提示，
// 供调用方自行处理「预期内」的错误（如可选功能未启用返回 404）。
declare module 'axios' {
  interface AxiosRequestConfig {
    skipErrorNotify?: boolean
  }
}

// —— 调用便捷函数 ——
// http.get<T>('/api/admin/sites') 返回 Promise<T>（已自动解包 ApiResponse.data）。
// 对于老 API（直接返回数组/对象，非 ApiResponse 包装），同样返回业务数据。
export async function httpGet<T = unknown>(url: string, config?: AxiosRequestConfig): Promise<T> {
  const resp = await instance.get(url, config)
  return unwrap<T>(resp.data)
}
export async function httpPost<T = unknown>(url: string, data?: unknown, config?: AxiosRequestConfig): Promise<T> {
  const resp = await instance.post(url, data, config)
  return unwrap<T>(resp.data)
}
export async function httpPut<T = unknown>(url: string, data?: unknown, config?: AxiosRequestConfig): Promise<T> {
  const resp = await instance.put(url, data, config)
  return unwrap<T>(resp.data)
}
export async function httpDelete<T = unknown>(url: string, config?: AxiosRequestConfig): Promise<T> {
  const resp = await instance.delete(url, config)
  return unwrap<T>(resp.data)
}

// 解包：如果是标准 ApiResponse 返回 .data，否则原样返回。
export function unwrapResponseData<T>(raw: unknown): T {
  if (isApiResponse(raw)) {
    return (raw as ApiResponse<T>).data as T
  }
  return raw as T
}

function unwrap<T>(raw: unknown): T {
  return unwrapResponseData<T>(raw)
}

export default instance
