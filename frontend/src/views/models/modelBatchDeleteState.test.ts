import { describe, expect, it } from 'vitest'
import type { ModelListItem } from '@/api/models'
import {
  getGroupSelectionState,
  getUnlinkedModels,
  summarizeBatchDeleteTargets,
  toggleGroupModelIds
} from './modelBatchDeleteState'

function makeModel(id: string, modelName: string, siteCount: number): ModelListItem {
  return {
    id,
    modelName,
    displayName: modelName,
    isEnabled: true,
    overrideReasoningEffort: '',
    compatibilityProfileId: null,
    siteCount
  }
}

describe('modelBatchDeleteState 模型批量一键删除纯函数', () => {
  const models = [
    makeModel('m1', 'gpt-5.6-luna', 0),
    makeModel('m2', 'gpt-5.6-sol', 0),
    makeModel('m3', 'gpt-5.2-codex', 2),
    makeModel('m4', 'claude-sonnet-4-5', 1)
  ]

  it('准确筛出无关联站点模型（siteCount === 0）', () => {
    const unlinked = getUnlinkedModels(models)
    expect(unlinked.map((m) => m.id)).toEqual(['m1', 'm2'])
  })

  it('支持厂商分组全选、半选与反选而不影响其他分组已选项', () => {
    const afterSelect = toggleGroupModelIds(['m4'], ['m1', 'm2'], true)
    expect(afterSelect).toEqual(['m4', 'm1', 'm2'])
    expect(getGroupSelectionState(afterSelect, ['m1', 'm2'])).toEqual({
      allSelected: true,
      indeterminate: false
    })
    expect(getGroupSelectionState(['m1'], ['m1', 'm2'])).toEqual({
      allSelected: false,
      indeterminate: true
    })

    const afterUnselect = toggleGroupModelIds(afterSelect, ['m1', 'm2'], false)
    expect(afterUnselect).toEqual(['m4'])
  })

  it('生成批量删除预览统计（区分有关联与无关联并截断展示）', () => {
    const summary = summarizeBatchDeleteTargets(models, 2)
    expect(summary).toEqual({
      totalCount: 4,
      linkedCount: 2,
      unlinkedCount: 2,
      previewNames: ['gpt-5.6-luna', 'gpt-5.6-sol'],
      remainingCount: 2
    })
  })
})
