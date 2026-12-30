import { httpGet, httpPost } from '@/api/http'
import { getRouteEntries, getRouteModels } from '@/api/routes'

export interface DeveloperGatewaySettings {
  revision: string
  searchEndpoint: string
  searchApiKey: string
  visionBridgeEnabled: boolean
  visionRoute: string
  visionTargetRoutes: string[]
  visionPrompt: string
  toolAllowedKeyIds: string[]
  mcpServers?: unknown[]
  [key: string]: unknown
}

export interface RouteOption {
  label: string
  value: string
}

function normalizeGatewaySettings(raw: DeveloperGatewaySettings): DeveloperGatewaySettings {
  return {
    ...raw,
    visionBridgeEnabled: Boolean(raw.visionBridgeEnabled),
    visionRoute: raw.visionRoute ?? '',
    visionTargetRoutes: Array.isArray(raw.visionTargetRoutes) ? raw.visionTargetRoutes : [],
    visionPrompt: raw.visionPrompt ?? ''
  }
}

export async function loadDeveloperGatewaySettings() {
  const [settings, status, entries, models] = await Promise.all([
    httpGet<DeveloperGatewaySettings>('/api/admin/gateway-enhancements', { skipErrorNotify: true }),
    httpGet<{ configurationError: string | null }>('/api/admin/gateway-enhancements/status', { skipErrorNotify: true }),
    getRouteEntries().catch(() => []),
    getRouteModels().catch(() => [])
  ])
  if (status.configurationError) throw new Error(status.configurationError)

  const seen = new Set<string>()
  const routeOptions: RouteOption[] = []
  const pushOption = (name: string, display?: string | null) => {
    const trimmed = name.trim()
    if (!trimmed) return
    const key = trimmed.toLowerCase()
    if (seen.has(key)) return
    seen.add(key)
    const label = display && display.trim() && display.trim() !== trimmed
      ? `${trimmed} (${display.trim()})`
      : trimmed
    routeOptions.push({ label, value: trimmed })
  }
  for (const e of entries) {
    if (!e.isDisabled) pushOption(e.entryName, e.displayName)
  }
  for (const m of models) {
    if (m.hasRouteRules) pushOption(m.modelName, m.displayName)
  }
  for (const e of entries) {
    pushOption(e.entryName, e.displayName)
  }
  routeOptions.sort((a, b) => a.value.localeCompare(b.value))

  return {
    settings: normalizeGatewaySettings(settings),
    routeOptions
  }
}

/** Merge only this tab's fields into the latest snapshot; never overwrite a concurrent edit of the same fields. */
export async function saveDeveloperGatewayFields(
  original: DeveloperGatewaySettings,
  fields: Partial<DeveloperGatewaySettings>
): Promise<DeveloperGatewaySettings> {
  const [latestRaw, status] = await Promise.all([
    httpGet<DeveloperGatewaySettings>('/api/admin/gateway-enhancements', { skipErrorNotify: true }),
    httpGet<{ configurationError: string | null }>('/api/admin/gateway-enhancements/status', { skipErrorNotify: true })
  ])
  if (status.configurationError) throw new Error(status.configurationError)
  const latest = normalizeGatewaySettings(latestRaw)
  const normalizedOriginal = normalizeGatewaySettings(original)
  const changesSecret = 'searchApiKey' in fields && fields.searchApiKey !== normalizedOriginal.searchApiKey
  if (changesSecret && latest.revision !== normalizedOriginal.revision) {
    throw new Error('配置已被其他页面修改，无法确认密钥是否变化。请重新加载后再修改密钥；当前输入已保留。')
  }
  for (const name of Object.keys(fields)) {
    if (JSON.stringify(latest[name]) !== JSON.stringify(normalizedOriginal[name])) {
      throw new Error('这部分配置已被其他页面修改。请重新加载后再保存；当前输入已保留。')
    }
  }
  const merged = { ...latest, ...fields }
  const result = await httpPost<{ configuration: DeveloperGatewaySettings }>('/api/admin/gateway-enhancements', merged, { skipErrorNotify: true })
  return normalizeGatewaySettings(result.configuration)
}

export function gatewayError(error: unknown): string {
  return error instanceof Error ? error.message : '操作失败，请稍后重试'
}
