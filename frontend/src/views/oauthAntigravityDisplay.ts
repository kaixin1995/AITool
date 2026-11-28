import type { AnalyticsDashboard, AnalyticsDistributionPoint } from '@/api/analytics'
import type { OAuthQuotaWindow } from '@/api/oauth'
import type { SiteListItem } from '@/api/sites'
import type { UsageLogItem, UsageLogSummary } from '@/api/usageLogs'

export type AntigravityStatsRange = 'day' | 'week' | 'month' | 'all'

export interface AntigravityRangeStats {
  totalRequests: number
  failedRequests: number
  successRequests: number
  successRate: number
  totalTokens: number
  totalCostUsd: number | null
  maxDurationMs: number
}

export interface AntigravityModelUsage {
  model: string
  requests: number
  successRequests: number
  failedRequests: number
  totalTokens: number
  totalCostUsd: number | null
  averageDurationMs: number
}

export interface AntigravityCardStats {
  siteId: string | null
  day: AntigravityRangeStats | null
  week: AntigravityRangeStats | null
  loading: boolean
  loaded: boolean
  error: string
}

const EXCLUDED_NON_GOOGLE_RE = /(?:^|[-_/\s])(claude|gpt-oss|gpt)(?:[-_/\s\d.]|$)/i
const GOOGLE_MODEL_RE = /^(gemini|gemma|imagen|veo|learnlm|google)/i

/**
 * 判断额度窗口是否属于 Google / Gemini 系列（过滤 Claude / GPT-OSS 等非谷歌额度桶）。
 */
export function isGoogleQuotaWindow(window: OAuthQuotaWindow): boolean {
  const id = (window.id ?? '').trim().toLowerCase()
  const label = (window.label ?? '').trim().toLowerCase()
  if (id === 'claude-gpt-oss' || id.includes('claude') || id.includes('gpt')) return false
  if (label.includes('claude') || label.includes('gpt')) return false
  if (id === 'gemini' || id.includes('gemini') || id.includes('google')) return true
  return label.includes('gemini') || label.includes('google') || label.includes('谷歌')
}

function googleWindowSortOrder(window: OAuthQuotaWindow): number {
  const id = (window.id ?? '').trim().toLowerCase()
  const label = (window.label ?? '').trim().toLowerCase()
  if (id === 'gemini-5h' || label.includes('5h')) return 0
  if (id === 'gemini-weekly' || label.includes('周')) return 1
  if (id === 'gemini') return 2
  return 3
}

/**
 * 过滤出 Antigravity 账号中的 Google / Gemini 额度窗口，并固定按 5H → 周配额 → 其它顺序排列。
 */
export function filterAntigravityGoogleWindows(
  windows: OAuthQuotaWindow[] | null | undefined
): OAuthQuotaWindow[] {
  if (!Array.isArray(windows) || windows.length === 0) return []
  return windows
    .map((window, index) => ({ window, index }))
    .filter(item => isGoogleQuotaWindow(item.window))
    .sort((a, b) => (googleWindowSortOrder(a.window) - googleWindowSortOrder(b.window)) || (a.index - b.index))
    .map(item => item.window)
}

/**
 * 判断模型名是否为 Google / Gemini 系列模型（排除 Claude / GPT-OSS）。
 */
export function isGoogleModelName(modelName: string | null | undefined): boolean {
  const normalized = (modelName ?? '').trim()
  if (!normalized) return false
  if (EXCLUDED_NON_GOOGLE_RE.test(normalized) || normalized.toLowerCase().includes('claude') || normalized.toLowerCase().includes('gpt-oss')) {
    return false
  }
  return GOOGLE_MODEL_RE.test(normalized)
}

/**
 * 仅保留去重后的 Google / Gemini 模型名称列表。
 */
export function filterAntigravityGoogleModels(
  models: string[] | null | undefined
): string[] {
  if (!Array.isArray(models) || models.length === 0) return []
  const seen = new Set<string>()
  const filtered: string[] = []
  for (const raw of models) {
    const trimmed = typeof raw === 'string' ? raw.trim() : ''
    if (!trimmed || !isGoogleModelName(trimmed)) continue
    const key = trimmed.toLowerCase()
    if (seen.has(key)) continue
    seen.add(key)
    filtered.push(trimmed)
  }
  return filtered.sort((a, b) => a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' }))
}

/**
 * 计算剩余额度百分比（0–100）；缺失或非数值返回 null。
 */
export function remainingQuotaPercent(usedPercent: number | null | undefined): number | null {
  if (usedPercent == null) return null
  const num = Number(usedPercent)
  if (!Number.isFinite(num)) return null
  return Math.max(0, Math.min(100, 100 - Math.round(num)))
}

/**
 * 规范化重置时间显示，去掉多余的“于 ”前缀，适合紧凑进度条头部排版。
 */
export function compactResetLabel(resetLabel: string | null | undefined): string {
  const trimmed = (resetLabel ?? '').trim()
  if (!trimmed) return ''
  return trimmed.replace(/^于\s*/, '')
}

/**
 * 精简大计数显示（请求数等），保持卡片内排版紧凑。
 */
export function formatCompactCount(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(Number(value))) return '—'
  const n = Math.max(0, Math.round(Number(value)))
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (n >= 10_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, '')}K`
  return String(n)
}

/**
 * 将后端 /api/admin/usage-logs/summary 返回值映射为前端展示统计对象。
 */
export function toAntigravityRangeStats(
  summary: UsageLogSummary | null | undefined
): AntigravityRangeStats | null {
  if (!summary || typeof summary.totalRequests !== 'number') return null
  const totalRequests = Math.max(0, summary.totalRequests)
  const failedRequests = Math.max(0, Math.min(totalRequests, summary.failedRequests ?? 0))
  const successRequests = totalRequests - failedRequests
  const successRate = typeof summary.successRate === 'number' && Number.isFinite(summary.successRate)
    ? summary.successRate
    : (totalRequests === 0 ? 0 : Math.round((successRequests * 10000) / totalRequests) / 100)
  return {
    totalRequests,
    failedRequests,
    successRequests,
    successRate,
    totalTokens: Math.max(0, summary.totalTokens ?? 0),
    totalCostUsd: typeof summary.totalCostUsd === 'number' && Number.isFinite(summary.totalCostUsd)
      ? summary.totalCostUsd
      : null,
    maxDurationMs: Math.max(0, summary.maxDurationMs ?? 0)
  }
}

/**
 * 通过现有只读站点列表识别 Antigravity 账号对应的托管隐藏站点 ID。
 * 逻辑：allSites（includeManaged=true）减去 visibleSites（默认隐藏托管站点）即为托管站点，
 * 再筛选 ProtocolType=Gemini 且无转发协议标记的站点，按唯一名称精确/忽略大小写匹配账号名。
 */
export function resolveAntigravitySiteIds(
  accounts: Array<{ id: string; displayName: string; email?: string | null }>,
  allSites: SiteListItem[],
  visibleSites: SiteListItem[]
): Record<string, string | null> {
  const result: Record<string, string | null> = {}
  if (accounts.length === 0) return result

  const visibleIds = new Set(visibleSites.map(s => s.id))
  let candidates = allSites.filter(
    s => !visibleIds.has(s.id) && s.protocolType === 'Gemini' && !s.supportsOpenAi && !s.supportsAnthropic && !s.supportsResponses
  )
  // 若外部环境未区分可见站点，退回到云端托管特征识别
  if (candidates.length === 0) {
    candidates = allSites.filter(
      s => s.protocolType === 'Gemini' && !s.supportsOpenAi && !s.supportsAnthropic && !s.supportsResponses
        && (s.baseUrl ?? '').toLowerCase().includes('googleapis.com')
    )
  }

  const byExactName = new Map<string, SiteListItem[]>()
  const byLowerName = new Map<string, SiteListItem[]>()
  for (const site of candidates) {
    const trimmed = site.name.trim()
    if (!trimmed) continue
    const exactList = byExactName.get(trimmed) ?? []
    exactList.push(site)
    byExactName.set(trimmed, exactList)

    const lower = trimmed.toLowerCase()
    const lowerList = byLowerName.get(lower) ?? []
    lowerList.push(site)
    byLowerName.set(lower, lowerList)
  }

  for (const acc of accounts) {
    const namesToTry = [acc.displayName, acc.email]
      .map(v => (typeof v === 'string' ? v.trim() : ''))
      .filter(Boolean)

    let resolvedId: string | null = null
    for (const candidateName of namesToTry) {
      const exactMatches = byExactName.get(candidateName)
      if (exactMatches && exactMatches.length === 1) {
        resolvedId = exactMatches[0].id
        break
      }
      if (exactMatches && exactMatches.length > 1) {
        // 同名多站点无法区分，不冒充匹配结果
        resolvedId = null
        break
      }
      const lowerMatches = byLowerName.get(candidateName.toLowerCase())
      if (lowerMatches && lowerMatches.length === 1) {
        resolvedId = lowerMatches[0].id
        break
      }
      if (lowerMatches && lowerMatches.length > 1) {
        resolvedId = null
        break
      }
    }
    result[acc.id] = resolvedId
  }

  return result
}

function mapDistributionRow(point: AnalyticsDistributionPoint): AntigravityModelUsage {
  const requests = Math.max(0, point.requestCount ?? 0)
  const failedRequests = Math.max(0, point.failedCount ?? 0)
  const successRequests = typeof point.successCount === 'number'
    ? Math.max(0, point.successCount)
    : Math.max(0, requests - failedRequests)
  return {
    model: point.label || point.key || '未知模型',
    requests,
    successRequests,
    failedRequests,
    totalTokens: Math.max(0, point.totalTokens ?? 0),
    totalCostUsd: typeof point.totalCostUsd === 'number' && Number.isFinite(point.totalCostUsd)
      ? point.totalCostUsd
      : null,
    averageDurationMs: typeof point.averageTotalDurationMs === 'number' && Number.isFinite(point.averageTotalDurationMs)
      ? Math.round(point.averageTotalDurationMs)
      : 0
  }
}

/**
 * 从 AnalyticsDashboard.modelDistribution 提取模型用量明细，默认仅保留 Google/Gemini 模型。
 */
export function buildAntigravityModelsFromAnalytics(
  dashboard: AnalyticsDashboard,
  googleOnly = true
): { models: AntigravityModelUsage[]; omittedNonGoogleCount: number } {
  const points = Array.isArray(dashboard.modelDistribution) ? dashboard.modelDistribution : []
  let omittedNonGoogleCount = 0
  const models: AntigravityModelUsage[] = []
  for (const point of points) {
    const mapped = mapDistributionRow(point)
    if (googleOnly && !isGoogleModelName(mapped.model)) {
      omittedNonGoogleCount++
      continue
    }
    models.push(mapped)
  }
  models.sort((a, b) => (b.requests - a.requests) || (b.totalTokens - a.totalTokens))
  return { models, omittedNonGoogleCount }
}

/**
 * 当 Analytics 队列繁忙/等待时的回退聚合：直接基于 UsageLogs 列表按模型汇总明细。
 */
export function buildAntigravityModelsFromLogs(
  items: UsageLogItem[],
  googleOnly = true
): { models: AntigravityModelUsage[]; omittedNonGoogleCount: number } {
  const grouped = new Map<string, {
    requests: number
    successRequests: number
    failedRequests: number
    totalTokens: number
    knownCostUsd: number
    hasCost: boolean
    durationSum: number
  }>()
  const omittedModels = new Set<string>()

  for (const item of items) {
    const modelName = (item.attemptedModel || item.requestModel || '').trim() || '未知模型'
    if (googleOnly && !isGoogleModelName(modelName)) {
      omittedModels.add(modelName.toLowerCase())
      continue
    }
    const bucket = grouped.get(modelName) ?? {
      requests: 0,
      successRequests: 0,
      failedRequests: 0,
      totalTokens: 0,
      knownCostUsd: 0,
      hasCost: false,
      durationSum: 0
    }
    bucket.requests++
    if ((item.status ?? '').toLowerCase() === 'success') bucket.successRequests++
    else if ((item.status ?? '').toLowerCase() === 'fail') bucket.failedRequests++
    bucket.totalTokens += Math.max(0, item.totalTokens ?? 0)
    if (typeof item.costUsd === 'number' && Number.isFinite(item.costUsd)) {
      bucket.knownCostUsd += item.costUsd
      bucket.hasCost = true
    }
    bucket.durationSum += Math.max(0, item.totalDurationMs ?? 0)
    grouped.set(modelName, bucket)
  }

  const models: AntigravityModelUsage[] = Array.from(grouped.entries()).map(([model, agg]) => ({
    model,
    requests: agg.requests,
    successRequests: agg.successRequests,
    failedRequests: agg.failedRequests,
    totalTokens: agg.totalTokens,
    totalCostUsd: agg.hasCost ? Math.round(agg.knownCostUsd * 1_000_000) / 1_000_000 : null,
    averageDurationMs: agg.requests > 0 ? Math.round(agg.durationSum / agg.requests) : 0
  }))
  models.sort((a, b) => (b.requests - a.requests) || (b.totalTokens - a.totalTokens))
  return { models, omittedNonGoogleCount: omittedModels.size }
}
