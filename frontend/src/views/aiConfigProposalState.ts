import type {
  AiConfigProposalItem,
  ApplyAiConfigProposalsPayload,
  ConfigProposalScope,
  ConfigProposalSeverity
} from '@/api/developer'

export type ProposalFilterKey = 'all' | 'system_settings' | 'site' | 'model_group' | 'compatibility_rules'

export function scopeLabel(scope: ConfigProposalScope): string {
  switch (scope) {
    case 'system_settings':
      return '全局代理设置'
    case 'site':
      return '上游站点'
    case 'model':
      return '模型库'
    case 'model_mapping':
      return '站点模型映射'
    case 'compatibility_rules':
      return '协议兼容规则'
    default:
      return scope
  }
}

export function scopeTagType(scope: ConfigProposalScope): 'info' | 'warning' | 'success' | 'primary' | 'default' {
  switch (scope) {
    case 'system_settings':
      return 'primary'
    case 'site':
      return 'warning'
    case 'model':
      return 'info'
    case 'model_mapping':
      return 'success'
    case 'compatibility_rules':
      return 'warning'
    default:
      return 'default'
  }
}

export function severityLabel(severity: ConfigProposalSeverity): string {
  switch (severity) {
    case 'critical':
      return '强烈推荐'
    case 'recommended':
      return '建议优化'
    case 'optional':
      return '可选权衡'
    default:
      return '建议优化'
  }
}

export function severityTagType(severity: ConfigProposalSeverity): 'error' | 'warning' | 'default' {
  switch (severity) {
    case 'critical':
      return 'error'
    case 'recommended':
      return 'warning'
    default:
      return 'default'
  }
}

export function matchesProposalFilter(item: AiConfigProposalItem, filter: ProposalFilterKey): boolean {
  if (filter === 'all') return true
  if (filter === 'model_group') {
    return item.targetScope === 'model' || item.targetScope === 'model_mapping'
  }
  return item.targetScope === filter
}

export function isStructuredDiffProposal(item: Pick<AiConfigProposalItem, 'targetScope' | 'fieldKey'>): boolean {
  return item.targetScope === 'compatibility_rules' || item.fieldKey === 'extraHeadersJson'
}

export function toNormalizedJsonString(value: unknown): string {
  if (value === null || value === undefined || value === '') return '{}'
  if (typeof value === 'string') {
    const trimmed = value.trim()
    if (!trimmed) return '{}'
    try {
      return JSON.stringify(JSON.parse(trimmed), null, 2)
    } catch {
      return JSON.stringify({ raw: trimmed }, null, 2)
    }
  }
  try {
    return JSON.stringify(value, null, 2)
  } catch {
    return '{}'
  }
}

export function formatConfigValueForDisplay(fieldKey: string, value: unknown): string {
  if (value === null || value === undefined) return '(未设置 / 默认)'
  if (typeof value === 'boolean') {
    return value ? '开启 (true)' : '关闭 (false)'
  }
  if (fieldKey === 'concurrencyMode') {
    const n = Number(value)
    if (n === 0) return '0 — 打满直接跳过切下一候选'
    if (n === 1) return '1 — 进入排队等待空位'
  }
  if (fieldKey === 'maxConcurrency') {
    const n = Number(value)
    if (Number.isFinite(n)) {
      return n === 0 ? '0（不限并发）' : `${n} 并发`
    }
  }
  if (fieldKey === 'proxyStreamIdleTimeoutSeconds') {
    const n = Number(value)
    if (Number.isFinite(n)) {
      return n === 0 ? '0 秒（不启用空闲超时）' : `${n} 秒`
    }
  }
  if (fieldKey.endsWith('Seconds') && typeof value === 'number') {
    return `${value} 秒`
  }
  if (fieldKey.endsWith('Minutes') && typeof value === 'number') {
    return `${value} 分钟`
  }
  if (fieldKey === 'responsesUnknownItemPolicy') {
    if (value === 'warn') return 'warn（允许放行并告警抓包）'
    if (value === 'reject') return 'reject（严格拒绝未知条目）'
  }
  if (fieldKey === 'endpointPathMode') {
    if (value === 'standard-root') return 'standard-root（自动拼接 /v1/...）'
    if (value === 'versioned-base') return 'versioned-base（BaseUrl 已含版本路径）'
  }
  if (typeof value === 'string') {
    const trimmed = value.trim()
    if (!trimmed) return '(未设置 / 默认)'
    if (fieldKey === 'extraHeadersJson') {
      try {
        return JSON.stringify(JSON.parse(trimmed), null, 2)
      } catch {
        return trimmed
      }
    }
    return trimmed
  }
  if (Array.isArray(value)) {
    if (value.length === 0) return '[]（无规则）'
    return JSON.stringify(value, null, 2)
  }
  if (typeof value === 'object') {
    return JSON.stringify(value, null, 2)
  }
  return String(value)
}

export function resolveDefaultSelectedProposalIds(proposals: AiConfigProposalItem[]): string[] {
  return proposals
    .filter((item) => item.severity !== 'optional')
    .map((item) => item.id)
}

export function buildApplyPayload(
  proposals: AiConfigProposalItem[],
  selectedIds: string[],
  sourceSummary: string
): ApplyAiConfigProposalsPayload {
  const idSet = new Set(selectedIds)
  return {
    sourceSummary: sourceSummary.trim() || 'AI 诊断配置替换方案',
    items: proposals.filter((item) => idSet.has(item.id))
  }
}
