import type { ModelListItem } from '@/api/models'

export interface BatchDeletePreviewSummary {
  totalCount: number
  linkedCount: number
  unlinkedCount: number
  previewNames: string[]
  remainingCount: number
}

/**
 * 筛出当前无任何启用站点关联的模型（siteCount === 0）。
 */
export function getUnlinkedModels(models: ModelListItem[]): ModelListItem[] {
  return models.filter((model) => (model.siteCount ?? 0) === 0)
}

/**
 * 切换某组（厂商或当前筛选）模型 ID 的勾选状态，保持顺序与去重。
 */
export function toggleGroupModelIds(
  selectedIds: string[],
  groupModelIds: string[],
  checked: boolean
): string[] {
  const groupSet = new Set(groupModelIds)
  if (checked) {
    const merged = new Set(selectedIds)
    for (const id of groupModelIds) {
      merged.add(id)
    }
    return Array.from(merged)
  }
  return selectedIds.filter((id) => !groupSet.has(id))
}

/**
 * 计算某组模型的全选 / 半选状态。
 */
export function getGroupSelectionState(
  selectedIds: string[],
  groupModelIds: string[]
): { allSelected: boolean; indeterminate: boolean } {
  if (groupModelIds.length === 0) {
    return { allSelected: false, indeterminate: false }
  }
  const selectedSet = new Set(selectedIds)
  let hit = 0
  for (const id of groupModelIds) {
    if (selectedSet.has(id)) hit++
  }
  return {
    allSelected: hit === groupModelIds.length,
    indeterminate: hit > 0 && hit < groupModelIds.length
  }
}

/**
 * 生成批量删除二次确认弹窗所需的统计与预览模型名列表。
 */
export function summarizeBatchDeleteTargets(
  targets: ModelListItem[],
  maxPreview = 8
): BatchDeletePreviewSummary {
  const linkedCount = targets.filter((m) => (m.siteCount ?? 0) > 0).length
  const totalCount = targets.length
  const previewNames = targets.slice(0, maxPreview).map((m) => m.modelName)
  return {
    totalCount,
    linkedCount,
    unlinkedCount: totalCount - linkedCount,
    previewNames,
    remainingCount: Math.max(0, totalCount - previewNames.length)
  }
}
