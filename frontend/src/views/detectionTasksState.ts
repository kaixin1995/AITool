import type {
  DetectionTargetOption,
  DetectionTaskItem,
  DetectionTaskScheduleConfig
} from '@/api/detectionTasks'

export const ALL_MODELS_VALUE = '__all_models__'
export const MIN_INTERVAL_SECONDS = 10
export const MAX_INTERVAL_SECONDS = 7 * 86400 // 7 天
export const MAX_JITTER_SECONDS = 300 // 自动抖动上限 ±5 分钟
export const MAX_CUSTOM_JITTER_SECONDS = 1800 // 自定义抖动上限 ±30 分钟

export interface IntervalParts {
  hours: number
  minutes: number
  seconds: number
}

export interface IntervalPreset {
  label: string
  seconds: number
  hint?: string
}

export const INTERVAL_PRESETS: IntervalPreset[] = [
  { label: '5 分钟', seconds: 300 },
  { label: '30 分钟', seconds: 1800 },
  { label: '1 小时', seconds: 3600 },
  { label: '4 小时 45 分', seconds: 4 * 3600 + 45 * 60, hint: '适合 5 小时滚动额度窗口定时保活' },
  { label: '12 小时', seconds: 12 * 3600 },
  { label: '24 小时', seconds: 24 * 3600 }
]

export const DAILY_PRESETS: Array<{ label: string; times: string[]; hint?: string }> = [
  { label: '每 4h45m × 4 次', times: ['07:30', '12:15', '17:00', '21:45'], hint: '白天覆盖 4 个 5 小时窗口，夜间休眠' },
  { label: '早晚各 1 次', times: ['08:00', '20:00'] },
  { label: '全天每 5h', times: ['00:05', '05:05', '10:05', '15:05', '20:05'] }
]

export const CRON_PRESETS: Array<{ label: string; expr: string; hint: string }> = [
  { label: '每 4 小时 45 分附近（每 5 小时）', expr: '5 */5 * * *', hint: '每 5 小时第 5 分钟触发' },
  { label: '白天每 4 小时', expr: '0 8,12,16,20 * * *', hint: '每天 08/12/16/20 点整' },
  { label: '每周一 08:00', expr: '0 8 * * 1', hint: '适合周额度重置后触发首单' },
  { label: '每天 09:00', expr: '0 9 * * *', hint: '每日上午定时巡检' }
]

export const WEEKDAY_OPTIONS: Array<{ label: string; value: number }> = [
  { label: '周一', value: 1 },
  { label: '周二', value: 2 },
  { label: '周三', value: 3 },
  { label: '周四', value: 4 },
  { label: '周五', value: 5 },
  { label: '周六', value: 6 },
  { label: '周日', value: 0 }
]

export function normalizeDetectionTaskModelId(value: string | null): string | null {
  return !value || value === ALL_MODELS_VALUE ? null : value
}

export function secondsToIntervalParts(totalSeconds: number): IntervalParts {
  const safe = Math.max(0, Math.floor(Number.isFinite(totalSeconds) ? totalSeconds : 0))
  const hours = Math.floor(safe / 3600)
  const minutes = Math.floor((safe % 3600) / 60)
  const seconds = safe % 60
  return { hours, minutes, seconds }
}

export function intervalPartsToSeconds(parts: Partial<IntervalParts>): number {
  const h = Math.max(0, Math.floor(Number(parts.hours) || 0))
  const m = Math.max(0, Math.floor(Number(parts.minutes) || 0))
  const s = Math.max(0, Math.floor(Number(parts.seconds) || 0))
  return h * 3600 + m * 60 + s
}

export function computeJitterSeconds(intervalSeconds: number): number {
  const base = Math.max(MIN_INTERVAL_SECONDS, intervalSeconds)
  return Math.round(Math.min(MAX_JITTER_SECONDS, Math.max(3, base * 0.2)))
}

export function formatDurationLabel(totalSeconds: number): string {
  const { hours, minutes, seconds } = secondsToIntervalParts(totalSeconds)
  const parts: string[] = []
  if (hours > 0) parts.push(`${hours} 小时`)
  if (minutes > 0) parts.push(`${minutes} 分钟`)
  if (seconds > 0 || parts.length === 0) parts.push(`${seconds} 秒`)
  return parts.join(' ')
}

export function formatWeekdaysLabel(weekdays?: number[]): string {
  if (!weekdays || weekdays.length === 0 || weekdays.length === 7) return '每天'
  const map = new Map(WEEKDAY_OPTIONS.map((o) => [o.value, o.label]))
  return weekdays.map((d) => map.get(d) ?? `周${d}`).join('、')
}

export function formatTaskScheduleBadge(
  intervalSeconds: number,
  scheduleConfig?: DetectionTaskScheduleConfig | null,
  jitterSeconds?: number
): string {
  const cfg = scheduleConfig
  const mode = cfg?.scheduleMode || 'interval'
  const jitter = typeof jitterSeconds === 'number'
    ? jitterSeconds
    : (cfg?.jitterMode === 'off'
        ? 0
        : cfg?.jitterMode === 'custom'
          ? Math.max(0, cfg.jitterSeconds || 0)
          : mode === 'interval'
            ? computeJitterSeconds(intervalSeconds)
            : 0)

  const jitterPart = jitter > 0 ? ` · 抖动 ${mode === 'interval' ? '±' : '+'}${formatDurationLabel(jitter)}` : ' · 精确触发'

  if (mode === 'daily') {
    const times = (cfg?.dailyTimes || []).join(' / ') || '-'
    const dayPrefix = formatWeekdaysLabel(cfg?.weekdays)
    return `${dayPrefix} ${times}${jitterPart}`
  }
  if (mode === 'cron') {
    return `Cron: ${cfg?.cronExpr || '-'}${jitterPart}`
  }
  return `每 ${formatDurationLabel(intervalSeconds)}${jitterPart}`
}

export function formatTaskIntervalBadge(intervalSeconds: number, jitterSeconds?: number): string {
  const jitter = typeof jitterSeconds === 'number' && jitterSeconds > 0
    ? jitterSeconds
    : computeJitterSeconds(intervalSeconds)
  return `每 ${formatDurationLabel(intervalSeconds)}（抖动 ±${formatDurationLabel(jitter)}）`
}

export function formatManagedSourceTag(source?: string): string {
  const low = (source || '').trim().toLowerCase()
  if (!low) return ''
  if (low.includes('codex')) return 'Codex'
  if (low.includes('google')) return 'Google'
  if (low.includes('kimi')) return 'Kimi'
  if (low.includes('xai')) return 'xAI'
  if (low.includes('device')) return 'Device'
  return source!.trim()
}

export function platformCategoryKey(source?: string): string {
  const low = (source || '').trim().toLowerCase()
  if (!low) return 'custom'
  if (low.includes('codex')) return 'codex'
  if (low.includes('google')) return 'google'
  if (low.includes('kimi')) return 'kimi'
  if (low.includes('xai')) return 'xai'
  if (low.includes('device')) return 'device'
  return 'custom'
}

export function formatTargetOptionLabel(
  t: Pick<
    DetectionTargetOption,
    'siteName' | 'siteIsEnabled' | 'mappingIsEnabled' | 'modelIsEnabled' | 'remoteModelName' | 'managedSource'
  >
): string {
  const tags: string[] = []
  const src = formatManagedSourceTag(t.managedSource)
  if (src) tags.push(src)
  if (t.siteIsEnabled === false) tags.push('站点已禁用')
  if (t.mappingIsEnabled === false) tags.push('映射已禁用')
  if (t.modelIsEnabled === false) tags.push('模型已禁用')
  const suffix = tags.length > 0 ? `（${tags.join(' · ')}）` : ''
  return `${t.siteName}${suffix} / ${t.remoteModelName}`
}

export function isTargetDisabled(
  t: Pick<DetectionTargetOption, 'siteIsEnabled' | 'mappingIsEnabled' | 'modelIsEnabled'>
): boolean {
  return t.siteIsEnabled === false || t.mappingIsEnabled === false || t.modelIsEnabled === false
}

/** 隐私演示脱敏模式：把真实站点名替换为匿名编号，便于截屏分享。 */
export function maskSiteName(siteName: string, indexMap: Map<string, number>): string {
  const key = siteName.trim().toLowerCase()
  if (!key) return '站点-***'
  let num = indexMap.get(key)
  if (num === undefined) {
    num = indexMap.size + 1
    indexMap.set(key, num)
  }
  return `站点 #${String(num).padStart(2, '0')}`
}

export function resolveTaskTargets(task: DetectionTaskItem): DetectionTargetOption[] {
  if (Array.isArray(task.targets) && task.targets.length > 0) {
    return task.targets
  }
  if (task.siteModelMappingId && task.siteName && task.remoteModelName) {
    return [{
      mappingId: task.siteModelMappingId,
      siteId: '',
      siteName: task.siteName,
      siteIsEnabled: task.siteIsEnabled ?? undefined,
      remoteModelName: task.remoteModelName,
      modelLibraryItemId: task.modelLibraryItemId || '',
      modelName: task.modelName || task.remoteModelName
    }]
  }
  return []
}

export function mergeUniqueMappingIds(existing: string[], additions: string[]): string[] {
  const seen = new Set(existing.map((id) => id.toLowerCase()))
  const next = [...existing]
  for (const id of additions) {
    const key = id.toLowerCase()
    if (!id || seen.has(key)) continue
    seen.add(key)
    next.push(id)
  }
  return next
}

export function normalizeHHMMInput(raw: string): string | null {
  const m = /^(\d{1,2}):(\d{1,2})$/.exec(raw.trim())
  if (!m) return null
  const h = Number(m[1])
  const min = Number(m[2])
  if (!Number.isInteger(h) || !Number.isInteger(min) || h < 0 || h > 23 || min < 0 || min > 59) {
    return null
  }
  return `${String(h).padStart(2, '0')}:${String(min).padStart(2, '0')}`
}
