import type { VersionCheckLogEntry, VersionCheckTaskSnapshot } from '@/api/headerProfiles'

export type CheckBadgeType = 'default' | 'info' | 'success' | 'warning' | 'error'

export function formatDurationMs(ms?: number | null): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms) || ms < 0) return '-'
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 60000) return `${(ms / 1000).toFixed(1)}s`
  const totalSec = Math.floor(ms / 1000)
  const mins = Math.floor(totalSec / 60)
  const secs = totalSec % 60
  return secs > 0 ? `${mins}m ${secs}s` : `${mins}m`
}

export function getVersionCheckStatusMeta(status?: string | null): {
  label: string
  type: CheckBadgeType
} {
  switch ((status ?? '').toLowerCase()) {
    case 'running':
      return { label: '进行中', type: 'info' }
    case 'succeeded':
    case 'success':
    case 'ok':
      return { label: '成功', type: 'success' }
    case 'cached':
      return { label: '命中缓存', type: 'success' }
    case 'failed':
    case 'fail':
      return { label: '失败', type: 'error' }
    case 'canceled':
      return { label: '已中止', type: 'warning' }
    case 'skipped':
      return { label: '已跳过', type: 'default' }
    case 'empty':
      return { label: '未匹配版本', type: 'warning' }
    case 'pending':
      return { label: '等待中', type: 'default' }
    default:
      return { label: status || '未知', type: 'default' }
  }
}

export function getVersionCheckTriggerLabel(trigger?: string | null): string {
  switch ((trigger ?? '').toLowerCase()) {
    case 'manual':
      return '手动查版'
    case 'manual-sync':
      return '同步查版'
    case 'auto-startup':
      return '启动自动升级'
    case 'auto-daily':
      return '每日自动升级'
    case 'auto-fresh':
      return '按需保鲜'
    default:
      return trigger || '手动查版'
  }
}

export function getProgressStatus(
  status?: string | null
): 'default' | 'success' | 'error' | 'warning' {
  switch ((status ?? '').toLowerCase()) {
    case 'succeeded':
      return 'success'
    case 'failed':
      return 'error'
    case 'canceled':
      return 'warning'
    default:
      return 'default'
  }
}

export function buildSlowCheckHint(
  task: Pick<VersionCheckTaskSnapshot, 'status' | 'stage' | 'elapsedMs' | 'aiAttempts'> | null | undefined,
  liveElapsedMs?: number
): string | null {
  if (!task || task.status !== 'running') return null
  const elapsed = Math.max(task.elapsedMs ?? 0, liveElapsedMs ?? 0)
  if (elapsed < 12000) return null

  if (task.stage === 'fetch_feeds') {
    return '当前卡在抓取外网官方发布源（单源超时上限 10 秒），如持续无响应可先中止或在网络顺畅时重试。'
  }
  if (task.stage === 'ai_analyze') {
    const runningAttempt = task.aiAttempts?.find((a) => a.status === 'running')
    const effort = runningAttempt?.reasoningEffort
    if (effort && effort !== 'none' && effort !== 'minimal' && effort !== 'low') {
      return `AI 助手正在以「${effort}」思考等级推理，非流式回复等待较久；如需加快查版速度，可到「系统设置 → AI 助手」调低思考等级或换用轻量模型。`
    }
    return 'AI 助手上游正在响应或思考中（若使用号池，上游慢或超时会自动切换下一候选）；可展开下方调用明细查看当前命中的站点与模型，或随时点击「中止查询」。'
  }
  return '本次查询耗时较长，可展开下方实时步骤排查瓶颈，或点击「中止查询」。'
}

export function summarizeVersionCheckLogs(items: VersionCheckLogEntry[]): {
  total: number
  succeeded: number
  failed: number
  canceled: number
  avgDurationMs: number
} {
  let succeeded = 0
  let failed = 0
  let canceled = 0
  let totalDur = 0
  let durCount = 0

  for (const it of items) {
    if (it.status === 'succeeded') succeeded++
    else if (it.status === 'failed') failed++
    else if (it.status === 'canceled') canceled++
    if (Number.isFinite(it.durationMs) && it.durationMs >= 0) {
      totalDur += it.durationMs
      durCount++
    }
  }

  return {
    total: items.length,
    succeeded,
    failed,
    canceled,
    avgDurationMs: durCount > 0 ? Math.round(totalDur / durCount) : 0
  }
}
