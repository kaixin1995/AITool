import { describe, expect, it } from 'vitest'
import {
  ALL_MODELS_VALUE,
  computeJitterSeconds,
  formatDurationLabel,
  formatTargetOptionLabel,
  formatTaskIntervalBadge,
  formatTaskScheduleBadge,
  intervalPartsToSeconds,
  isTargetDisabled,
  maskSiteName,
  mergeUniqueMappingIds,
  normalizeDetectionTaskModelId,
  normalizeHHMMInput,
  platformCategoryKey,
  resolveTaskTargets,
  secondsToIntervalParts
} from './detectionTasksState'
import type { DetectionTaskItem } from '@/api/detectionTasks'

describe('Detection Tasks 页面状态', () => {
  it('把全部模型选项转换为后端可接受的 null', () => {
    expect(normalizeDetectionTaskModelId(ALL_MODELS_VALUE)).toBeNull()
    expect(normalizeDetectionTaskModelId('')).toBeNull()
    expect(normalizeDetectionTaskModelId('model-1')).toBe('model-1')
  })

  it('正确在秒数与时/分/秒之间往返转换（含 4 小时 45 分 = 17100s）', () => {
    expect(intervalPartsToSeconds({ hours: 4, minutes: 45, seconds: 0 })).toBe(17100)
    expect(secondsToIntervalParts(17100)).toEqual({ hours: 4, minutes: 45, seconds: 0 })
    expect(formatDurationLabel(17100)).toBe('4 小时 45 分钟')
    expect(formatDurationLabel(45)).toBe('45 秒')
  })

  it('长周期抖动自动封顶在 5 分钟（300 秒）以内并正确渲染三种调度模式标签', () => {
    expect(computeJitterSeconds(60)).toBe(12)
    expect(computeJitterSeconds(10)).toBe(3)
    expect(computeJitterSeconds(17100)).toBe(300)
    expect(formatTaskIntervalBadge(17100)).toBe('每 4 小时 45 分钟（抖动 ±5 分钟）')
    expect(formatTaskScheduleBadge(17100, { scheduleMode: 'interval', jitterMode: 'off' }, 0)).toBe('每 4 小时 45 分钟 · 精确触发')
    expect(formatTaskScheduleBadge(3600, { scheduleMode: 'daily', dailyTimes: ['07:30', '12:15'], weekdays: [1, 3, 5], jitterMode: 'off' }, 0))
      .toBe('周一、周三、周五 07:30 / 12:15 · 精确触发')
    expect(formatTaskScheduleBadge(3600, { scheduleMode: 'cron', cronExpr: '5 */5 * * *', jitterMode: 'custom', jitterSeconds: 120 }, 120))
      .toBe('Cron: 5 */5 * * * · 抖动 +2 分钟')
  })

  it('格式化匿名示例站点选项、脱敏显示、时间规范化与去重合并', () => {
    expect(formatTargetOptionLabel({
      siteName: 'demo-site-a',
      siteIsEnabled: true,
      managedSource: 'codex',
      remoteModelName: 'demo-model-1'
    })).toBe('demo-site-a（Codex） / demo-model-1')

    expect(formatTargetOptionLabel({
      siteName: 'demo-site-b',
      siteIsEnabled: false,
      mappingIsEnabled: false,
      modelIsEnabled: true,
      managedSource: 'codex',
      remoteModelName: 'demo-model-2'
    })).toBe('demo-site-b（Codex · 站点已禁用 · 映射已禁用） / demo-model-2')

    expect(isTargetDisabled({ siteIsEnabled: true, mappingIsEnabled: true, modelIsEnabled: true })).toBe(false)
    expect(isTargetDisabled({ siteIsEnabled: false, mappingIsEnabled: true, modelIsEnabled: true })).toBe(true)
    expect(isTargetDisabled({ siteIsEnabled: true, mappingIsEnabled: false, modelIsEnabled: true })).toBe(true)
    expect(isTargetDisabled({ siteIsEnabled: true, mappingIsEnabled: true, modelIsEnabled: false })).toBe(true)

    const idxMap = new Map<string, number>()
    expect(maskSiteName('demo-site-a', idxMap)).toBe('站点 #01')
    expect(maskSiteName('demo-site-b', idxMap)).toBe('站点 #02')
    expect(maskSiteName('DEMO-SITE-A', idxMap)).toBe('站点 #01')

    expect(platformCategoryKey('codex')).toBe('codex')
    expect(platformCategoryKey('')).toBe('custom')
    expect(normalizeHHMMInput('7:5')).toBe('07:05')
    expect(normalizeHHMMInput('25:00')).toBeNull()
    expect(mergeUniqueMappingIds(['id-1', 'id-2'], ['ID-2', 'id-3', ''])).toEqual(['id-1', 'id-2', 'id-3'])
  })

  it('同时兼容新版多选 targets 与旧版单选站点模型任务', () => {
    const legacyTask: DetectionTaskItem = {
      id: 't1',
      name: 'legacy-task',
      intervalSeconds: 300,
      isEnabled: true,
      siteModelMappingId: 'm1',
      siteName: 'demo-site-a',
      siteIsEnabled: true,
      remoteModelName: 'demo-model-1',
      modelLibraryItemId: null,
      modelName: null,
      createdAt: '',
      lastExecutionSummary: null,
      lastExecutionStatus: null,
      lastExecutionStartedAt: null,
      lastExecutionFinishedAt: null,
      executionHistory: []
    }
    expect(resolveTaskTargets(legacyTask)).toHaveLength(1)
    expect(resolveTaskTargets(legacyTask)[0].mappingId).toBe('m1')
  })
})
