import { describe, expect, it } from 'vitest'
import type { DetectionModelGroup } from '@/api/detection'
import {
  applyDetectionProbeResult,
  canMoveDetectionModel,
  formatDetectionDateTime,
  loadDetectionModelOrderPrefs,
  moveDetectionModel,
  reorderDetectionModelToTarget,
  saveDetectionModelOrderPrefs,
  shouldRetryDetectionProgress,
  sortDetectionModelGroups,
  togglePinDetectionModel
} from './detectionState'

function createGroups(): DetectionModelGroup[] {
  return [{
    modelLibraryItemId: 'model-1',
    modelName: 'gpt-test',
    displayName: 'GPT Test',
    sites: [{
      mappingId: 'mapping-1',
      siteName: '站点一',
      siteIsEnabled: false,
      remoteModelName: 'remote-model',
      lastStatus: 'fail',
      lastCheckedAt: null,
      lastDurationMs: 20
    }]
  }]
}

function createMultiGroups(): DetectionModelGroup[] {
  return [
    { modelLibraryItemId: 'm1', modelName: 'alpha', displayName: 'alpha', sites: [] },
    { modelLibraryItemId: 'm2', modelName: 'beta', displayName: 'beta', sites: [] },
    { modelLibraryItemId: 'm3', modelName: 'gamma', displayName: 'gamma', sites: [] },
    { modelLibraryItemId: 'm4', modelName: 'delta', displayName: 'delta', sites: [] }
  ]
}

describe('Detection 页面状态', () => {
  it('支持自定义置顶、同组上移下移、跨过隐藏项移动与拖拽重排', () => {
    const groups = createMultiGroups()
    let prefs = { pinnedIds: [] as string[], orderIds: [] as string[] }

    // 置顶 m3 后立即排到第一位
    prefs = togglePinDetectionModel(groups, prefs, 'm3')
    expect(sortDetectionModelGroups(groups, prefs).map(g => g.modelLibraryItemId))
      .toEqual(['m3', 'm1', 'm2', 'm4'])

    // 再置顶 m4，m4 到首位，m3 仍在未置顶项之前
    prefs = togglePinDetectionModel(groups, prefs, 'm4')
    expect(sortDetectionModelGroups(groups, prefs).map(g => g.modelLibraryItemId))
      .toEqual(['m4', 'm3', 'm1', 'm2'])

    // 置顶分组内可上移下移；普通分组不会跨入置顶区
    expect(canMoveDetectionModel(groups, prefs, 'm4', -1)).toBe(false)
    expect(canMoveDetectionModel(groups, prefs, 'm3', -1)).toBe(true)
    expect(canMoveDetectionModel(groups, prefs, 'm1', -1)).toBe(false)

    prefs = moveDetectionModel(groups, prefs, 'm3', -1)
    expect(sortDetectionModelGroups(groups, prefs).map(g => g.modelLibraryItemId))
      .toEqual(['m3', 'm4', 'm1', 'm2'])

    // 普通分组内拖拽与上移
    prefs = reorderDetectionModelToTarget(groups, prefs, 'm2', 'm1')
    expect(sortDetectionModelGroups(groups, prefs).map(g => g.modelLibraryItemId))
      .toEqual(['m3', 'm4', 'm2', 'm1'])

    // 筛选场景下移动应跨过被过滤隐藏的项
    prefs = togglePinDetectionModel(groups, prefs, 'm3') // unpin m3 -> ['m4', 'm3', 'm2', 'm1']
    prefs = moveDetectionModel(groups, prefs, 'm1', -1, ['m4', 'm3', 'm1'])
    expect(sortDetectionModelGroups(groups, prefs).map(g => g.modelLibraryItemId))
      .toEqual(['m4', 'm1', 'm3', 'm2'])

    // 跨置顶边界拖拽不改变分组归属
    const unchanged = reorderDetectionModelToTarget(groups, prefs, 'm2', 'm4')
    expect(unchanged).toEqual(prefs)
  })

  it('在 localStorage 读写、损坏数据及新删模型变化时安全持久化并兼容降级', () => {
    const store = new Map<string, string>()
    const mockStorage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => { store.set(k, v) },
      removeItem: (k: string) => { store.delete(k) }
    }

    saveDetectionModelOrderPrefs({ pinnedIds: ['m3', 'm3'], orderIds: ['m2', 'm3', 'm1'] }, mockStorage)
    expect(loadDetectionModelOrderPrefs(mockStorage)).toEqual({
      pinnedIds: ['m3'],
      orderIds: ['m2', 'm1']
    })

    // 后端新增模型 m5 且 m1 已移除时，置顶与已有顺序不丢且新模型附在普通列表末尾
    const updatedGroups: DetectionModelGroup[] = [
      { modelLibraryItemId: 'm2', modelName: 'beta', displayName: 'beta', sites: [] },
      { modelLibraryItemId: 'm3', modelName: 'gamma', displayName: 'gamma', sites: [] },
      { modelLibraryItemId: 'm5', modelName: 'epsilon', displayName: 'epsilon', sites: [] }
    ]
    expect(sortDetectionModelGroups(updatedGroups, loadDetectionModelOrderPrefs(mockStorage)).map(g => g.modelLibraryItemId))
      .toEqual(['m3', 'm2', 'm5'])

    // 空偏好会清理 key；损坏 JSON 回退为空偏好
    saveDetectionModelOrderPrefs({ pinnedIds: [], orderIds: [] }, mockStorage)
    expect(store.size).toBe(0)
    store.set('aitool.detection.modelOrder.v1', '{invalid-json')
    expect(loadDetectionModelOrderPrefs(mockStorage)).toEqual({ pinnedIds: [], orderIds: [] })
  })

  it('置顶与排序匹配忽略 GUID 大小写差异', () => {
    const groups = createMultiGroups()
    const prefs = { pinnedIds: ['M3'], orderIds: ['M4', 'm3', 'M2'] }
    expect(sortDetectionModelGroups(groups, prefs).map(g => g.modelLibraryItemId))
      .toEqual(['m3', 'm4', 'm2', 'm1'])
    const unpinned = togglePinDetectionModel(groups, prefs, 'm3')
    expect(unpinned.pinnedIds).toEqual([])
    expect(unpinned.orderIds[0]).toBe('m3')
  })
  it('使用检测结果即时更新对应站点状态和耗时', () => {
    const groups = createGroups()

    const updated = applyDetectionProbeResult(groups, {
      mappingId: 'mapping-1',
      siteName: '站点一',
      remoteModelName: 'remote-model',
      status: 'success',
      durationMs: 0,
      error: null
    }, '2026-07-30T10:20:30.000Z')

    expect(updated).toBe(true)
    expect(groups[0].sites[0]).toMatchObject({
      lastStatus: 'success',
      lastDurationMs: 0,
      siteIsEnabled: false,
      lastCheckedAt: '2026-07-30T10:20:30.000Z'
    })
  })

  it('把检测时间格式化为固定的年月日时分秒', () => {
    const value = new Date(2026, 6, 30, 8, 9, 5).toISOString()
    expect(formatDetectionDateTime(value)).toBe('2026-07-30 08:09:05')
    expect(formatDetectionDateTime(null)).toBe('-')
  })

  it('任务已过期时停止轮询，临时错误继续重试', () => {
    expect(shouldRetryDetectionProgress({ status: 404 })).toBe(false)
    expect(shouldRetryDetectionProgress({ status: 503 })).toBe(true)
    expect(shouldRetryDetectionProgress(new Error('网络错误'))).toBe(true)
  })
})
