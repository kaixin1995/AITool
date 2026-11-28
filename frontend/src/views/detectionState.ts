import type { DetectionModelGroup, ProbeResultItem } from '@/api/detection'

const DETECTION_MODEL_ORDER_STORAGE_KEY = 'aitool.detection.modelOrder.v1'

export interface DetectionModelOrderPrefs {
  pinnedIds: string[]
  orderIds: string[]
}

function uniqueStringIds(values: unknown): string[] {
  if (!Array.isArray(values)) return []
  const seen = new Set<string>()
  const result: string[] = []
  for (const item of values) {
    if (typeof item !== 'string' || !item || seen.has(item)) continue
    seen.add(item)
    result.push(item)
  }
  return result
}

function getDefaultStorage(): Pick<Storage, 'getItem' | 'setItem' | 'removeItem'> | null {
  try {
    return typeof localStorage !== 'undefined' ? localStorage : null
  } catch {
    return null
  }
}

export function loadDetectionModelOrderPrefs(
  storage: Pick<Storage, 'getItem'> | null = getDefaultStorage()
): DetectionModelOrderPrefs {
  if (!storage) return { pinnedIds: [], orderIds: [] }
  try {
    const raw = storage.getItem(DETECTION_MODEL_ORDER_STORAGE_KEY)
    if (!raw) return { pinnedIds: [], orderIds: [] }
    const parsed = JSON.parse(raw) as Partial<DetectionModelOrderPrefs> | null
    const pinnedIds = uniqueStringIds(parsed?.pinnedIds)
    const pinnedSet = new Set(pinnedIds)
    const orderIds = uniqueStringIds(parsed?.orderIds).filter(id => !pinnedSet.has(id))
    return { pinnedIds, orderIds }
  } catch {
    return { pinnedIds: [], orderIds: [] }
  }
}

export function saveDetectionModelOrderPrefs(
  prefs: DetectionModelOrderPrefs,
  storage: Pick<Storage, 'setItem' | 'removeItem'> | null = getDefaultStorage()
): void {
  if (!storage) return
  try {
    if (prefs.pinnedIds.length === 0 && prefs.orderIds.length === 0) {
      storage.removeItem(DETECTION_MODEL_ORDER_STORAGE_KEY)
      return
    }
    storage.setItem(DETECTION_MODEL_ORDER_STORAGE_KEY, JSON.stringify({
      pinnedIds: uniqueStringIds(prefs.pinnedIds),
      orderIds: uniqueStringIds(prefs.orderIds)
    }))
  } catch {
    // 隐私模式或存储配额受限时忽略持久化错误，不阻断页面交互。
  }
}

export function sortDetectionModelGroups(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs
): DetectionModelGroup[] {
  if (groups.length <= 1 || (prefs.pinnedIds.length === 0 && prefs.orderIds.length === 0)) {
    return groups
  }

  const pinnedRank = new Map(prefs.pinnedIds.map((id, idx) => [id, idx]))
  const orderRank = new Map(prefs.orderIds.map((id, idx) => [id, idx]))
  const pinned: Array<{ group: DetectionModelGroup; rank: number; orig: number }> = []
  const unpinned: Array<{ group: DetectionModelGroup; rank: number; orig: number }> = []

  groups.forEach((group, orig) => {
    const pRank = pinnedRank.get(group.modelLibraryItemId)
    if (pRank !== undefined) {
      pinned.push({ group, rank: pRank, orig })
    } else {
      const oRank = orderRank.get(group.modelLibraryItemId)
      unpinned.push({
        group,
        rank: oRank !== undefined ? oRank : Number.MAX_SAFE_INTEGER,
        orig
      })
    }
  })

  pinned.sort((a, b) => a.rank - b.rank || a.orig - b.orig)
  unpinned.sort((a, b) => a.rank - b.rank || a.orig - b.orig)
  return [...pinned.map(x => x.group), ...unpinned.map(x => x.group)]
}

function partitionModelIds(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs
): { pinnedSet: Set<string>; pinnedIds: string[]; unpinnedIds: string[] } {
  const sorted = sortDetectionModelGroups(groups, prefs)
  const pinnedSet = new Set(prefs.pinnedIds)
  return {
    pinnedSet,
    pinnedIds: sorted.filter(g => pinnedSet.has(g.modelLibraryItemId)).map(g => g.modelLibraryItemId),
    unpinnedIds: sorted.filter(g => !pinnedSet.has(g.modelLibraryItemId)).map(g => g.modelLibraryItemId)
  }
}

function findMoveTargetIndex(
  list: string[],
  modelId: string,
  delta: -1 | 1,
  visibleModelIds?: string[]
): { currentIndex: number; targetIndex: number } | null {
  const currentIndex = list.indexOf(modelId)
  if (currentIndex < 0) return null

  let targetIndex = currentIndex + delta
  if (visibleModelIds) {
    const visibleSet = new Set(visibleModelIds)
    while (targetIndex >= 0 && targetIndex < list.length && !visibleSet.has(list[targetIndex])) {
      targetIndex += delta
    }
  }
  if (targetIndex < 0 || targetIndex >= list.length) return null
  return { currentIndex, targetIndex }
}

export function canMoveDetectionModel(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs,
  modelId: string,
  delta: -1 | 1,
  visibleModelIds?: string[]
): boolean {
  const { pinnedSet, pinnedIds, unpinnedIds } = partitionModelIds(groups, prefs)
  const list = pinnedSet.has(modelId) ? pinnedIds : unpinnedIds
  return findMoveTargetIndex(list, modelId, delta, visibleModelIds) !== null
}

export function togglePinDetectionModel(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs,
  modelId: string
): DetectionModelOrderPrefs {
  const { pinnedSet, pinnedIds, unpinnedIds } = partitionModelIds(groups, prefs)
  if (pinnedSet.has(modelId)) {
    return {
      pinnedIds: pinnedIds.filter(id => id !== modelId),
      orderIds: [modelId, ...unpinnedIds.filter(id => id !== modelId)]
    }
  }

  return {
    pinnedIds: [modelId, ...pinnedIds.filter(id => id !== modelId)],
    orderIds: unpinnedIds.filter(id => id !== modelId)
  }
}

export function moveDetectionModel(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs,
  modelId: string,
  delta: -1 | 1,
  visibleModelIds?: string[]
): DetectionModelOrderPrefs {
  const { pinnedSet, pinnedIds, unpinnedIds } = partitionModelIds(groups, prefs)
  const inPinned = pinnedSet.has(modelId)
  const list = [...(inPinned ? pinnedIds : unpinnedIds)]
  const indices = findMoveTargetIndex(list, modelId, delta, visibleModelIds)
  if (!indices) return prefs

  const [moved] = list.splice(indices.currentIndex, 1)
  list.splice(indices.targetIndex, 0, moved)

  return inPinned
    ? { pinnedIds: list, orderIds: unpinnedIds }
    : { pinnedIds, orderIds: list }
}

export function reorderDetectionModelToTarget(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs,
  draggedId: string,
  targetId: string
): DetectionModelOrderPrefs {
  if (!draggedId || !targetId || draggedId === targetId) return prefs
  const { pinnedSet, pinnedIds, unpinnedIds } = partitionModelIds(groups, prefs)
  const draggedInPinned = pinnedSet.has(draggedId)
  if (draggedInPinned !== pinnedSet.has(targetId)) return prefs

  const list = [...(draggedInPinned ? pinnedIds : unpinnedIds)]
  const fromIdx = list.indexOf(draggedId)
  const toIdx = list.indexOf(targetId)
  if (fromIdx < 0 || toIdx < 0) return prefs

  const [moved] = list.splice(fromIdx, 1)
  list.splice(toIdx, 0, moved)

  return draggedInPinned
    ? { pinnedIds: list, orderIds: unpinnedIds }
    : { pinnedIds, orderIds: list }
}

export function applyDetectionProbeResult(
  groups: DetectionModelGroup[],
  result: ProbeResultItem,
  checkedAt = new Date().toISOString()
): boolean {
  for (const group of groups) {
    const site = group.sites.find(item => item.mappingId === result.mappingId)
    if (!site) continue

    site.lastStatus = result.status
    site.lastCheckedAt = checkedAt
    site.lastDurationMs = result.durationMs
    return true
  }
  return false
}

export function shouldRetryDetectionProgress(error: unknown): boolean {
  return !(typeof error === 'object'
    && error !== null
    && 'status' in error
    && error.status === 404)
}

export function formatDetectionDateTime(value: string | null): string {
  if (!value) return '-'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return '-'

  const pad = (part: number) => String(part).padStart(2, '0')
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`
}
