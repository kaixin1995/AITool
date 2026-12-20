import { httpGet, httpPost } from './http'

export interface AccessKeyItem {
  id: string
  keyName: string
  maskedValue: string
  isEnabled: boolean
  hasPlainKey?: boolean
  // 后端返回 List<string>，空列表=允许全部路由；为兼容旧数据也可能是 JSON 字符串。
  allowedRouteNames: string[] | string
}

export async function listAccessKeys(): Promise<AccessKeyItem[]> {
  return httpGet<AccessKeyItem[]>('/api/admin/access-keys')
}

// 按需获取单条密钥的完整明文（服务端静态加密存储，列表接口仅返回脱敏值）。
export async function getAccessKeyPlain(keyId: string): Promise<{ plainKey: string }> {
  return httpGet<{ plainKey: string }>(`/api/admin/access-keys/${keyId}/plain`)
}

// 旧版仅保留哈希的历史密钥可通过补录原密钥校验哈希后加密保存，后续即可按需查看或复制。
export async function bindAccessKeyPlain(keyId: string, plainKey: string): Promise<{ hasPlainKey: boolean }> {
  return httpPost<{ hasPlainKey: boolean }>(`/api/admin/access-keys/bind-plain/${keyId}`, { plainKey })
}

// 新建密钥（服务端静态加密保存明文，后续可随时按需查看或复制）。
export async function createAccessKey(keyName: string, allowedRouteNames?: string[]): Promise<{ plainKey: string }> {
  return httpPost<{ plainKey: string }>('/api/admin/access-keys/create', { keyName, allowedRouteNames })
}

export async function toggleAccessKey(keyId: string): Promise<void> {
  await httpPost(`/api/admin/access-keys/toggle/${keyId}`)
}

export async function deleteAccessKey(keyId: string): Promise<void> {
  await httpPost(`/api/admin/access-keys/delete/${keyId}`)
}

export async function updateAccessKeyRoutes(keyId: string, allowedRouteNames: string[]): Promise<void> {
  await httpPost(`/api/admin/access-keys/update-routes/${keyId}`, { allowedRouteNames })
}
