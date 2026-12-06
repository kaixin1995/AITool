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
  responsesUnknownItemPolicy: string
  defaultAiTargetMappingId: string | null
  lastUsageLogPrunedAt: string | null
  lastUsageLogPrunedCount: number
}

export async function getSystemSettings(): Promise<SystemSettings> {
  return httpGet<SystemSettings>('/api/admin/system/settings')
}

export async function updateSystemSettings(payload: SystemSettings): Promise<void> {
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

export type TlsMode = 'http' | 'https'

export interface TlsSettings {
  mode: TlsMode
  domains: string
  strictDomain: boolean
  certFile: string
  keyFile: string
}

export interface TlsCertInfo {
  loaded: boolean
  subject?: string
  issuer?: string
  dnsNames?: string[]
  notBefore?: string
  notAfter?: string
  daysRemaining: number
  loadedAt?: string
  lastError?: string
}

export interface TlsStatus {
  settings: TlsSettings
  httpsListening: boolean
  listenAddr?: string
  listenPort?: number
  activeScheme: TlsMode
  primaryDomain?: string
  entryUrl?: string
  cert: TlsCertInfo
}

export async function getTlsStatus(): Promise<TlsStatus> {
  return httpGet<TlsStatus>('/api/admin/system/tls')
}

export async function updateTlsSettings(payload: TlsSettings): Promise<TlsStatus> {
  return httpPut<TlsStatus>('/api/admin/system/tls', payload)
}

export async function reloadTlsCert(): Promise<TlsStatus> {
  return httpPost<TlsStatus>('/api/admin/system/tls/reload-cert', {})
}
