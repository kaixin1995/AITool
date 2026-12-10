import { describe, expect, it } from 'vitest'
import {
  buildSlowCheckHint,
  formatDurationMs,
  getProgressStatus,
  getVersionCheckStatusMeta,
  getVersionCheckTriggerLabel,
  summarizeVersionCheckLogs
} from './headerVersionCheckState'
import type { VersionCheckLogEntry } from '@/api/headerProfiles'

describe('headerVersionCheckState', () => {
  it('正确格式化毫秒、秒和分钟耗时', () => {
    expect(formatDurationMs(undefined)).toBe('-')
    expect(formatDurationMs(-5)).toBe('-')
    expect(formatDurationMs(0)).toBe('0ms')
    expect(formatDurationMs(420)).toBe('420ms')
    expect(formatDurationMs(3450)).toBe('3.5s')
    expect(formatDurationMs(60000)).toBe('1m')
    expect(formatDurationMs(75400)).toBe('1m 15s')
  })

  it('映射状态标签、触发来源与进度条状态', () => {
    expect(getVersionCheckStatusMeta('running')).toEqual({ label: '进行中', type: 'info' })
    expect(getVersionCheckStatusMeta('succeeded')).toEqual({ label: '成功', type: 'success' })
    expect(getVersionCheckStatusMeta('cached')).toEqual({ label: '命中缓存', type: 'success' })
    expect(getVersionCheckStatusMeta('failed')).toEqual({ label: '失败', type: 'error' })
    expect(getVersionCheckStatusMeta('canceled')).toEqual({ label: '已中止', type: 'warning' })

    expect(getVersionCheckTriggerLabel('manual')).toBe('手动查版')
    expect(getVersionCheckTriggerLabel('auto-daily')).toBe('每日自动升级')
    expect(getVersionCheckTriggerLabel('auto-startup')).toBe('启动自动升级')

    expect(getProgressStatus('running')).toBe('default')
    expect(getProgressStatus('succeeded')).toBe('success')
    expect(getProgressStatus('failed')).toBe('error')
    expect(getProgressStatus('canceled')).toBe('warning')
  })

  it('超过 12 秒时按当前阶段返回针对性慢查询排查提示', () => {
    expect(
      buildSlowCheckHint({ status: 'running', stage: 'ai_analyze', elapsedMs: 5000 })
    ).toBeNull()

    expect(
      buildSlowCheckHint({ status: 'succeeded', stage: 'done', elapsedMs: 25000 })
    ).toBeNull()

    expect(
      buildSlowCheckHint({ status: 'running', stage: 'fetch_feeds', elapsedMs: 13000 })
    ).toContain('官方发布源')

    expect(
      buildSlowCheckHint({
        status: 'running',
        stage: 'ai_analyze',
        elapsedMs: 18000,
        aiAttempts: [
          {
            attemptIndex: 1,
            candidateIndex: 1,
            candidateTotal: 1,
            status: 'running',
            durationMs: 18000,
            reasoningEffort: 'high'
          }
        ]
      })
    ).toContain('high')
  })

  it('正确聚合查版日志统计摘要', () => {
    const items: VersionCheckLogEntry[] = [
      {
        id: '1',
        trigger: 'manual',
        profileId: 'p1',
        profileKey: 'CodexCli',
        profileName: 'Codex',
        status: 'succeeded',
        startedAt: '2026-12-05T10:00:00Z',
        durationMs: 2000,
        changed: true,
        upToDate: false,
        feedDurationMs: 500,
        feedCached: false,
        aiDurationMs: 1500
      },
      {
        id: '2',
        trigger: 'manual',
        profileId: 'p2',
        profileKey: 'WorkBuddy',
        profileName: 'WorkBuddy',
        status: 'failed',
        startedAt: '2026-12-05T10:01:00Z',
        durationMs: 4000,
        changed: false,
        upToDate: false,
        feedDurationMs: 1000,
        feedCached: false,
        aiDurationMs: 3000
      },
      {
        id: '3',
        trigger: 'manual',
        profileId: 'p3',
        profileKey: 'ClaudeCode',
        profileName: 'Claude Code',
        status: 'canceled',
        startedAt: '2026-12-05T10:02:00Z',
        durationMs: 6000,
        changed: false,
        upToDate: false,
        feedDurationMs: 300,
        feedCached: true,
        aiDurationMs: 5700
      }
    ]
    expect(summarizeVersionCheckLogs(items)).toEqual({
      total: 3,
      succeeded: 1,
      failed: 1,
      canceled: 1,
      avgDurationMs: 4000
    })
  })
})
