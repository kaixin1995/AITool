import { httpGet, httpPost, httpDelete } from './http'
import type { CompatibilityRuleForm } from '@/views/compatibilityState'

export interface DeveloperInit {
  totalCount: number
  failedCount: number
  pendingCount: number
  defaultBaseUrl: string
  models: Array<{ modelName: string; routeCount: number; canUseOpenAi: boolean; canUseAnthropic: boolean; supportsOpenAi?: boolean; supportsAnthropic?: boolean; supportsResponses?: boolean }>
  defaultOpenAiModel: string
  defaultAnthropicModel: string
  tabs?: {
    invocations: boolean
    diagnosticDumps: boolean
    simulator: boolean
    protocolDiagnostics: boolean
    sqlMigrations: boolean
  }
}
export interface DeveloperInvocationSummary {
  traceId: string
  createdAt: string
  source: string
  protocolType: string
  requestPath: string
  requestModel: string
  targetSiteName: string
  attemptedModel: string
  status: string
  stage?: string
  stageStartedAt?: string | null
  statusCode: number
  totalDurationMs: number
  attemptCount: number
  successAttemptCount?: number
  failedAttemptCount?: number
  pendingAttemptCount?: number
}
export interface DeveloperConcurrencyItem {
  siteId: string
  concurrencyKey: string
  modelName: string
  siteName: string
  activeCount: number
  maxConcurrency: number | null
  queueCount: number
  lastSeenAt: string
}

export type ConfigProposalScope =
  | 'system_settings'
  | 'site'
  | 'model'
  | 'model_mapping'
  | 'compatibility_rules'

export type ConfigProposalSeverity = 'critical' | 'recommended' | 'optional'

export interface AiConfigProposalItem {
  id: string
  targetScope: ConfigProposalScope
  targetId: string
  targetName: string
  fieldKey: string
  fieldLabel: string
  currentValue: unknown
  proposedValue: unknown
  severity: ConfigProposalSeverity
  currentDrawback: string
  pros: string[]
  cons: string[]
}

export interface TraceDiagSummaryItem {
  requestModel: string
  attemptedModel: string
  targetSiteName: string
  clientProtocol: string
  upstreamProtocolType: string
  forwardingMode: string
  status: string
  statusCode: number
  totalDurationMs: number
  attemptCount: number
  errorMessage: string
}

export interface ConfigSnapshotChange {
  targetScope: ConfigProposalScope
  targetId: string
  targetName: string
  fieldKey: string
  fieldLabel: string
  beforeValue: unknown
  afterValue: unknown
  beforeProfileId?: string | null
  createdProfileId?: string | null
}

export interface ConfigPatchSnapshot {
  snapshotId: string
  createdAt: string
  summary: string
  changes: ConfigSnapshotChange[]
  revertedAt?: string | null
}

export interface ApplyAiConfigProposalsPayload {
  sourceSummary?: string
  items: AiConfigProposalItem[]
}

export interface ApplyAiConfigProposalsResult {
  appliedCount: number
  snapshot: ConfigPatchSnapshot | null
}

export interface DeveloperAiDiagnosePayload {
  /** 诊断用 AI 模型；缺省时后端使用「设置 → AI 助手」配置的默认站点/模型。 */
  modelId?: string
  mappingId?: string
  enableReasoning?: boolean
  reasoningEffort?: string
  mode?: 'single' | 'batch'

  clientProtocol?: string
  requestPath?: string
  requestModel?: string
  attemptedModel?: string
  targetSiteId?: string
  targetSiteName?: string
  upstreamProtocolType?: string
  forwardingMode?: string
  statusCode?: number
  totalDurationMs?: number
  isStreaming?: boolean
  errorMessage?: string
  originalRequestBody?: string
  preparedRequestBody?: string

  dumpFileNames?: string[]
  includeRecentDumps?: boolean
  traceSummaries?: TraceDiagSummaryItem[]
}

export interface DeveloperAiDiagnoseResult {
  success: boolean
  error?: string | null
  content?: string
  reasoning?: string | null
  summary?: string
  rootCause?: string
  suggestedAction?: string
  configHealthScore?: number | null
  analyzedCount?: number
  rules?: CompatibilityRuleForm[]
  configProposals?: AiConfigProposalItem[]
}

export interface AutoDiagnoseRoundItem {
  roundNumber: number
  hypothesis: string
  adjustedRequestBody: string
  explanation: string
  statusCode: number
  success: boolean
  responseBody: string
  durationMs: number
  errorMessage: string
}

export interface AutoDiagnoseLoopPayload {
  /** 诊断用 AI 模型；缺省时后端使用「设置 → AI 助手」配置的默认站点/模型。 */
  diagnosticModelId?: string
  diagnosticMappingId?: string
  enableReasoning?: boolean
  reasoningEffort?: string

  targetSiteId?: string
  targetSiteName?: string
  targetBaseUrl?: string
  targetApiKey?: string
  targetEndpointPathMode?: string
  targetModelName: string
  sourceProtocol: string
  targetProtocol: string

  originalRequestBody: string
  initialPreparedRequestBody?: string
  initialErrorResponse?: string
  initialStatusCode?: number
  maxRounds?: number
}

export interface AutoDiagnoseLoopResult {
  success: boolean
  totalRounds: number
  rounds: AutoDiagnoseRoundItem[]
  rootCause: string
  summary: string
  suggestedAction: string
  workingPayload: string
  rules: CompatibilityRuleForm[]
  error?: string | null
}

export async function runAutoDiagnoseLoop(payload: AutoDiagnoseLoopPayload): Promise<AutoDiagnoseLoopResult> {
  return httpPost<AutoDiagnoseLoopResult>('/api/admin/developer/invocations/auto-diagnose-loop', payload)
}

export interface DiagnosticSamplingStatus {
  enabled: boolean
  remainingSeconds: number
  expiresAtUtc: string | null
  maxDurationMinutes: number
}

export interface DiagnosticDumpItem {
  fileName: string
  filePath: string
  category: 'failure' | 'sample'
  timestamp: string
  routeName: string
  siteName: string
  requestModel: string
  attemptedModel: string
  clientProtocol: string
  upstreamProtocol: string
  forwardingMode: string
  statusCode: number | null
  success: boolean
  totalDurationMs: number
  errorSummary: string
  fileSizeBytes: number
}

export interface DiagnosticConfig {
  maxBodyLengthMb: number
  maxRoundResponseMb: number
  retentionDays: number
  maxFailuresPerDay: number
}

export async function getDiagnosticConfig(): Promise<DiagnosticConfig> {
  return httpGet('/api/admin/developer/invocations/diagnostic-config')
}

export async function updateDiagnosticConfig(config: DiagnosticConfig): Promise<DiagnosticConfig> {
  return httpPost('/api/admin/developer/invocations/diagnostic-config', config)
}

export async function getDiagnosticSamplingStatus(): Promise<DiagnosticSamplingStatus> {
  return httpGet('/api/admin/developer/invocations/diagnostic-sampling')
}

export async function enableDiagnosticSampling(durationMinutes = 10): Promise<DiagnosticSamplingStatus> {
  return httpPost(`/api/admin/developer/invocations/diagnostic-sampling/enable?durationMinutes=${durationMinutes}`, {})
}

export async function disableDiagnosticSampling(): Promise<DiagnosticSamplingStatus> {
  return httpPost('/api/admin/developer/invocations/diagnostic-sampling/disable', {})
}

export async function getDiagnosticDumps(limit = 50): Promise<DiagnosticDumpItem[]> {
  return httpGet(`/api/admin/developer/invocations/diagnostic-dumps?limit=${limit}`)
}

export async function getDiagnosticDumpContent(fileName: string): Promise<any> {
  return httpGet(`/api/admin/developer/invocations/diagnostic-dumps/${fileName}`)
}

export async function clearDiagnosticDumps(retentionDays?: number): Promise<{ deletedCount: number }> {
  const url = typeof retentionDays === 'number'
    ? `/api/admin/developer/invocations/diagnostic-dumps?retentionDays=${retentionDays}`
    : '/api/admin/developer/invocations/diagnostic-dumps'
  return httpDelete(url)
}

export async function getDeveloperInit(): Promise<DeveloperInit> {
  return httpGet<DeveloperInit>('/api/admin/developer/invocations/init')
}
export async function getDeveloperList(page = 1, pageSize = 20): Promise<{ page: number; pageSize: number; totalPages: number; totalCount: number; failedCount: number; pendingCount: number; entries: DeveloperInvocationSummary[] }> {
  return httpGet(`/api/admin/developer/invocations/list?page=${page}&pageSize=${pageSize}`)
}
export async function getDeveloperDetail(traceId: string, summarize = false, signal?: AbortSignal): Promise<unknown> {
  return httpGet(`/api/admin/developer/invocations/${traceId}?summarize=${summarize}`, { signal })
}
export async function getDeveloperConcurrency(): Promise<{ refreshedAt: string; items: DeveloperConcurrencyItem[] }> {
  return httpGet('/api/admin/developer/invocations/concurrency')
}
export async function runAiDiagnose(payload: DeveloperAiDiagnosePayload): Promise<DeveloperAiDiagnoseResult> {
  return httpPost<DeveloperAiDiagnoseResult>('/api/admin/developer/invocations/ai-diagnose', payload)
}

export async function applyAiConfigProposals(payload: ApplyAiConfigProposalsPayload): Promise<ApplyAiConfigProposalsResult> {
  return httpPost<ApplyAiConfigProposalsResult>('/api/admin/developer/invocations/ai-config-proposals/apply', payload)
}

export async function listAiConfigSnapshots(): Promise<ConfigPatchSnapshot[]> {
  return httpGet<ConfigPatchSnapshot[]>('/api/admin/developer/invocations/ai-config-snapshots')
}

export async function revertAiConfigSnapshot(snapshotId: string): Promise<{ snapshot: ConfigPatchSnapshot }> {
  return httpPost<{ snapshot: ConfigPatchSnapshot }>(
    `/api/admin/developer/invocations/ai-config-snapshots/${encodeURIComponent(snapshotId)}/revert`,
    {}
  )
}
