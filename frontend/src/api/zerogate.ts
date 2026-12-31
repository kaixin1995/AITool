import { httpGet, httpPost, httpPut } from './http'

export interface ZeroGateActionDef {
  key: string
  title: string
  description: string
  riskLevel: 'normal' | 'high' | 'critical' | string
  defaultEnabled: boolean
}

export interface ZeroGateSettings {
  issuerUrl: string
  clientId: string
  hasClientSecret: boolean
  oidcEnabled: boolean
  oidcAutoRedirect: boolean
  allowLocalLogin: boolean
  oidcScopes: string
  allowedGroups: string[]
  redirectUri: string
  approvalEnabled: boolean
  approvalChannel: string
  approvalTtlSeconds: number
  approvalActions: Record<string, boolean>
}

export interface ZeroGateUpdatePayload {
  issuerUrl: string
  clientId: string
  clientSecret?: string
  clearClientSecret?: boolean
  oidcEnabled: boolean
  oidcAutoRedirect: boolean
  allowLocalLogin: boolean
  oidcScopes: string
  allowedGroups: string[]
  redirectUri: string
  approvalEnabled: boolean
  approvalChannel: string
  approvalTtlSeconds: number
  approvalActions: Record<string, boolean>
}

export interface ZeroGateOfflineTrustStatus {
  enabled: boolean
  ready: boolean
  deviceCount: number
  ttlDays: number
  issuedAt?: string
  expiresAt?: string
  lastSyncedAt?: string
  lastSyncError?: string
  pendingAuditCount: number
}

export interface ZeroGateStatus {
  settings: ZeroGateSettings
  oidcActive: boolean
  approvalActive: boolean
  effectiveLocalLogin: boolean
  suggestedRedirectUri: string
  actionCatalog: ZeroGateActionDef[]
  offlineTrust?: ZeroGateOfflineTrustStatus
}

export interface ZeroGateConnectionTestResult {
  reachable: boolean
  issuer: string
  authorizationEndpoint?: string
  tokenEndpoint?: string
  jwksKeyCount: number
  credentialsChecked: boolean
  credentialsValid: boolean
  scopesSupported?: string[]
  message: string
}

export interface ZeroGateApprovalRequiredData {
  actionKey: string
  actionTitle: string
  riskLevel: 'normal' | 'high' | 'critical' | string
  method: string
  path: string
  targetResource: string
}

export interface ZeroGateApprovalTicket {
  ticketId: string
  status: string
  channelsSent: string[]
  approvePageUrl: string
  challengeCode?: string
  requireBiometric: boolean
  expiresAt?: string
  expiresIn: number
  approvalJwt?: string
  autoApproved?: boolean
  elevationCached?: boolean
  elevationExpiresAt?: string
  elevationParentTicketId?: string
}

export interface ZeroGateOfflineChallenge {
  cid: string
  pollToken: string
  qrPayload: string
  act: string
  title: string
  host: string
  callbackUrl?: string
  expiresAt: string
  expiresIn: number
}

export interface ZeroGateOfflinePollResult {
  cid: string
  act: string
  status: 'pending' | 'verified' | 'expired' | string
  remainingSeconds: number
  deviceId?: string
  deviceName?: string
  actor?: string
  approvalToken?: string
}

export interface ZeroGateOfflineSubmitResult {
  ok: boolean
  cid: string
  act: string
  status: string
  deviceId: string
  deviceName: string
  actor: string
  approvalToken?: string
}

export interface ZeroGateApprovalWaitResult {
  ticketId: string
  status: 'pending' | 'approved' | 'rejected' | 'expired' | 'cancelled' | 'canceled' | string
  decidedBy?: string
  decidedVia?: string
  channelsSent?: string[]
  challengeCode?: string
  requireBiometric: boolean
  remainingSeconds: number
  approvalJwt?: string
}

export async function getZeroGateStatus(): Promise<ZeroGateStatus> {
  return httpGet<ZeroGateStatus>('/api/admin/system/zerogate', { skipErrorNotify: true })
}

export async function updateZeroGateSettings(payload: ZeroGateUpdatePayload): Promise<ZeroGateStatus> {
  return httpPut<ZeroGateStatus>('/api/admin/system/zerogate', payload)
}

export async function testZeroGateConnection(payload: {
  issuerUrl: string
  clientId?: string
  clientSecret?: string
}): Promise<ZeroGateConnectionTestResult> {
  return httpPost<ZeroGateConnectionTestResult>('/api/admin/system/zerogate/test', payload, {
    skipErrorNotify: true
  })
}

export async function startZeroGateApproval(payload: {
  actionKey: string
  method: string
  path: string
  targetResource?: string
  detail?: string
}): Promise<ZeroGateApprovalTicket> {
  return httpPost<ZeroGateApprovalTicket>('/api/admin/system/zerogate/approvals', payload, {
    skipErrorNotify: true
  })
}

export async function waitZeroGateApproval(
  ticketId: string,
  timeoutSeconds = 25,
  signal?: AbortSignal
): Promise<ZeroGateApprovalWaitResult> {
  return httpGet<ZeroGateApprovalWaitResult>(
    `/api/admin/system/zerogate/approvals/${encodeURIComponent(ticketId)}/wait?timeout=${timeoutSeconds}`,
    {
      timeout: (timeoutSeconds + 15) * 1000,
      skipErrorNotify: true,
      signal
    }
  )
}

export async function cancelZeroGateApproval(ticketId: string): Promise<void> {
  await httpPost(
    `/api/admin/system/zerogate/approvals/${encodeURIComponent(ticketId)}/cancel`,
    {},
    { skipErrorNotify: true }
  )
}

export async function syncZeroGateOfflineTrust(): Promise<ZeroGateOfflineTrustStatus> {
  return httpPost<ZeroGateOfflineTrustStatus>('/api/admin/system/zerogate/offline-trust/sync', {}, {
    skipErrorNotify: true
  })
}

export async function startZeroGateOfflineApproval(payload: {
  actionKey: string
  method: string
  path: string
  targetResource?: string
  detail?: string
}): Promise<ZeroGateOfflineChallenge> {
  return httpPost<ZeroGateOfflineChallenge>('/api/admin/system/zerogate/approvals/offline', payload, {
    skipErrorNotify: true
  })
}

export async function pollZeroGateOfflineApproval(
  cid: string,
  pollToken: string,
  signal?: AbortSignal
): Promise<ZeroGateOfflinePollResult> {
  return httpPost<ZeroGateOfflinePollResult>(
    '/api/admin/system/zerogate/approvals/offline/poll',
    { cid, pollToken },
    { skipErrorNotify: true, signal }
  )
}

export async function submitZeroGateOfflineApproval(
  code: string,
  pollToken?: string
): Promise<ZeroGateOfflineSubmitResult> {
  return httpPost<ZeroGateOfflineSubmitResult>(
    '/api/admin/system/zerogate/approvals/offline/submit',
    { code, ...(pollToken ? { pollToken } : {}) },
    { skipErrorNotify: true }
  )
}
