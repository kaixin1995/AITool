import { describe, expect, it } from 'vitest'
import type { AiAssistantTargetOption, SystemSettings } from '@/api/system'
import {
  AI_REASONING_EFFORT_OPTIONS,
  buildAiTargetGroupFilterOptions,
  buildFilteredAiTargetSelectOptions,
  buildSettingsSectionPayload,
  countAiTargetsByKind,
  findSelectedAiTarget,
  isSettingsSectionDirty,
  isStaleAiTargetValue,
  makeAiTargetGroupKey,
  normalizeAiReasoningEffortForSave,
  resolveSettingsTabFromHash,
  validateSystemSettingsNumbers
} from './systemSettingsState'

describe('系统设置数值校验', () => {
  it('拒绝空值和非整数，避免向后端 int 字段提交 null', () => {
    expect(validateSystemSettingsNumbers({ proxyRetryCount: null })).toContain('代理重试次数')
    expect(validateSystemSettingsNumbers({ proxyRetryCount: 1.5 })).toContain('代理重试次数')
  })

  it('接受后端允许的无上限整数', () => {
    expect(validateSystemSettingsNumbers({
      proxyRetryCount: 8,
      detectionRetryCount: 8,
      detectionConcurrency: 50,
      usageLogRetentionDays: 730,
      oauthQuotaMaxCacheHours: 168
    })).toBeNull()
  })
})

describe('AI 助手号池/单号筛选纯函数', () => {
  const sampleTargets: AiAssistantTargetOption[] = [
    {
      value: 'pool:p1:gpt-5.2-codex',
      kind: 'pool',
      groupId: 'p1',
      groupName: 'Codex Team 号池',
      modelName: 'gpt-5.2-codex',
      label: 'Codex Team 号池 / gpt-5.2-codex',
      memberCount: 3
    },
    {
      value: 'map-1',
      kind: 'single',
      groupId: 's1',
      groupName: 'symboldong@gmail.com (team)',
      modelName: 'gpt-5.2-codex',
      label: 'symboldong@gmail.com (team) / gpt-5.2-codex',
      memberCount: 1
    },
    {
      value: 'map-2',
      kind: 'single',
      groupId: 's2',
      groupName: 'dongshengbo1990@gmail.com (team)',
      modelName: 'gpt-6.1-sol',
      label: 'dongshengbo1990@gmail.com (team) / gpt-6.1-sol',
      memberCount: 1
    }
  ]

  it('准确统计号池与单号数量并生成归属筛选下拉', () => {
    expect(countAiTargetsByKind(sampleTargets)).toEqual({ all: 3, pool: 1, single: 2 })
    const singleGroups = buildAiTargetGroupFilterOptions(sampleTargets, 'single')
    expect(singleGroups).toHaveLength(2)
    const allGroups = buildAiTargetGroupFilterOptions(sampleTargets, 'all')
    expect(allGroups).toHaveLength(2)
  })

  it('按号池或具体单号筛选，且切换筛选时保留当前有效已选项不回退为裸 ID', () => {
    const onlyPool = buildFilteredAiTargetSelectOptions(sampleTargets, 'pool', null, null)
    expect(onlyPool).toHaveLength(1)
    expect(onlyPool[0]).toMatchObject({ value: 'pool:p1:gpt-5.2-codex' })

    const s1Key = makeAiTargetGroupKey('single', 's1', 'symboldong@gmail.com (team)')
    const onlyS1WithPoolSelected = buildFilteredAiTargetSelectOptions(
      sampleTargets,
      'single',
      s1Key,
      'pool:p1:gpt-5.2-codex'
    )
    expect(onlyS1WithPoolSelected).toHaveLength(2)
    expect(onlyS1WithPoolSelected[0]).toMatchObject({ type: 'group', key: 'group-current-selected' })
    expect(onlyS1WithPoolSelected[1]).toMatchObject({ value: 'map-1' })
  })

  it('准确识别已失效的孤立 GUID', () => {
    expect(findSelectedAiTarget(sampleTargets, 'MAP-1')?.value).toBe('map-1')
    expect(isStaleAiTargetValue(sampleTargets, 'cbc5815b-81f2-4ff9-afa6-a5331e0389ec', true)).toBe(true)
    expect(isStaleAiTargetValue(sampleTargets, 'pool:p1:gpt-5.2-codex', true)).toBe(false)
    expect(isStaleAiTargetValue(sampleTargets, null, true)).toBe(false)
  })

  it('提供完整 8 档思考等级选项并正确归一化保存值', () => {
    expect(AI_REASONING_EFFORT_OPTIONS.map((o) => o.value)).toEqual([
      '',
      'none',
      'minimal',
      'low',
      'medium',
      'high',
      'xhigh',
      'max',
      'ultra'
    ])
    expect(normalizeAiReasoningEffortForSave(null)).toBe('')
    expect(normalizeAiReasoningEffortForSave('default')).toBe('')
    expect(normalizeAiReasoningEffortForSave(' Medium ')).toBe('medium')
  })
})

describe('系统设置页签路由与分块独立保存', () => {
  const baseSettings: SystemSettings = {
    proxyRequestTimeoutSeconds: 60,
    proxyStreamIdleTimeoutSeconds: 0,
    proxyRetryCount: 1,
    rateLimitRetryCount: 0,
    detectionRequestTimeoutSeconds: 60,
    detectionRetryCount: 0,
    detectionConcurrency: 1,
    circuitBreakerFailureThreshold: 5,
    circuitBreakerRecoveryMinutes: 2,
    usageLogRetentionDays: 7,
    usageLogAutoCleanupEnabled: true,
    developerFeaturesEnabled: false,
    developerTraceEnabled: true,
    developerFailureDumpEnabled: true,
    developerSimulatorEnabled: true,
    developerProtocolDiagnosticsEnabled: true,
    developerSqlMigrationsEnabled: true,
    developerProxyProfilesEnabled: false,
    concurrencyMode: 0,
    concurrencyQueueTimeoutSeconds: 120,
    routeQuotaOrderingEnabled: false,
    sessionAffinityEnabled: false,
    tieredRouteCooldownEnabled: false,
    strictClientErrorFallbackEnabled: false,
    streamHeadBufferEnabled: false,
    oauthFeaturesEnabled: false,
    oauthInspectionEnabled: false,
    oauthInspectionIntervalSeconds: 1800,
    oauthQuotaMaxCacheHours: 6,
    oauthAutoDisableThresholdPercent: 95,
    oauthInspectionCacheEnabled: false,
    codexWeeklyAnchorEnabled: false,
    responsesUnknownItemPolicy: 'warn',
    defaultAiTargetMappingId: null,
    defaultAiReasoningEffort: '',
    lastUsageLogPrunedAt: null,
    lastUsageLogPrunedCount: 0
  }

  it('正确解析 URL hash/query 到对应设置页签', () => {
    expect(resolveSettingsTabFromHash('#ai-assistant')).toBe('ai-assistant')
    expect(resolveSettingsTabFromHash('#oauth')).toBe('detection-oauth')
    expect(resolveSettingsTabFromHash('#features')).toBe('features')
    expect(resolveSettingsTabFromHash('#logs')).toBe('logs')
    expect(resolveSettingsTabFromHash('#security')).toBe('security')
    expect(resolveSettingsTabFromHash('#unknown')).toBe('proxy')
  })

  it('局部构建提交载荷仅包含当前区块字段，避免误保存其他页签草稿', () => {
    const edited: SystemSettings = {
      ...baseSettings,
      proxyRetryCount: 9, // 代理页签未保存的草稿
      defaultAiTargetMappingId: null,
      defaultAiReasoningEffort: 'low'
    }
    const aiPayload = buildSettingsSectionPayload('aiAssistant', edited)
    expect(Object.keys(aiPayload).sort()).toEqual(['defaultAiReasoningEffort', 'defaultAiTargetMappingId'])
    expect(aiPayload.defaultAiTargetMappingId).toBe('00000000-0000-0000-0000-000000000000')
    expect(aiPayload.defaultAiReasoningEffort).toBe('low')
    expect(aiPayload).not.toHaveProperty('proxyRetryCount')
  })

  it('按区块独立检测脏状态，各区块互不干扰', () => {
    const edited: SystemSettings = { ...baseSettings, usageLogRetentionDays: 30 }
    expect(isSettingsSectionDirty('logs', edited, baseSettings)).toBe(true)
    expect(isSettingsSectionDirty('proxy', edited, baseSettings)).toBe(false)
    expect(isSettingsSectionDirty('aiAssistant', edited, baseSettings)).toBe(false)
  })

  it('OAuth 区块包含 Codex 周刷新时间自动固定开关并正确检测脏状态', () => {
    const edited: SystemSettings = { ...baseSettings, codexWeeklyAnchorEnabled: true }
    expect(isSettingsSectionDirty('oauth', edited, baseSettings)).toBe(true)
    const oauthPayload = buildSettingsSectionPayload('oauth', edited)
    expect(oauthPayload.codexWeeklyAnchorEnabled).toBe(true)
    expect(oauthPayload).not.toHaveProperty('proxyRetryCount')
  })
})
