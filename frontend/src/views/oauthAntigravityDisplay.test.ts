import { describe, expect, it } from 'vitest'
import type { AnalyticsDashboard } from '@/api/analytics'
import type { SiteListItem } from '@/api/sites'
import type { UsageLogItem } from '@/api/usageLogs'
import {
  buildAntigravityModelsFromAnalytics,
  buildAntigravityModelsFromLogs,
  compactResetLabel,
  filterAntigravityGoogleModels,
  filterAntigravityGoogleWindows,
  formatCompactCount,
  isGoogleModelName,
  isGoogleQuotaWindow,
  remainingQuotaPercent,
  resolveAntigravitySiteIds,
  toAntigravityRangeStats
} from './oauthAntigravityDisplay'

describe('oauthAntigravityDisplay', () => {
  it('filters quota windows to Google/Gemini buckets and excludes Claude/GPT-OSS', () => {
    const windows = [
      { id: 'claude-gpt-oss', label: 'Claude/GPT-OSS 系列', usedPercent: 57, resetLabel: '1小时18分后重置' },
      { id: 'gemini', label: 'Gemini 系列', usedPercent: 2, resetLabel: '4小时后重置' }
    ]

    expect(isGoogleQuotaWindow(windows[0])).toBe(false)
    expect(isGoogleQuotaWindow(windows[1])).toBe(true)
    expect(filterAntigravityGoogleWindows(windows)).toEqual([
      { id: 'gemini', label: 'Gemini 系列', usedPercent: 2, resetLabel: '4小时后重置' }
    ])
  })

  it('orders Gemini 5H before Gemini weekly window while dropping non-Google buckets', () => {
    const windows = [
      { id: 'claude-gpt-oss', label: 'Claude/GPT-OSS 系列', usedPercent: 10, resetLabel: '2小时后重置' },
      { id: 'gemini-weekly', label: 'Gemini 周配额', usedPercent: 54, resetLabel: '5天19小时后重置' },
      { id: 'gemini-5h', label: 'Gemini 5H', usedPercent: 37, resetLabel: '4小时6分后重置' }
    ]

    expect(filterAntigravityGoogleWindows(windows).map(w => w.id)).toEqual([
      'gemini-5h',
      'gemini-weekly'
    ])
  })

  it('filters selectedModels to deduplicated Google/Gemini models only', () => {
    const models = [
      'claude-sonnet-4-5',
      'claude-opus-4-6-thinking',
      'gpt-oss-120b-medium',
      'gemini-2.5-flash',
      'gemini-3-pro-high',
      'GEMINI-2.5-FLASH',
      'gemini-2.5-pro',
      'imagen-3'
    ]

    expect(isGoogleModelName('claude-sonnet-4-5')).toBe(false)
    expect(isGoogleModelName('gpt-oss-120b')).toBe(false)
    expect(isGoogleModelName('gemini-2.5-pro')).toBe(true)
    expect(filterAntigravityGoogleModels(models)).toEqual([
      'gemini-2.5-flash',
      'gemini-2.5-pro',
      'gemini-3-pro-high',
      'imagen-3'
    ])
  })

  it('computes clamped remaining percentage and compact labels', () => {
    expect(remainingQuotaPercent(2.4)).toBe(98)
    expect(remainingQuotaPercent(0)).toBe(100)
    expect(remainingQuotaPercent(120)).toBe(0)
    expect(remainingQuotaPercent(null)).toBeNull()
    expect(compactResetLabel('于 4小时后重置')).toBe('4小时后重置')
    expect(compactResetLabel('1小时18分后重置')).toBe('1小时18分后重置')
    expect(formatCompactCount(420)).toBe('420')
    expect(formatCompactCount(12_500)).toBe('12.5K')
    expect(formatCompactCount(2_000_000)).toBe('2M')
  })

  it('resolves managed Gemini site IDs by excluding visible sites and refusing ambiguous duplicates', () => {
    const baseSite: Omit<SiteListItem, 'id' | 'name' | 'protocolType'> = {
      baseUrl: 'https://cloudcode-pa.googleapis.com',
      endpointPathMode: 'standard-root',
      apiKeyMasked: 'ya29***',
      keyCount: 1,
      supportsOpenAi: false,
      supportsAnthropic: false,
      supportsResponses: false,
      isEnabled: true,
      createdAt: '2026-01-01T00:00:00Z'
    }

    const visibleSite: SiteListItem = {
      ...baseSite,
      id: 'visible-1',
      name: 'AntigravityDemo',
      protocolType: 'Gemini'
    }
    const managedUnique: SiteListItem = {
      ...baseSite,
      id: 'managed-1',
      name: 'AntigravityDemo',
      protocolType: 'Gemini'
    }
    const managedDupA: SiteListItem = {
      ...baseSite,
      id: 'managed-dup-1',
      name: 'SharedName',
      protocolType: 'Gemini'
    }
    const managedDupB: SiteListItem = {
      ...baseSite,
      id: 'managed-dup-2',
      name: 'SharedName',
      protocolType: 'Gemini'
    }
    const managedCodex: SiteListItem = {
      ...baseSite,
      id: 'managed-codex',
      name: 'OtherCodex',
      protocolType: 'Codex',
      supportsResponses: true
    }

    const mapping = resolveAntigravitySiteIds(
      [
        { id: 'acc-1', displayName: 'AntigravityDemo', email: 'a@example.test' },
        { id: 'acc-2', displayName: 'SharedName', email: 'b@example.test' },
        { id: 'acc-3', displayName: 'Unknown', email: 'c@example.test' }
      ],
      [visibleSite, managedUnique, managedDupA, managedDupB, managedCodex],
      [visibleSite]
    )

    expect(mapping).toEqual({
      'acc-1': 'managed-1',
      'acc-2': null,
      'acc-3': null
    })
  })

  it('maps usage summary and filters model breakdown from analytics or log fallback to Google models only', () => {
    expect(toAntigravityRangeStats({
      totalRequests: 25,
      failedRequests: 2,
      successRate: 92,
      totalTokens: 154_000,
      totalCostUsd: 0.4123,
      maxDurationMs: 4200
    })).toEqual({
      totalRequests: 25,
      failedRequests: 2,
      successRequests: 23,
      successRate: 92,
      totalTokens: 154_000,
      totalCostUsd: 0.4123,
      maxDurationMs: 4200
    })

    const dashboard = {
      modelDistribution: [
        { key: 'claude-sonnet-4-5', label: 'claude-sonnet-4-5', requestCount: 10, successCount: 10, failedCount: 0, totalTokens: 80_000, totalCostUsd: 0.3 },
        { key: 'gemini-2.5-pro', label: 'gemini-2.5-pro', requestCount: 12, successCount: 11, failedCount: 1, totalTokens: 90_000, totalCostUsd: 0.25, averageTotalDurationMs: 1850 }
      ]
    } as unknown as AnalyticsDashboard

    expect(buildAntigravityModelsFromAnalytics(dashboard, true)).toEqual({
      omittedNonGoogleCount: 1,
      models: [
        {
          model: 'gemini-2.5-pro',
          requests: 12,
          successRequests: 11,
          failedRequests: 1,
          totalTokens: 90_000,
          totalCostUsd: 0.25,
          averageDurationMs: 1850
        }
      ]
    })

    const logs = [
      { attemptedModel: 'claude-opus-4-6', requestModel: 'claude-opus-4-6', status: 'success', totalTokens: 1000, costUsd: 0.05, totalDurationMs: 500 },
      { attemptedModel: 'gemini-2.5-flash', requestModel: 'gemini-2.5-flash', status: 'success', totalTokens: 4000, costUsd: 0.01, totalDurationMs: 400 },
      { attemptedModel: 'gemini-2.5-flash', requestModel: 'gemini-2.5-flash', status: 'fail', totalTokens: 500, costUsd: 0.002, totalDurationMs: 200 }
    ] as unknown as UsageLogItem[]

    expect(buildAntigravityModelsFromLogs(logs, true)).toEqual({
      omittedNonGoogleCount: 1,
      models: [
        {
          model: 'gemini-2.5-flash',
          requests: 2,
          successRequests: 1,
          failedRequests: 1,
          totalTokens: 4500,
          totalCostUsd: 0.012,
          averageDurationMs: 300
        }
      ]
    })
  })
})
