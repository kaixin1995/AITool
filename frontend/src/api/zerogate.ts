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

export interface ZeroGateStatus {
  settings: ZeroGateSettings
  oidcActive: boolean
  approvalActive: boolean
  effectiveLocalLogin: boolean
  suggestedRedirectUri: string
  actionCatalog: ZeroGateActionDef[]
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
