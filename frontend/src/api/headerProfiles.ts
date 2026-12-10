import { httpGet, httpPost, httpPut, httpDelete } from './http'

export interface HeaderProfile {
  id: string
  key: string
  name: string
  description?: string | null
  headersJson?: string | null
  isBuiltIn: boolean
  isEnabled: boolean
  sortOrder: number
  createdAt: string
  updatedAt?: string | null
}

export interface HeaderProfilePayload {
  key: string
  name: string
  description?: string | null
  headersJson?: string | null
  isEnabled: boolean
  sortOrder: number
}

export interface PreviewHeadersRequest {
  emulationPreset?: string
  headersJson?: string | null
  modelName?: string | null
  projectId?: string | null
  isAntigravity?: boolean
}

export interface PreviewHeadersResponse {
  previewHeaders: Record<string, string>
  evaluatedCount: number
}

export async function getHeaderProfiles(): Promise<HeaderProfile[]> {
  return await httpGet<HeaderProfile[]>('/api/admin/developer/header-profiles')
}

// httpGet/httpPost 已解包 ApiResponse.data 外层，直接声明载荷类型即可；
// 再取 res.data 会拿到 undefined（双重解包）。
export async function getHeaderProfile(id: string): Promise<HeaderProfile> {
  return await httpGet<HeaderProfile>(`/api/admin/developer/header-profiles/${id}`)
}

export async function createHeaderProfile(payload: HeaderProfilePayload): Promise<{ id: string; key: string }> {
  return await httpPost<{ id: string; key: string }>('/api/admin/developer/header-profiles', payload)
}

export async function updateHeaderProfile(id: string, payload: HeaderProfilePayload): Promise<void> {
  await httpPut(`/api/admin/developer/header-profiles/${id}`, payload)
}

export async function deleteHeaderProfile(id: string): Promise<void> {
  await httpDelete(`/api/admin/developer/header-profiles/${id}`)
}

export async function previewHeaders(request: PreviewHeadersRequest): Promise<PreviewHeadersResponse> {
  return await httpPost<PreviewHeadersResponse>('/api/admin/developer/header-profiles/preview', request)
}

export interface AiLatestVersionResponse {
  success: boolean
  error?: string | null
  upToDate: boolean
  changed: boolean
  currentVersion: string
  latestVersion?: string | null
  note?: string | null
  /** 数据来源说明（如「数据来源：GitHub Releases: openai/codex」）；无公开源时为 null。 */
  sourceNote?: string | null
  currentHeadersJson?: string | null
  proposedHeadersJson?: string | null
  currentDesktopVersion?: string | null
  latestDesktopVersion?: string | null
  cliConflict?: boolean
  checkedAt?: string
  summary?: string | null
  sources?: Array<{
    key: string
    label: string
    url?: string
    version?: string | null
    error?: string | null
    httpStatus?: number
    durationMs?: number
  }>
  logId?: string
  durationMs?: number
}

export interface ReleaseSourceProbe {
  key: string
  label: string
  url: string
  status: 'ok' | 'failed' | 'cached' | 'empty' | string
  httpStatus?: number
  durationMs: number
  parsedInfo?: string
  error?: string
}

export interface AiCallAttemptTrace {
  attemptIndex: number
  candidateIndex: number
  candidateTotal: number
  targetSpec?: string
  siteId?: string
  siteName?: string
  modelName?: string
  protocolType?: string
  reasoningEffort?: string
  status: 'running' | 'success' | 'fail' | string
  httpStatus?: number
  firstTokenMs?: number
  durationMs: number
  inputTokens?: number
  cachedTokens?: number
  outputTokens?: number
  error?: string
  responsePreview?: string
}

export interface VersionCheckStep {
  stage: string
  label: string
  status: 'pending' | 'running' | 'succeeded' | 'failed' | 'skipped' | 'canceled' | string
  startedAt: string
  finishedAt?: string | null
  durationMs: number
  detail?: string
}

export type VersionCheckTaskStatus = 'running' | 'succeeded' | 'failed' | 'canceled'

export interface VersionCheckTaskSnapshot {
  taskId: string
  logId?: string
  profileId: string
  profileKey: string
  profileName: string
  status: VersionCheckTaskStatus
  percent: number
  stage: string
  stageLabel: string
  stageDetail?: string
  startedAt: string
  updatedAt: string
  finishedAt?: string | null
  elapsedMs: number
  feedDurationMs: number
  feedCached: boolean
  feedSources?: ReleaseSourceProbe[]
  aiDurationMs: number
  aiAttempts?: AiCallAttemptTrace[]
  steps?: VersionCheckStep[]
  result?: AiLatestVersionResponse | null
  error?: string
}

export interface VersionCheckLogEntry {
  id: string
  taskId?: string
  trigger: string
  profileId: string
  profileKey: string
  profileName: string
  status: VersionCheckTaskStatus | string
  startedAt: string
  finishedAt?: string | null
  durationMs: number
  currentVersion?: string
  latestVersion?: string
  changed: boolean
  upToDate: boolean
  summary?: string
  error?: string
  feedDurationMs: number
  feedCached: boolean
  feedSources?: ReleaseSourceProbe[]
  aiDurationMs: number
  aiAttempts?: AiCallAttemptTrace[]
  steps?: VersionCheckStep[]
}

export interface VersionCheckLogsResponse {
  items: VersionCheckLogEntry[]
  total: number
}

// AI 查询该方案客户端的最新版本（兼容旧同步端点，耗时较长，单独放宽超时）。
// httpPost 已解包 ApiResponse 外层，直接返回载荷（载荷自带 success 字段表示业务成败）。
export async function aiFetchLatestVersion(id: string): Promise<AiLatestVersionResponse> {
  return await httpPost<AiLatestVersionResponse>(
    `/api/admin/developer/header-profiles/${id}/ai-latest-version`,
    {},
    { timeout: 120000 }
  )
}

export async function startAiLatestVersionTask(id: string): Promise<VersionCheckTaskSnapshot> {
  return await httpPost<VersionCheckTaskSnapshot>(
    `/api/admin/developer/header-profiles/${id}/ai-latest-version/start`,
    {}
  )
}

export async function getAiLatestVersionTask(taskId: string): Promise<VersionCheckTaskSnapshot> {
  return await httpGet<VersionCheckTaskSnapshot>(
    `/api/admin/developer/header-profiles/ai-latest-version/tasks/${taskId}`
  )
}

export async function cancelAiLatestVersionTask(taskId: string): Promise<VersionCheckTaskSnapshot> {
  return await httpPost<VersionCheckTaskSnapshot>(
    `/api/admin/developer/header-profiles/ai-latest-version/tasks/${taskId}/cancel`,
    {}
  )
}

export async function getAiLatestVersionLogs(params?: {
  profileId?: string
  status?: string
  limit?: number
}): Promise<VersionCheckLogsResponse> {
  const query = new URLSearchParams()
  if (params?.profileId) query.set('profileId', params.profileId)
  if (params?.status) query.set('status', params.status)
  if (params?.limit) query.set('limit', String(params.limit))
  const qs = query.toString()
  return await httpGet<VersionCheckLogsResponse>(
    `/api/admin/developer/header-profiles/ai-latest-version/logs${qs ? `?${qs}` : ''}`
  )
}

export async function clearAiLatestVersionLogs(): Promise<void> {
  await httpDelete('/api/admin/developer/header-profiles/ai-latest-version/logs')
}
