import { describe, expect, it } from 'vitest'
import type { DeviceOAuthWindow } from '@/api/deviceOauth'
import {
  buildWorkBuddyQuotaSummary,
  computeWorkBuddyPaceText,
  formatWorkBuddyCredit,
  isWorkBuddyProvider
} from './oauthWorkBuddyDisplay'

describe('oauthWorkBuddyDisplay', () => {
  it('detects both China and Global WorkBuddy providers', () => {
    expect(isWorkBuddyProvider('workbuddy-cn')).toBe(true)
    expect(isWorkBuddyProvider('workbuddy-global')).toBe(true)
    expect(isWorkBuddyProvider('codex')).toBe(false)
    expect(isWorkBuddyProvider('antigravity')).toBe(false)
  })

  it('builds the three progress bars with remaining credits, pace, and expiry countdown', () => {
    const nowMs = Date.parse('2026-11-28T06:27:00Z') // 14:27 UTC+8
    const windows: DeviceOAuthWindow[] = [
      {
        id: 'wb_credits',
        label: '积分 · 369.81 / 500',
        usedPercent: 26.038,
        resetAtUtc: '2026-11-30T15:59:00Z', // 11月30日 23:59 UTC+8
        limitWindowSeconds: 30 * 86400 - 1,
        resetLabel: '重置于 2026-11-30 23:59'
      },
      {
        id: 'wb_extra',
        label: '额外积分 · 3001 / 4501',
        usedPercent: (1500 / 4501) * 100,
        resetAtUtc: '2026-12-04T02:54:00Z',
        limitWindowSeconds: null,
        resetLabel: '100 积分将于 2026-12-04 10:54 过期'
      },
      {
        id: 'wb_total',
        label: '积分合计 · 3370.81 / 5001',
        usedPercent: (1630.19 / 5001) * 100,
        resetAtUtc: '2026-11-30T15:59:00Z',
        limitWindowSeconds: 30 * 86400 - 1,
        resetLabel: '重置于 2026-11-30 23:59 · 100 积分将于 2026-12-04 10:54 过期'
      }
    ]

    const result = buildWorkBuddyQuotaSummary(windows, nowMs)
    expect(result.mode).toBe('three-bars')
    expect(result.bars).toHaveLength(3)

    expect(result.bars[0]).toMatchObject({
      id: 'wb_credits',
      title: '积分',
      displayValue: '369.81 / 500 积分',
      percentText: '剩余 74.0%',
      paceText: '配速 +66%'
    })
    expect(result.bars[0].resetText).toContain('2 天后')

    expect(result.bars[1]).toMatchObject({
      id: 'wb_extra',
      title: '额外积分',
      displayValue: '3,001 / 4,501 积分',
      percentText: '剩余 66.7%'
    })
    expect(result.bars[1].expiryText).toContain('100 积分将于')
    expect(result.bars[1].expiryText).toContain('6 天后')

    expect(result.bars[2]).toMatchObject({
      id: 'wb_total',
      title: '积分合计',
      displayValue: '3,370.81 / 5,001 积分',
      percentText: '剩余 67.4%',
      paceText: '配速 +59%',
      isTotal: true
    })
    expect(result.bars[2].resetText).toContain('重置于')
    expect(result.bars[2].expiryText).toContain('100 积分将于')
  })

  it('handles legacy unrefreshed resource package windows gracefully', () => {
    const legacy: DeviceOAuthWindow[] = [
      { id: 'wb_pkg_0', label: '资源包（剩余 500 积分）', usedPercent: null, resetLabel: '2026-12-01 00:00', resetAtUtc: null, limitWindowSeconds: null },
      { id: 'wb_pkg_1', label: '资源包（剩余 120.5 积分）', usedPercent: null, resetLabel: '2026-12-05 00:00', resetAtUtc: null, limitWindowSeconds: null }
    ]

    const result = buildWorkBuddyQuotaSummary(legacy)
    expect(result.mode).toBe('legacy-packages')
    expect(result.legacyRemainTotal).toBe(620.5)
    expect(result.legacyPackageCount).toBe(2)
    expect(result.legacyNearestExpiry).toBe('2026-12-01 00:00')
    expect(formatWorkBuddyCredit(3370.815)).toBe('3,370.82')
    expect(computeWorkBuddyPaceText(80, null, 86400)).toBe('')
  })
})
