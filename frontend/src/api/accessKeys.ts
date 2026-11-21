import { httpGet, httpPost } from './http'

export interface AccessKeyItem {
  id: string
  keyName: string
  maskedValue: string
  isEnabled: boolean
  // 后端返回 List<string>，空列表=允许全部路由；为兼容旧数据也可能是 JSON 字符串。
  allowedRouteNames: string[] | string
}

export async function listAccessKeys(): Promise<AccessKeyItem[]> {
  return httpGet<AccessKeyItem[]>('/api/admin/access-keys')
}

// 完整密钥仅在创建时返回一次；服务端不保存可取回明文。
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
