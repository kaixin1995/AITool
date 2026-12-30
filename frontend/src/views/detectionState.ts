import type { DetectionModelGroup, DetectionModelOrderPrefs, ProbeResultItem } from '@/api/detection'

const DETECTION_MODEL_ORDER_STORAGE_KEY = 'aitool.detection.modelOrder.v1'

export type { DetectionModelOrderPrefs }

export function normalizeDetectionModelId(id: string): string {
  return id.trim().toLowerCase()
}

function uniqueStringIds(values: unknown): string[] {
  if (!Array.isArray(values)) return []
  const seen = new Set<string>()
  const result: string[] = []
  for (const item of values) {
    if (typeof item !== 'string') continue
    const trimmed = item.trim()
    if (!trimmed) continue
    const key = trimmed.toLowerCase()
    if (seen.has(key)) continue
    seen.add(key)
    result.push(trimmed)
  }
  return result
}

export function normalizeDetectionModelOrderPrefs(
  raw: Partial<DetectionModelOrderPrefs> | null | undefined
): DetectionModelOrderPrefs {
  const pinnedIds = uniqueStringIds(raw?.pinnedIds)
  const pinnedSet = new Set(pinnedIds.map(normalizeDetectionModelId))
  const orderIds = uniqueStringIds(raw?.orderIds).filter(id => !pinnedSet.has(normalizeDetectionModelId(id)))
  return { pinnedIds, orderIds }
}

export function hasDetectionModelOrderPrefs(prefs: DetectionModelOrderPrefs): boolean {
  return prefs.pinnedIds.length > 0 || prefs.orderIds.length > 0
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
    return normalizeDetectionModelOrderPrefs(parsed)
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
    const normalized = normalizeDetectionModelOrderPrefs(prefs)
    if (!hasDetectionModelOrderPrefs(normalized)) {
      storage.removeItem(DETECTION_MODEL_ORDER_STORAGE_KEY)
      return
    }
    storage.setItem(DETECTION_MODEL_ORDER_STORAGE_KEY, JSON.stringify(normalized))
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

  const pinnedRank = new Map(prefs.pinnedIds.map((id, idx) => [normalizeDetectionModelId(id), idx]))
  const orderRank = new Map(prefs.orderIds.map((id, idx) => [normalizeDetectionModelId(id), idx]))
  const pinned: Array<{ group: DetectionModelGroup; rank: number; orig: number }> = []
  const unpinned: Array<{ group: DetectionModelGroup; rank: number; orig: number }> = []

  groups.forEach((group, orig) => {
    const key = normalizeDetectionModelId(group.modelLibraryItemId)
    const pRank = pinnedRank.get(key)
    if (pRank !== undefined) {
      pinned.push({ group, rank: pRank, orig })
    } else {
      const oRank = orderRank.get(key)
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
  const pinnedSet = new Set(prefs.pinnedIds.map(normalizeDetectionModelId))
  return {
    pinnedSet,
    pinnedIds: sorted.filter(g => pinnedSet.has(normalizeDetectionModelId(g.modelLibraryItemId))).map(g => g.modelLibraryItemId),
    unpinnedIds: sorted.filter(g => !pinnedSet.has(normalizeDetectionModelId(g.modelLibraryItemId))).map(g => g.modelLibraryItemId)
  }
}

function findMoveTargetIndex(
  list: string[],
  modelId: string,
  delta: -1 | 1,
  visibleModelIds?: string[]
): { currentIndex: number; targetIndex: number } | null {
  const targetKey = normalizeDetectionModelId(modelId)
  const currentIndex = list.findIndex(id => normalizeDetectionModelId(id) === targetKey)
  if (currentIndex < 0) return null

  let targetIndex = currentIndex + delta
  if (visibleModelIds) {
    const visibleSet = new Set(visibleModelIds.map(normalizeDetectionModelId))
    while (targetIndex >= 0 && targetIndex < list.length && !visibleSet.has(normalizeDetectionModelId(list[targetIndex]))) {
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
  const list = pinnedSet.has(normalizeDetectionModelId(modelId)) ? pinnedIds : unpinnedIds
  return findMoveTargetIndex(list, modelId, delta, visibleModelIds) !== null
}

export function togglePinDetectionModel(
  groups: DetectionModelGroup[],
  prefs: DetectionModelOrderPrefs,
  modelId: string
): DetectionModelOrderPrefs {
  const { pinnedSet, pinnedIds, unpinnedIds } = partitionModelIds(groups, prefs)
  const key = normalizeDetectionModelId(modelId)
  const canonicalId =
    groups.find(g => normalizeDetectionModelId(g.modelLibraryItemId) === key)?.modelLibraryItemId ?? modelId
  if (pinnedSet.has(key)) {
    return {
      pinnedIds: pinnedIds.filter(id => normalizeDetectionModelId(id) !== key),
      orderIds: [canonicalId, ...unpinnedIds.filter(id => normalizeDetectionModelId(id) !== key)]
    }
  }

  return {
    pinnedIds: [canonicalId, ...pinnedIds.filter(id => normalizeDetectionModelId(id) !== key)],
    orderIds: unpinnedIds.filter(id => normalizeDetectionModelId(id) !== key)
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
  const inPinned = pinnedSet.has(normalizeDetectionModelId(modelId))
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
  const dragKey = normalizeDetectionModelId(draggedId)
  const targetKey = normalizeDetectionModelId(targetId)
  if (!dragKey || !targetKey || dragKey === targetKey) return prefs
  const { pinnedSet, pinnedIds, unpinnedIds } = partitionModelIds(groups, prefs)
  const draggedInPinned = pinnedSet.has(dragKey)
  if (draggedInPinned !== pinnedSet.has(targetKey)) return prefs

  const list = [...(draggedInPinned ? pinnedIds : unpinnedIds)]
  const fromIdx = list.findIndex(id => normalizeDetectionModelId(id) === dragKey)
  const toIdx = list.findIndex(id => normalizeDetectionModelId(id) === targetKey)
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
