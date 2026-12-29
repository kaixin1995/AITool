import { httpDelete, httpGet, httpPost, httpPut } from './http'

export interface ClientSyncClient {
  id: string
  name: string
  keyPrefix: string
  scopes: string[]
  allowedCidrs: string[]
  isEnabled: boolean
  lastUsedAt: string | null
  lastUsedIp: string
  expiresAt: string | null
  createdAt: string
  updatedAt: string
}

export interface ClientSyncListResponse {
  items: ClientSyncClient[]
  allScopes: string[]
  defaultScopes: string[]
}

export interface IssuedClientSyncResponse {
  client: ClientSyncClient
  token: string
}

export interface ClientSyncAuditLog {
  id: string
  clientId: string | null
  clientName: string
  action: string
  provider: string
  accountId: string | null
  remoteIp: string
  success: boolean
  detail: string
  createdAt: string
}

export async function listClientSyncClients(): Promise<ClientSyncListResponse> {
  return httpGet<ClientSyncListResponse>('/api/admin/client-sync/clients')
}

export async function createClientSyncClient(payload: {
  name: string
  scopes: string[]
  allowedCidrs: string[]
  expiresAt?: string | null
}): Promise<IssuedClientSyncResponse> {
  return httpPost<IssuedClientSyncResponse>('/api/admin/client-sync/clients', payload)
}

export async function updateClientSyncClient(
  id: string,
  payload: {
    name: string
    scopes: string[]
    allowedCidrs: string[]
    isEnabled: boolean
    expiresAt?: string | null
  }
): Promise<ClientSyncClient> {
  return httpPut<ClientSyncClient>(`/api/admin/client-sync/clients/${encodeURIComponent(id)}`, payload)
}

export async function rotateClientSyncClient(id: string): Promise<IssuedClientSyncResponse> {
  return httpPost<IssuedClientSyncResponse>(`/api/admin/client-sync/clients/${encodeURIComponent(id)}/rotate`, {})
}

export async function deleteClientSyncClient(id: string): Promise<void> {
  await httpDelete(`/api/admin/client-sync/clients/${encodeURIComponent(id)}`)
}

export async function listClientSyncAudits(limit = 50): Promise<ClientSyncAuditLog[]> {
  return httpGet<ClientSyncAuditLog[]>(`/api/admin/client-sync/audits?limit=${limit}`)
}
