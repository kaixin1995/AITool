import { httpGet, httpPut, httpPost } from './http'

export interface SystemSettings {
  proxyRequestTimeoutSeconds: number
  proxyStreamIdleTimeoutSeconds: number
  proxyRetryCount: number
  rateLimitRetryCount: number
  detectionRequestTimeoutSeconds: number
  detectionRetryCount: number
  detectionConcurrency: number
  circuitBreakerFailureThreshold: number
  circuitBreakerRecoveryMinutes: number
  usageLogRetentionDays: number
  usageLogAutoCleanupEnabled: boolean
  developerFeaturesEnabled: boolean
  developerTraceEnabled: boolean
  developerFailureDumpEnabled: boolean
  developerSimulatorEnabled: boolean
  developerProtocolDiagnosticsEnabled: boolean
  developerSqlMigrationsEnabled: boolean
  developerProxyProfilesEnabled: boolean
  concurrencyMode: number
  concurrencyQueueTimeoutSeconds: number
  routeQuotaOrderingEnabled: boolean
  sessionAffinityEnabled: boolean
  tieredRouteCooldownEnabled: boolean
  strictClientErrorFallbackEnabled: boolean
  streamHeadBufferEnabled: boolean
  oauthFeaturesEnabled: boolean
  oauthInspectionEnabled: boolean
  oauthInspectionIntervalSeconds: number
  oauthQuotaMaxCacheHours: number
  oauthAutoDisableThresholdPercent: number
  oauthInspectionCacheEnabled: boolean
  codexWeeklyAnchorEnabled: boolean
  responsesUnknownItemPolicy: string
  defaultAiTargetMappingId: string | null
  defaultAiReasoningEffort?: string | null
  lastUsageLogPrunedAt: string | null
  lastUsageLogPrunedCount: number
}

export type AiAssistantTargetKind = 'pool' | 'single'

export interface AiAssistantTargetOption {
  value: string
  kind: AiAssistantTargetKind
  groupId: string
  groupName: string
  modelName: string
  label: string
  memberCount: number
}

export async function getSystemSettings(): Promise<SystemSettings> {
  return httpGet<SystemSettings>('/api/admin/system/settings')
}

export async function getAiAssistantTargets(): Promise<AiAssistantTargetOption[]> {
  return httpGet<AiAssistantTargetOption[]>('/api/admin/system/ai-targets')
}

export async function updateSystemSettings(payload: Partial<SystemSettings>): Promise<void> {
  await httpPut('/api/admin/system/settings', payload)
}

export interface ClearUsageLogsPayload {
  source?: string
  startTime?: string
  endTime?: string
}

export async function clearUsageLogs(clearAll: boolean, payload: ClearUsageLogsPayload = {}): Promise<{ deletedCount: number }> {
  return httpPost<{ deletedCount: number }>(`/api/admin/system/clear-usage-logs?clearAll=${clearAll}`, payload)
}
