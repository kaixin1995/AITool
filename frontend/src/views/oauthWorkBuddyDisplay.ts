import type { DeviceOAuthWindow } from '@/api/deviceOauth'
import type { OAuthQuotaWindow } from '@/api/oauth'

export interface WorkBuddyCreditBar {
  id: 'wb_credits' | 'wb_extra' | 'wb_total'
  title: string
  remain: number
  total: number
  remainingPercent: number
  usedPercent: number
  displayValue: string
  percentText: string
  resetText: string
  paceText: string
  expiryText: string
  isTotal?: boolean
}

export interface WorkBuddyQuotaSummary {
  mode: 'three-bars' | 'enterprise' | 'legacy-packages' | 'empty'
  bars: WorkBuddyCreditBar[]
  enterpriseBar?: {
    title: string
    displayValue: string
    remainingPercent: number
    percentText: string
  }
  legacyRemainTotal?: number
  legacyPackageCount?: number
  legacyNearestExpiry?: string
}

const CREDIT_LABEL_RE = /^(?:积分|额外积分|积分合计)\s*[·:：]\s*([\d,]+(?:\.\d+)?)\s*\/\s*([\d,]+(?:\.\d+)?)$/
const ENTERPRISE_LABEL_RE = /已用\s*([\d,.]+)\s*\/\s*([\d,.]+)/
const LEGACY_REMAIN_RE = /剩余\s*([\d,.]+)\s*积分/
const EXPIRY_LABEL_RE = /([\d,.]+)\s*积分将于\s*(\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2})\s*过期/

export function isWorkBuddyProvider(provider: string | null | undefined): boolean {
  return provider === 'workbuddy-cn' || provider === 'workbuddy-global'
}

export function formatWorkBuddyCredit(value: number): string {
  const safe = Number.isFinite(value) ? Math.max(0, value) : 0
  return safe.toLocaleString('en-US', { minimumFractionDigits: 0, maximumFractionDigits: 2 })
}

export function formatWorkBuddyMonthDayTime(timestampMs: number): string {
  const d = new Date(timestampMs)
  if (Number.isNaN(d.getTime())) return ''
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getMonth() + 1}月${d.getDate()}日 ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

export function formatWorkBuddyRelativeDays(targetMs: number, nowMs = Date.now()): string {
  const diffMs = targetMs - nowMs
  if (!Number.isFinite(diffMs) || diffMs <= 0) return '即将'
  const dayMs = 86_400_000
  if (diffMs >= dayMs * 0.75) {
    return `${Math.max(1, Math.round(diffMs / dayMs))} 天后`
  }
  if (diffMs >= 3_600_000) {
    return `${Math.max(1, Math.round(diffMs / 3_600_000))} 小时后`
  }
  if (diffMs >= 60_000) {
    return `${Math.max(1, Math.round(diffMs / 60_000))} 分钟后`
  }
  return '即将'
}

export function computeWorkBuddyPaceText(
  remainingPercent: number,
  resetsAtMs: number | null,
  limitWindowSeconds: number | null | undefined,
  nowMs = Date.now()
): string {
  if (
    resetsAtMs == null
    || !Number.isFinite(resetsAtMs)
    || resetsAtMs <= nowMs
    || limitWindowSeconds == null
    || !Number.isFinite(limitWindowSeconds)
    || limitWindowSeconds <= 0
  ) {
    return ''
  }
  const spanMs = limitWindowSeconds * 1000
  const remainingTimePct = Math.max(0, Math.min(100, ((resetsAtMs - nowMs) / spanMs) * 100))
  const delta = Math.round(remainingPercent - remainingTimePct)
  if (delta > 0) return `配速 +${delta}%`
  if (delta < 0) return `配速 −${Math.abs(delta)}%`
  return '配速 ±0%'
}

function parseUtc8WallTimeMs(text: string): number | null {
  const m = text.trim().match(/^(\d{4})-(\d{2})-(\d{2})\s+(\d{2}):(\d{2})$/)
  if (!m) return null
  const iso = `${m[1]}-${m[2]}-${m[3]}T${m[4]}:${m[5]}:00+08:00`
  const parsed = Date.parse(iso)
  return Number.isFinite(parsed) ? parsed : null
}

function parseRemainTotalFromLabel(label: string): { remain: number; total: number } | null {
  const match = label.trim().match(CREDIT_LABEL_RE)
  if (!match) return null
  const remain = Number.parseFloat(match[1].replace(/,/g, ''))
  const total = Number.parseFloat(match[2].replace(/,/g, ''))
  if (!Number.isFinite(remain) || !Number.isFinite(total)) return null
  return { remain, total }
}

function buildResetDisplay(
  resetAtUtc: string | null | undefined,
  resetLabel: string | null | undefined,
  remainingPercent: number,
  limitWindowSeconds: number | null | undefined,
  allowCycleReset: boolean,
  nowMs: number
): { resetText: string; paceText: string; expiryText: string } {
  let resetText = ''
  let paceText = ''
  let expiryText = ''

  const parsedResetMs = resetAtUtc ? Date.parse(resetAtUtc) : Number.NaN
  const hasResetMs = Number.isFinite(parsedResetMs)

  const expiryMatch = (resetLabel ?? '').match(EXPIRY_LABEL_RE)
  if (expiryMatch) {
    const expAmt = Number.parseFloat(expiryMatch[1].replace(/,/g, ''))
    const expMs = parseUtc8WallTimeMs(expiryMatch[2]) ?? (hasResetMs && !allowCycleReset ? parsedResetMs : null)
    if (Number.isFinite(expAmt) && expAmt > 0 && expMs != null) {
      expiryText = `${formatWorkBuddyCredit(expAmt)} 积分将于 ${formatWorkBuddyMonthDayTime(expMs)} 过期 · ${formatWorkBuddyRelativeDays(expMs, nowMs)}`
    }
  }

  const labelIndicatesReset = !resetLabel || resetLabel.includes('重置于') || allowCycleReset
  if (allowCycleReset && hasResetMs && labelIndicatesReset && (!expiryMatch || resetLabel?.includes('重置于'))) {
    resetText = `重置于 ${formatWorkBuddyMonthDayTime(parsedResetMs)} · ${formatWorkBuddyRelativeDays(parsedResetMs, nowMs)}`
    paceText = computeWorkBuddyPaceText(remainingPercent, parsedResetMs, limitWindowSeconds, nowMs)
  }

  return { resetText, paceText, expiryText }
}

/**
 * 将后端下发的 WorkBuddy windows 列表规范化为固定卡片展示模型（主推三段进度条：积分 / 额外积分 / 积分合计）。
 */
export function buildWorkBuddyQuotaSummary(
  windows: Array<OAuthQuotaWindow | DeviceOAuthWindow> | null | undefined,
  nowMs = Date.now()
): WorkBuddyQuotaSummary {
  const list = Array.isArray(windows) ? windows : []
  if (list.length === 0) {
    return { mode: 'empty', bars: [] }
  }

  const byId = new Map<string, OAuthQuotaWindow | DeviceOAuthWindow>()
  for (const w of list) {
    if (w?.id) byId.set(w.id, w)
  }

  if (byId.has('wb_credits') || byId.has('wb_extra') || byId.has('wb_total')) {
    const order: Array<{ id: 'wb_credits' | 'wb_extra' | 'wb_total'; title: string; isTotal?: boolean }> = [
      { id: 'wb_credits', title: '积分' },
      { id: 'wb_extra', title: '额外积分' },
      { id: 'wb_total', title: '积分合计', isTotal: true }
    ]

    const bars: WorkBuddyCreditBar[] = []
    for (const def of order) {
      const w = byId.get(def.id)
      const parsed = w ? parseRemainTotalFromLabel(w.label ?? '') : null
      const remain = parsed?.remain ?? 0
      const total = parsed?.total ?? 0
      const usedPct = w?.usedPercent != null && Number.isFinite(Number(w.usedPercent))
        ? Math.max(0, Math.min(100, Number(w.usedPercent)))
        : (total > 0 ? Math.max(0, Math.min(100, ((total - remain) / total) * 100)) : 0)
      const remainingPct = total > 0 ? Math.max(0, Math.min(100, 100 - usedPct)) : 0
      const meta = buildResetDisplay(
        (w as DeviceOAuthWindow | undefined)?.resetAtUtc,
        w?.resetLabel,
        remainingPct,
        (w as DeviceOAuthWindow | undefined)?.limitWindowSeconds,
        def.id !== 'wb_extra',
        nowMs
      )

      bars.push({
        id: def.id,
        title: def.title,
        remain,
        total,
        remainingPercent: remainingPct,
        usedPercent: usedPct,
        displayValue: `${formatWorkBuddyCredit(remain)} / ${formatWorkBuddyCredit(total)} 积分`,
        percentText: total > 0 ? `剩余 ${remainingPct.toFixed(1)}%` : '暂无额度',
        resetText: meta.resetText,
        paceText: meta.paceText,
        expiryText: meta.expiryText,
        isTotal: def.isTotal
      })
    }

    return { mode: 'three-bars', bars }
  }

  const enterprise = byId.get('wb_enterprise')
  if (enterprise) {
    const m = (enterprise.label ?? '').match(ENTERPRISE_LABEL_RE)
    const used = m ? Number.parseFloat(m[1].replace(/,/g, '')) : null
    const limit = m ? Number.parseFloat(m[2].replace(/,/g, '')) : null
    const usedPct = enterprise.usedPercent != null && Number.isFinite(Number(enterprise.usedPercent))
      ? Math.max(0, Math.min(100, Number(enterprise.usedPercent)))
      : 0
    const remainingPct = Math.max(0, Math.min(100, 100 - usedPct))
    const displayValue = used != null && limit != null && Number.isFinite(used) && Number.isFinite(limit)
      ? `${formatWorkBuddyCredit(Math.max(0, limit - used))} / ${formatWorkBuddyCredit(limit)} 积分`
      : enterprise.label
    return {
      mode: 'enterprise',
      bars: [],
      enterpriseBar: {
        title: '企业积分',
        displayValue,
        remainingPercent: remainingPct,
        percentText: `剩余 ${remainingPct.toFixed(1)}%`
      }
    }
  }

  // 兼容旧版缓存：wb_pkg_* 仅含各包剩余积分（刷新后即升级为三进度条）
  let legacyRemainTotal = 0
  let legacyCount = 0
  let nearestExpiry = ''
  for (const w of list) {
    const m = (w.label ?? '').match(LEGACY_REMAIN_RE)
    if (m) {
      const val = Number.parseFloat(m[1].replace(/,/g, ''))
      if (Number.isFinite(val)) legacyRemainTotal += val
    }
    legacyCount++
    if (!nearestExpiry && w.resetLabel) {
      nearestExpiry = w.resetLabel
    }
  }

  return {
    mode: 'legacy-packages',
    bars: [],
    legacyRemainTotal: Math.round(legacyRemainTotal * 100) / 100,
    legacyPackageCount: legacyCount,
    legacyNearestExpiry: nearestExpiry
  }
}
