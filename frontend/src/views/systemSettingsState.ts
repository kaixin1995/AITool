import type { SelectGroupOption, SelectOption } from 'naive-ui'
import type { AiAssistantTargetOption, SystemSettings } from '@/api/system'

export type SettingsTabKey = 'proxy' | 'ai-assistant' | 'detection-oauth' | 'features' | 'logs' | 'security'
export type SettingsSectionKey = 'proxy' | 'aiAssistant' | 'detection' | 'oauth' | 'developer' | 'logs'

const EMPTY_GUID_VALUE = '00000000-0000-0000-0000-000000000000'

export const SETTINGS_SECTION_FIELDS: Record<SettingsSectionKey, Array<keyof SystemSettings>> = {
  proxy: [
    'proxyRequestTimeoutSeconds',
    'proxyStreamIdleTimeoutSeconds',
    'proxyRetryCount',
    'rateLimitRetryCount',
    'circuitBreakerFailureThreshold',
    'circuitBreakerRecoveryMinutes',
    'concurrencyMode',
    'concurrencyQueueTimeoutSeconds',
    'responsesUnknownItemPolicy',
    'routeQuotaOrderingEnabled',
    'sessionAffinityEnabled',
    'tieredRouteCooldownEnabled',
    'strictClientErrorFallbackEnabled',
    'streamHeadBufferEnabled'
  ],
  aiAssistant: ['defaultAiTargetMappingId', 'defaultAiReasoningEffort'],
  detection: ['detectionRequestTimeoutSeconds', 'detectionRetryCount', 'detectionConcurrency'],
  oauth: [
    'oauthFeaturesEnabled',
    'oauthInspectionEnabled',
    'oauthInspectionCacheEnabled',
    'codexWeeklyAnchorEnabled',
    'oauthInspectionIntervalSeconds',
    'oauthQuotaMaxCacheHours',
    'oauthAutoDisableThresholdPercent'
  ],
  developer: [
    'developerFeaturesEnabled',
    'developerTraceEnabled',
    'developerFailureDumpEnabled',
    'developerSimulatorEnabled',
    'developerProtocolDiagnosticsEnabled',
    'developerSqlMigrationsEnabled',
    'developerProxyProfilesEnabled'
  ],
  logs: ['usageLogRetentionDays', 'usageLogAutoCleanupEnabled']
}

export function resolveSettingsTabFromHash(rawHash?: string | null, rawQueryTab?: string | null): SettingsTabKey {
  const target = (rawHash ?? '').replace(/^#/, '').trim().toLowerCase() || (rawQueryTab ?? '').trim().toLowerCase()
  switch (target) {
    case 'ai':
    case 'ai-assistant':
      return 'ai-assistant'
    case 'detection':
    case 'oauth':
    case 'detection-oauth':
      return 'detection-oauth'
    case 'features':
    case 'developer':
    case 'display':
      return 'features'
    case 'logs':
    case 'danger':
      return 'logs'
    case 'security':
    case 'password':
      return 'security'
    default:
      return 'proxy'
  }
}

/**
 * 仅提取指定设置区块的字段构造局部提交载荷，确保各页签独立保存、互不覆盖其他页签草稿。
 */
export function buildSettingsSectionPayload(
  section: SettingsSectionKey,
  form: SystemSettings
): Partial<SystemSettings> {
  const payload: Partial<SystemSettings> = {}
  const target = payload as Record<string, unknown>
  const source = form as unknown as Record<string, unknown>
  for (const field of SETTINGS_SECTION_FIELDS[section]) {
    if (field === 'defaultAiTargetMappingId') {
      target[field] = form.defaultAiTargetMappingId || EMPTY_GUID_VALUE
    } else if (field === 'defaultAiReasoningEffort') {
      target[field] = normalizeAiReasoningEffortForSave(form.defaultAiReasoningEffort)
    } else {
      target[field] = source[field]
    }
  }
  return payload
}

function normalizeFieldForDirtyCompare(field: keyof SystemSettings, value: unknown): unknown {
  if (field === 'defaultAiTargetMappingId') {
    const trimmed = typeof value === 'string' ? value.trim() : ''
    return !trimmed || trimmed === EMPTY_GUID_VALUE ? '' : trimmed.toLowerCase()
  }
  if (field === 'defaultAiReasoningEffort') {
    return normalizeAiReasoningEffortForSave(typeof value === 'string' ? value : '')
  }
  return value
}

/**
 * 判断指定区块相对于服务端快照是否存在未保存修改。
 */
export function isSettingsSectionDirty(
  section: SettingsSectionKey,
  form: SystemSettings,
  snapshot: SystemSettings | null
): boolean {
  if (!snapshot) return false
  const cur = form as unknown as Record<string, unknown>
  const base = snapshot as unknown as Record<string, unknown>
  for (const field of SETTINGS_SECTION_FIELDS[section]) {
    if (normalizeFieldForDirtyCompare(field, cur[field]) !== normalizeFieldForDirtyCompare(field, base[field])) {
      return true
    }
  }
  return false
}

const numericFieldLabels: Record<string, string> = {
  proxyRequestTimeoutSeconds: '代理超时时间',
  proxyStreamIdleTimeoutSeconds: '流式空闲超时',
  proxyRetryCount: '代理重试次数',
  rateLimitRetryCount: '429 重试次数',
  detectionRequestTimeoutSeconds: '检测超时时间',
  detectionRetryCount: '检测重试次数',
  detectionConcurrency: '检测并发数',
  circuitBreakerFailureThreshold: '熔断失败阈值',
  circuitBreakerRecoveryMinutes: '熔断恢复时间',
  usageLogRetentionDays: 'UsageLogs 保留天数',
  concurrencyMode: '并发打满策略',
  concurrencyQueueTimeoutSeconds: '排队等待超时',
  oauthInspectionIntervalSeconds: '账号巡检周期',
  oauthQuotaMaxCacheHours: '额度缓存最大小时数',
  oauthAutoDisableThresholdPercent: '自动禁用阈值'
}

export function validateSystemSettingsNumbers(settings: object): string | null {
  const values = settings as Record<string, unknown>
  for (const [key, label] of Object.entries(numericFieldLabels)) {
    if (!(key in values)) continue
    const value = values[key]
    if (typeof value !== 'number' || !Number.isFinite(value) || !Number.isInteger(value)) {
      return `${label}必须填写有效整数`
    }
  }
  return null
}

export type AiTargetFilterKind = 'all' | 'pool' | 'single'

export const AI_REASONING_EFFORT_OPTIONS: SelectOption[] = [
  { label: '跟随模型 / 上游默认（不指定）', value: '' },
  { label: 'none（关闭思考 · 最快）', value: 'none' },
  { label: 'minimal（极低）', value: 'minimal' },
  { label: 'low（低 · 响应快省 Token）', value: 'low' },
  { label: 'medium（中 · 均衡推荐）', value: 'medium' },
  { label: 'high（高 · 深度推理）', value: 'high' },
  { label: 'xhigh（超高）', value: 'xhigh' },
  { label: 'max（最大）', value: 'max' },
  { label: 'ultra（极限 · Codex 自动按 max）', value: 'ultra' }
]

export function normalizeAiReasoningEffortForSave(value: string | null | undefined): string {
  const trimmed = (value ?? '').trim().toLowerCase()
  return trimmed === 'default' ? '' : trimmed
}

const EMPTY_GUID = '00000000-0000-0000-0000-000000000000'

export function isNonEmptyAiTargetValue(value: string | null | undefined): boolean {
  const trimmed = (value ?? '').trim()
  return trimmed !== '' && trimmed !== EMPTY_GUID
}

export function formatAiTargetOptionLabel(target: AiAssistantTargetOption): string {
  if (target.kind === 'pool') {
    const countSuffix = target.memberCount > 0 ? `（${target.memberCount} 可用）` : ''
    return `[号池] ${target.groupName} / ${target.modelName}${countSuffix}`
  }
  return `[单号] ${target.groupName} / ${target.modelName}`
}

export function makeAiTargetGroupKey(kind: 'pool' | 'single', groupId: string, groupName: string): string {
  const stableId = (groupId || groupName).trim().toLowerCase()
  return `${kind}:${stableId}`
}

export function countAiTargetsByKind(targets: AiAssistantTargetOption[]): {
  all: number
  pool: number
  single: number
} {
  let pool = 0
  let single = 0
  for (const t of targets) {
    if (t.kind === 'pool') pool++
    else single++
  }
  return { all: targets.length, pool, single }
}

export function findSelectedAiTarget(
  targets: AiAssistantTargetOption[],
  value: string | null | undefined
): AiAssistantTargetOption | null {
  if (!isNonEmptyAiTargetValue(value)) return null
  const needle = (value ?? '').trim().toLowerCase()
  return targets.find((t) => t.value.trim().toLowerCase() === needle) ?? null
}

export function isStaleAiTargetValue(
  targets: AiAssistantTargetOption[],
  value: string | null | undefined,
  loaded: boolean
): boolean {
  if (!loaded || !isNonEmptyAiTargetValue(value)) return false
  return findSelectedAiTarget(targets, value) === null
}

/**
 * 构建「按具体号池 / 单号站点筛选」下拉选项。
 */
export function buildAiTargetGroupFilterOptions(
  targets: AiAssistantTargetOption[],
  kind: AiTargetFilterKind
): Array<SelectOption | SelectGroupOption> {
  const poolCounts = new Map<string, { name: string; count: number }>()
  const singleCounts = new Map<string, { name: string; count: number }>()

  for (const t of targets) {
    if (kind !== 'all' && t.kind !== kind) continue
    const key = makeAiTargetGroupKey(t.kind, t.groupId, t.groupName)
    const bucket = t.kind === 'pool' ? poolCounts : singleCounts
    const existing = bucket.get(key)
    if (existing) {
      existing.count++
    } else {
      bucket.set(key, { name: t.groupName, count: 1 })
    }
  }

  const toOptions = (bucket: Map<string, { name: string; count: number }>): SelectOption[] =>
    Array.from(bucket.entries()).map(([key, info]) => ({
      value: key,
      label: `${info.name}（${info.count} 个模型）`
    }))

  if (kind === 'pool') return toOptions(poolCounts)
  if (kind === 'single') return toOptions(singleCounts)

  const result: Array<SelectOption | SelectGroupOption> = []
  if (poolCounts.size > 0) {
    result.push({
      type: 'group',
      label: '号池',
      key: 'group-pools',
      children: toOptions(poolCounts)
    })
  }
  if (singleCounts.size > 0) {
    result.push({
      type: 'group',
      label: '单号 / 站点',
      key: 'group-singles',
      children: toOptions(singleCounts)
    })
  }
  return result
}

/**
 * 按「号池/单号类型 + 具体归属」过滤并组装 NSelect 选项。
 * 若当前已选中了一个有效目标但不在筛选范围内，额外保留在置顶分组以防输入框回退为裸 ID。
 */
export function buildFilteredAiTargetSelectOptions(
  targets: AiAssistantTargetOption[],
  kind: AiTargetFilterKind,
  groupKey: string | null | undefined,
  currentValue: string | null | undefined
): Array<SelectOption | SelectGroupOption> {
  const normalizedGroupKey = (groupKey ?? '').trim()
  const filtered = targets.filter((t) => {
    if (kind !== 'all' && t.kind !== kind) return false
    if (normalizedGroupKey && makeAiTargetGroupKey(t.kind, t.groupId, t.groupName) !== normalizedGroupKey) {
      return false
    }
    return true
  })

  const toSelectOption = (t: AiAssistantTargetOption): SelectOption => ({
    value: t.value,
    label: formatAiTargetOptionLabel(t)
  })

  const result: Array<SelectOption | SelectGroupOption> = []

  const selected = findSelectedAiTarget(targets, currentValue)
  if (selected && !filtered.some((t) => t.value.toLowerCase() === selected.value.toLowerCase())) {
    result.push({
      type: 'group',
      label: '当前已选（不在当前筛选内）',
      key: 'group-current-selected',
      children: [toSelectOption(selected)]
    })
  }

  if (kind === 'all' && !normalizedGroupKey) {
    const pools = filtered.filter((t) => t.kind === 'pool')
    const singles = filtered.filter((t) => t.kind === 'single')
    if (pools.length > 0) {
      result.push({
        type: 'group',
        label: `号池模型（自动故障转移 · ${pools.length}）`,
        key: 'ai-targets-pool',
        children: pools.map(toSelectOption)
      })
    }
    if (singles.length > 0) {
      result.push({
        type: 'group',
        label: `单号 / 站点模型（${singles.length}）`,
        key: 'ai-targets-single',
        children: singles.map(toSelectOption)
      })
    }
    return result
  }

  result.push(...filtered.map(toSelectOption))
  return result
}
