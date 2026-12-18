import { httpGet, httpPost, httpDelete, httpPut } from './http'
import { withNetworkSelectionQuery, type AccountNetworkSelection } from './accountNetwork'

// 通用额度窗口（进度条数据），与后端 OAuth 账号额度提供程序返回结果对齐。
export interface OAuthQuotaWindow {
  id: string
  label: string
  usedPercent: number | null
  resetLabel: string | null
}

export interface CodexQuotaModelUsage {
  model: string
  requests: number
  totalTokens: number
  inputTokens?: number
  cachedTokens?: number
  outputTokens?: number
  estimatedCostUsd?: number | null
  unpricedCount?: number | null
  unknownCount?: number
}

export interface CodexQuotaPeriod {
  id: string
  windowId: string
  label: string
  startAt: string
  resetAt: string
  endAt: string | null
  firstObservedAt: string
  lastObservedAt: string
  aggregatedAt: string
  usedPercent: number | null
  boundaryUncertain: boolean
  isCurrent: boolean
  projectionBasis?: {
    observedAt: string
    requestCount: number
    totalTokens: number
    unknownCount: number
    estimatedCostUsd: number | null
    unpricedCount: number | null
  } | null
  previousPeriodId?: string | null
  historyNormalized?: boolean
  inputTokens: number
  cachedTokens: number
  outputTokens: number
  totalTokens: number
  requestCount: number
  successCount: number | null
  lastUsageAt: string | null
  unknownCount: number
  estimatedCostUsd: number | null
  unpricedCount: number | null
  models: CodexQuotaModelUsage[]
}

export function getCodexQuotaPeriods(id: string): Promise<CodexQuotaPeriod[]> {
  return httpGet(`/api/admin/oauth/accounts/${encodeURIComponent(id)}/quota-periods`, { skipErrorNotify: true })
}
export type CodexQuotaUsage = Pick<CodexQuotaPeriod, 'inputTokens' | 'cachedTokens' | 'outputTokens' | 'totalTokens' | 'requestCount' | 'successCount' | 'unknownCount' | 'estimatedCostUsd' | 'unpricedCount' | 'models'>
export function getCodexQuotaUsage(id: string, start: string, end: string): Promise<CodexQuotaUsage> {
  const query = new URLSearchParams({ start, end })
  return httpGet(`/api/admin/oauth/accounts/${encodeURIComponent(id)}/quota-usage?${query}`, { skipErrorNotify: true })
}

export interface OAuthAccount {
  id: string
  displayName: string
  email: string | null
  accountId: string | null
  planType: string | null
  isEnabled: boolean
  isQuotaCooling: boolean
  quotaCoolingUntil: string | null
  lastQuotaCheckedAt: string | null
  tokenExpiresAt: string | null
  createdAt: string | null
  // 额度明细（从最近一次额度查询解析）
  windows?: OAuthQuotaWindow[] | null
  fiveHourUsedPercent?: number | null
  weeklyUsedPercent?: number | null
  resetCreditsAvailableCount?: number | null
  autoDisableThreshold?: number | null
  selectedModels?: string[]
  disabledByUpstream?: boolean
  // Codex 周额度刷新时间自动固定（0=跟随全局，1=单独开启，2=单独关闭）
  weeklyAnchorMode?: number
  anchoredWeeklyResetAt?: string | null
  lastWeeklyAnchorAt?: string | null
  lastWeeklyAnchorError?: string | null
}
export interface OAuthInspectionStatus {
  isRunning: boolean
  nextScheduledAt: string | null
  lastFinishedAt: string | null
}

export interface OAuthInspectionAccountResult {
  providerKey?: string
  accountId: string
  displayName: string
  action: 'keep' | 'disable' | 'enable'
  reason: string
  fromCache: boolean
  windows?: OAuthQuotaWindow[] | null
  weeklyUsedPercent?: number | null
  fiveHourUsedPercent?: number | null
  checkedAt: string
}

export interface OAuthInspectionRunResult {
  isRunning: boolean
  forcedRefresh: boolean
  startedAt: string | null
  finishedAt: string | null
  accounts: OAuthInspectionAccountResult[]
  keepCount: number
  disableCount: number
  enableCount: number
  cacheCount: number
  realRefreshCount: number
  autoTriggered: boolean
}

export interface OAuthInspectionLog {
  at: string
  category: string
  message: string
}

export async function listOAuthAccounts(): Promise<OAuthAccount[]> {
  return httpGet<OAuthAccount[]>('/api/admin/oauth/accounts')
}
export async function toggleOAuthAccount(id: string): Promise<void> {
  await httpPost(`/api/admin/oauth/accounts/${id}/toggle`)
}
function assertQuotaRefreshSucceeded(res: unknown): void {
  if (res && typeof res === 'object' && 'success' in res && (res as { success?: unknown }).success === false) {
    const errObj = res as { error?: string | null; message?: string | null }
    throw new Error(errObj.error || errObj.message || '刷新额度失败')
  }
}

export async function refreshOAuthQuota(id: string): Promise<void> {
  const res = await httpPost<unknown>(`/api/admin/oauth/accounts/${id}/refresh-quota`)
  assertQuotaRefreshSucceeded(res)
}
export async function resetOAuthQuota(id: string): Promise<void> {
  await httpPost(`/api/admin/oauth/accounts/${id}/reset-quota`)
}
export async function updateOAuthAccount(
  id: string,
  displayName: string,
  refreshToken?: string,
  weeklyAnchorMode?: number
): Promise<OAuthAccount & { message?: string | null }> {
  const body: Record<string, unknown> = { displayName }
  if (refreshToken && refreshToken.trim()) body.refreshToken = refreshToken.trim()
  if (weeklyAnchorMode !== undefined) body.weeklyAnchorMode = weeklyAnchorMode
  return httpPut(`/api/admin/oauth/accounts/${id}`, body)
}
export const CODEX_WEEKLY_ANCHOR_TIMEOUT_MS = 120_000
export async function anchorCodexWeeklyQuota(id: string): Promise<OAuthAccount & { message?: string | null }> {
  return httpPost(
    `/api/admin/oauth/accounts/${encodeURIComponent(id)}/anchor-weekly`,
    undefined,
    { timeout: CODEX_WEEKLY_ANCHOR_TIMEOUT_MS, skipErrorNotify: true }
  )
}
export async function refreshOAuthToken(id: string): Promise<void> {
  await httpPost(`/api/admin/oauth/accounts/${id}/refresh-token`)
}
export async function deleteOAuthAccount(id: string): Promise<void> {
  await httpDelete(`/api/admin/oauth/accounts/${id}`)
}
export interface OAuthCredentialImportFailure {
  fileName: string | null
  error: string
}

export interface OAuthCredentialImportResult {
  successes: OAuthAccount[]
  failures: OAuthCredentialImportFailure[]
}

export async function importCredential(
  jsonText: string,
  networkSelection?: AccountNetworkSelection
): Promise<OAuthCredentialImportResult> {
  // 文本导入提供稳定文件名，保持旧页面的默认账号名称。
  const result = await httpPost<Partial<OAuthCredentialImportResult>>(
    withNetworkSelectionQuery('/api/admin/oauth/import-credential?name=imported.json', networkSelection),
    JSON.parse(jsonText)
  )
  return {
    successes: result.successes ?? [],
    failures: result.failures ?? []
  }
}

export async function importCredentialFiles(
  files: File[],
  networkSelection?: AccountNetworkSelection
): Promise<OAuthCredentialImportResult> {
  const form = new FormData()
  files.forEach(file => form.append('files', file))
  const result = await httpPost<Partial<OAuthCredentialImportResult>>(
    withNetworkSelectionQuery('/api/admin/oauth/import-credential', networkSelection),
    form,
    { headers: { 'Content-Type': 'multipart/form-data' } }
  )
  return {
    successes: result.successes ?? [],
    failures: result.failures ?? []
  }
}

export interface OAuthExportCredential {
  account_id?: string | null
  email?: string | null
  display_name?: string | null
  plan_type?: string | null
  access_token?: string
  refresh_token?: string
  id_token?: string
  token_expires_at?: string | null
  created_at?: string | null
  [key: string]: unknown
}

export interface OAuthExportResult {
  credentials: OAuthExportCredential[]
}

export async function exportCredentials(
  accountIds: string[]
): Promise<OAuthExportResult> {
  return httpPost<OAuthExportResult>(
    '/api/admin/oauth/accounts/export-credentials',
    { accountIds }
  )
}
export async function startOAuth(networkSelection?: AccountNetworkSelection, reauthorizeAccountId?: string): Promise<{ url: string; state: string }> {
  // 后端返回字段名为 url（不是 authorizeUrl）
  return httpPost<{ url: string; state: string }>('/api/admin/oauth/start-oauth', { ...(networkSelection ? { networkSelection } : {}), ...(reauthorizeAccountId ? { reauthorizeAccountId } : {}) })
}
export async function completeOAuth(callbackUrl: string, displayName?: string): Promise<void> {
  await httpPost('/api/admin/oauth/complete-oauth', { callbackUrl, displayName })
}
export async function runOAuthInspection(
  force = false
): Promise<OAuthInspectionRunResult> {
  return httpPost<OAuthInspectionRunResult>(
    `/api/admin/oauth/inspection/run?force=${force}`
  )
}
export async function getOAuthInspectionStatus(): Promise<OAuthInspectionStatus> {
  // 巡检是可选功能：未启用时后端返回 404，这里静默处理（不弹全局错误提示）。
  return httpGet<OAuthInspectionStatus>('/api/admin/oauth/inspection/status', { skipErrorNotify: true })
}
export async function getOAuthInspectionLastRun(): Promise<OAuthInspectionRunResult | null> {
  return httpGet<OAuthInspectionRunResult | null>(
    '/api/admin/oauth/inspection/last-run',
    { skipErrorNotify: true }
  )
}
export async function getOAuthInspectionLogs(): Promise<OAuthInspectionLog[]> {
  return httpGet<OAuthInspectionLog[]>(
    '/api/admin/oauth/inspection/logs',
    { skipErrorNotify: true }
  )
}
export interface OAuthRemoteModelItem {
  remoteModelName: string
  displayName: string
  existingMappingId: string | null
  isEnabled: boolean
  existingDisplayName: string | null
}

// 拉取账号提供程序的上游模型目录（供选择导入）。
// Codex 端点会顺带刷新远端分层目录，响应为 { catalogRefreshed, catalogChanged, catalogNote, models }；
// Google/Kimi 端点仍返回裸数组。统一解包为 { models, ... }。
export interface OAuthFetchModelsResult {
  models: OAuthRemoteModelItem[]
  catalogRefreshed?: boolean
  catalogChanged?: boolean
  catalogNote?: string | null
}
export async function fetchOAuthModels(id: string): Promise<OAuthFetchModelsResult> {
  const res = await httpGet<OAuthRemoteModelItem[] | OAuthFetchModelsResult>(`/api/admin/oauth/accounts/${id}/fetch-models`)
  if (Array.isArray(res)) {
    return { models: res }
  }
  return {
    models: res.models ?? [],
    catalogRefreshed: res.catalogRefreshed,
    catalogChanged: res.catalogChanged,
    catalogNote: res.catalogNote
  }
}

export interface OAuthModelSelection {
  remoteModelName: string
  displayName: string
  selected: boolean
}

export interface OAuthResetCredit {
  id: string
  status: string
  grantedAt: string | null
  expiresAt: string | null
}

export interface OAuthResetCreditsInfo {
  availableCount: number
  credits: OAuthResetCredit[]
  success: boolean
  error: string | null
  rawJson: string | null
}

export async function importSelectedOAuthModels(id: string, selections: OAuthModelSelection[]): Promise<void> {
  await httpPost(`/api/admin/oauth/accounts/${id}/import-selected-models`, { selections })
}

/** 批量应用模型选择的逐账号结果（同组账号）。 */
export interface BatchApplyResult {
  results: Array<{ accountId: string; displayName: string | null; ok: boolean; error: string | null; importedCount?: number | null; changed?: number }>
  succeeded: number
  failed: number
}

/** 兼容旧批量接口：仅同步源账号，其他账号因权限无法验证而跳过。 */
export async function batchApplyOAuthModels(sourceAccountId: string, selections: OAuthModelSelection[]): Promise<BatchApplyResult> {
  return httpPost<BatchApplyResult>('/api/admin/oauth/accounts/batch-apply-models', { sourceAccountId, selections })
}

// 重置额度信用（rate_limit_reset_credits）。
export async function getResetCredits(id: string): Promise<OAuthResetCreditsInfo> {
  return httpGet<OAuthResetCreditsInfo>(`/api/admin/oauth/accounts/${id}/reset-credits`)
}
export async function consumeResetCredit(id: string): Promise<void> {
  await httpPost(`/api/admin/oauth/accounts/${id}/consume-reset-credit`)
}

// —— Google 账号（Antigravity）——

export type GoogleAccountKind = 'Antigravity'

export interface GoogleAccountSummary {
  id: string
  displayName: string
  email: string | null
  accountKind: string
  projectId: string | null
  subscriptionTier: string | null
  creditAmount: number | null
  isEnabled: boolean
  isQuotaCooling: boolean
  quotaCoolingUntil: string | null
  windows?: OAuthQuotaWindow[] | null
  selectedModels: string[]
  disabledByUpstream: boolean
  lastQuotaCheckedAt: string | null
  tokenExpiresAt: string | null
  createdAt: string | null
}

export async function listGoogleAccounts(): Promise<GoogleAccountSummary[]> {
  return httpGet<GoogleAccountSummary[]>('/api/admin/google-accounts/accounts')
}
export async function startGoogleOAuth(
  kind: GoogleAccountKind,
  networkSelection?: AccountNetworkSelection
): Promise<{ url: string; state: string }> {
  return httpPost<{ url: string; state: string }>('/api/admin/google-accounts/start-oauth', { kind, ...(networkSelection ? { networkSelection } : {}) })
}
export async function completeGoogleOAuth(
  kind: GoogleAccountKind,
  callbackUrl: string,
  displayName?: string
): Promise<void> {
  await httpPost('/api/admin/google-accounts/complete-oauth', {
    kind,
    callbackUrl,
    displayName
  })
}
export async function importGoogleCredential(
  kind: GoogleAccountKind,
  jsonText: string,
  networkSelection?: AccountNetworkSelection
): Promise<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }> {
  const result = await httpPost<Partial<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }>>(
    withNetworkSelectionQuery(`/api/admin/google-accounts/import-credential?kind=${encodeURIComponent(kind)}&name=imported.json`, networkSelection),
    JSON.parse(jsonText)
  )
  return {
    successes: result.successes ?? [],
    failures: result.failures ?? []
  }
}
export async function refreshGoogleQuota(id: string): Promise<void> {
  const res = await httpPost<unknown>(`/api/admin/google-accounts/accounts/${id}/refresh-quota`)
  assertQuotaRefreshSucceeded(res)
}
export async function toggleGoogleAccount(id: string, enabled: boolean): Promise<void> {
  await httpPost(`/api/admin/google-accounts/accounts/${id}/toggle`, { enabled })
}
export async function deleteGoogleAccount(id: string): Promise<void> {
  await httpDelete(`/api/admin/google-accounts/accounts/${id}`)
}
export async function updateGoogleAccount(
  id: string,
  displayName: string,
  refreshToken?: string
): Promise<void> {
  const body: Record<string, string> = { displayName }
  if (refreshToken && refreshToken.trim()) body.refreshToken = refreshToken.trim()
  await httpPut(`/api/admin/google-accounts/accounts/${id}`, body)
}
export async function fetchGoogleModels(id: string): Promise<OAuthRemoteModelItem[]> {
  return httpGet<OAuthRemoteModelItem[]>(`/api/admin/google-accounts/accounts/${id}/fetch-models`)
}
export async function importSelectedGoogleModels(
  id: string,
  selections: OAuthModelSelection[]
): Promise<void> {
  await httpPost(`/api/admin/google-accounts/accounts/${id}/import-selected-models`, { models: selections })
}

/** Google（Antigravity）：仅同步源账号，其他账号因权限无法验证而跳过。 */
export async function batchApplyGoogleModels(sourceAccountId: string, selections: OAuthModelSelection[]): Promise<BatchApplyResult> {
  return httpPost<BatchApplyResult>('/api/admin/google-accounts/accounts/batch-apply-models', { sourceAccountId, models: selections })
}

// —— Kimi 账号 (Moonshot AI) ——

export interface KimiAccountSummary {
  id: string
  displayName: string
  email: string | null
  userId: string | null
  deviceId: string | null
  planType: string | null
  isEnabled: boolean
  isQuotaCooling: boolean
  quotaCoolingUntil: string | null
  lastQuotaCheckedAt: string | null
  // 额度窗口（从最近一次 /coding/v1/usages 查询解析：周额度 + 5 小时滚动窗口）
  windows?: OAuthQuotaWindow[] | null
  tokenExpiresAt: string | null
  createdAt: string | null
  linkedSiteId: string
}

export interface KimiDeviceCodeResponse {
  serverSessionId?: string
  deviceCode: string
  userCode: string
  verificationUri: string
  verificationUriComplete: string
  expiresIn: number
  interval: number
  deviceId: string
}

export interface KimiPollTokenResponse {
  status: 'pending' | 'slow_down' | 'success' | 'error'
  message?: string
  error?: string
  errorDescription?: string
  account?: KimiAccountSummary
}

export async function listKimiAccounts(): Promise<KimiAccountSummary[]> {
  return httpGet<KimiAccountSummary[]>('/api/admin/kimi-accounts/accounts')
}

export async function startKimiDeviceFlow(
  deviceId?: string,
  networkSelection?: AccountNetworkSelection
): Promise<KimiDeviceCodeResponse> {
  return httpPost<KimiDeviceCodeResponse>('/api/admin/kimi-accounts/start-device-flow', { deviceId, ...(networkSelection ? { networkSelection } : {}) })
}

export async function pollKimiToken(
  deviceCode: string,
  deviceId?: string,
  displayName?: string,
  serverSessionId?: string
): Promise<KimiPollTokenResponse> {
  return httpPost<KimiPollTokenResponse>('/api/admin/kimi-accounts/poll-token', {
    deviceCode,
    deviceId,
    displayName,
    ...(serverSessionId ? { serverSessionId } : {})
  })
}

export async function toggleKimiAccount(id: string, enabled: boolean): Promise<void> {
  await httpPost(`/api/admin/kimi-accounts/accounts/${id}/toggle`, { isEnabled: enabled })
}

export async function refreshKimiToken(id: string): Promise<void> {
  await httpPost(`/api/admin/kimi-accounts/accounts/${id}/refresh-token`)
}

export interface KimiQuotaWindows {
  checkedAt: string
  planType: string | null
  windows: OAuthQuotaWindow[]
}

export async function refreshKimiQuota(id: string): Promise<KimiQuotaWindows> {
  return httpPost<KimiQuotaWindows>(`/api/admin/kimi-accounts/accounts/${id}/refresh-quota`)
}

export async function updateKimiAccount(
  id: string,
  displayName: string,
  refreshToken?: string
): Promise<void> {
  const body: Record<string, string> = { displayName }
  if (refreshToken && refreshToken.trim()) body.refreshToken = refreshToken.trim()
  await httpPut(`/api/admin/kimi-accounts/accounts/${id}`, body)
}

export async function deleteKimiAccount(id: string): Promise<void> {
  await httpDelete(`/api/admin/kimi-accounts/accounts/${id}`)
}

export async function fetchKimiModels(id: string): Promise<OAuthRemoteModelItem[]> {
  return httpGet<OAuthRemoteModelItem[]>(`/api/admin/kimi-accounts/accounts/${id}/fetch-models`)
}

export async function importSelectedKimiModels(
  id: string,
  selections: OAuthModelSelection[]
): Promise<void> {
  await httpPost(`/api/admin/kimi-accounts/accounts/${id}/import-selected-models`, { models: selections })
}

/** Kimi：仅同步源账号，其他账号因权限无法验证而跳过。 */
export async function batchApplyKimiModels(sourceAccountId: string, selections: OAuthModelSelection[]): Promise<BatchApplyResult> {
  return httpPost<BatchApplyResult>('/api/admin/kimi-accounts/accounts/batch-apply-models', { sourceAccountId, models: selections })
}

export async function importKimiCredential(
  jsonText: string,
  networkSelection?: AccountNetworkSelection
): Promise<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }> {
  const result = await httpPost<Partial<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }>>(
    withNetworkSelectionQuery('/api/admin/kimi-accounts/import-credential?name=imported.json', networkSelection),
    JSON.parse(jsonText)
  )
  return {
    successes: result.successes ?? [],
    failures: result.failures ?? []
  }
}

export async function importKimiCredentialFiles(
  files: File[],
  networkSelection?: AccountNetworkSelection
): Promise<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }> {
  const form = new FormData()
  files.forEach(file => form.append('files', file))
  const result = await httpPost<Partial<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }>>(
    withNetworkSelectionQuery('/api/admin/kimi-accounts/import-credential', networkSelection),
    form,
    { headers: { 'Content-Type': 'multipart/form-data' } }
  )
  return {
    successes: result.successes ?? [],
    failures: result.failures ?? []
  }
}

export async function exportKimiCredentials(
  accountIds: string[]
): Promise<OAuthExportResult> {
  return httpGet<OAuthExportResult>(
    `/api/admin/kimi-accounts/export-credential?ids=${encodeURIComponent(accountIds.join(','))}`
  )
}


// —— xAI 账号 (Grok / SuperGrok) ——

export interface XaiAccountSummary {
  id: string
  displayName: string
  email: string | null
  userId: string | null
  planType: string | null
  isEnabled: boolean
  /** refresh_token 已被上游拒绝，需要重新设备码登录。 */
  requiresReauth: boolean
  isQuotaCooling: boolean
  quotaCoolingUntil: string | null
  lastQuotaCheckedAt: string | null
  // 额度窗口（从最近一次 grok.com 账单查询解析：单窗口 SuperGrok credits）
  windows?: OAuthQuotaWindow[] | null
  tokenExpiresAt: string | null
  createdAt: string | null
  linkedSiteId: string
}

export interface XaiDeviceCodeResponse {
  serverSessionId?: string
  deviceCode: string
  userCode: string
  verificationUri: string
  verificationUriComplete: string
  expiresIn: number
  interval: number
}

export interface XaiPollTokenResponse {
  status: 'pending' | 'slow_down' | 'success' | 'error'
  message?: string
  error?: string
  errorDescription?: string
  account?: XaiAccountSummary
}

export async function listXaiAccounts(): Promise<XaiAccountSummary[]> {
  return httpGet<XaiAccountSummary[]>('/api/admin/xai-accounts/accounts')
}

export async function startXaiDeviceFlow(networkSelection?: AccountNetworkSelection): Promise<XaiDeviceCodeResponse> {
  return httpPost<XaiDeviceCodeResponse>('/api/admin/xai-accounts/start-device-flow', { ...(networkSelection ? { networkSelection } : {}) })
}

export async function pollXaiToken(
  deviceCode: string,
  displayName?: string,
  serverSessionId?: string
): Promise<XaiPollTokenResponse> {
  return httpPost<XaiPollTokenResponse>('/api/admin/xai-accounts/poll-token', {
    deviceCode,
    displayName,
    ...(serverSessionId ? { serverSessionId } : {})
  })
}

export async function toggleXaiAccount(id: string, enabled: boolean): Promise<void> {
  await httpPost(`/api/admin/xai-accounts/accounts/${id}/toggle`, { isEnabled: enabled })
}

export async function refreshXaiToken(id: string): Promise<void> {
  await httpPost(`/api/admin/xai-accounts/accounts/${id}/refresh-token`)
}

export interface XaiQuotaWindows {
  checkedAt: string
  planType: string | null
  windows: OAuthQuotaWindow[]
}

export async function refreshXaiQuota(id: string): Promise<XaiQuotaWindows> {
  return httpPost<XaiQuotaWindows>(`/api/admin/xai-accounts/accounts/${id}/refresh-quota`)
}

export async function updateXaiAccount(
  id: string,
  displayName: string,
  refreshToken?: string
): Promise<void> {
  const body: Record<string, string> = { displayName }
  if (refreshToken && refreshToken.trim()) body.refreshToken = refreshToken.trim()
  await httpPut(`/api/admin/xai-accounts/accounts/${id}`, body)
}

export async function deleteXaiAccount(id: string): Promise<void> {
  await httpDelete(`/api/admin/xai-accounts/accounts/${id}`)
}

export async function fetchXaiModels(id: string): Promise<OAuthRemoteModelItem[]> {
  return httpGet<OAuthRemoteModelItem[]>(`/api/admin/xai-accounts/accounts/${id}/fetch-models`)
}

export async function importSelectedXaiModels(
  id: string,
  selections: OAuthModelSelection[]
): Promise<void> {
  await httpPost(`/api/admin/xai-accounts/accounts/${id}/import-selected-models`, { models: selections })
}

/** xAI（Grok）：仅同步源账号，其他账号因权限无法验证而跳过。 */
export async function batchApplyXaiModels(sourceAccountId: string, selections: OAuthModelSelection[]): Promise<BatchApplyResult> {
  return httpPost<BatchApplyResult>('/api/admin/xai-accounts/accounts/batch-apply-models', { sourceAccountId, models: selections })
}

export async function importXaiCredential(
  jsonText: string,
  networkSelection?: AccountNetworkSelection
): Promise<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }> {
  const result = await httpPost<Partial<{ successes: unknown[]; failures: { fileName: string | null; error: string }[] }>>(
    withNetworkSelectionQuery('/api/admin/xai-accounts/import-credential', networkSelection),
    jsonText,
    { headers: { 'Content-Type': 'application/json' } }
  )
  return {
    successes: result.successes ?? [],
    failures: result.failures ?? []
  }
}
