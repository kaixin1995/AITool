<script setup lang="ts">
import { usePine } from '@/composables/usePine'
import PineSummary from '@/components/PineSummary.vue'

import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NCard, NButton, NTag, NEmpty, NInput, NProgress, useMessage } from 'naive-ui'
import * as api from '@/api/detection'
import type { DetectionModelGroup, ProbeProgress } from '@/api/detection'
import PageHeader from '@/components/PageHeader.vue'
import {
  applyDetectionProbeResult,
  canMoveDetectionModel,
  formatDetectionDateTime,
  hasDetectionModelOrderPrefs,
  loadDetectionModelOrderPrefs,
  moveDetectionModel,
  normalizeDetectionModelId,
  normalizeDetectionModelOrderPrefs,
  reorderDetectionModelToTarget,
  saveDetectionModelOrderPrefs,
  shouldRetryDetectionProgress,
  sortDetectionModelGroups,
  togglePinDetectionModel,
  type DetectionModelOrderPrefs
} from './detectionState'

const pine = usePine()

interface DetectionProgressState extends ProbeProgress {
  successCount: number
  failedCount: number
}

const props = withDefaults(defineProps<{ embedded?: boolean }>(), { embedded: false })
const message = useMessage()
const loading = ref(false)
const groups = ref<DetectionModelGroup[]>([])
const modelKeyword = ref('')
const modelOrderPrefs = ref<DetectionModelOrderPrefs>(loadDetectionModelOrderPrefs())
const draggingModelId = ref<string | null>(null)
const dragOverModelId = ref<string | null>(null)
const probeProgress = ref<DetectionProgressState | null>(null)
const probingMappingIds = ref<Set<string>>(new Set())
const probingModelId = ref<string | null>(null)
const probingAll = ref(false)
let progressTimer: number | undefined
let orderSaveSeq = 0
let orderSaveInFlight = false
let pendingOrderSave: { seq: number; prefs: DetectionModelOrderPrefs; silent: boolean } | null = null
let hasMigratedLocalOrder = false

const pinnedModelIdSet = computed(
  () => new Set(modelOrderPrefs.value.pinnedIds.map(normalizeDetectionModelId))
)
const pinnedCount = computed(
  () => groups.value.filter(g => pinnedModelIdSet.value.has(normalizeDetectionModelId(g.modelLibraryItemId))).length
)
const hasCustomOrder = computed(
  () => modelOrderPrefs.value.pinnedIds.length > 0 || modelOrderPrefs.value.orderIds.length > 0
)

const orderedGroups = computed(() => sortDetectionModelGroups(groups.value, modelOrderPrefs.value))

const filteredGroups = computed(() => {
  const keyword = modelKeyword.value.trim().toLowerCase()
  if (!keyword) return orderedGroups.value
  return orderedGroups.value.filter(group =>
    `${group.displayName} ${group.modelName}`.toLowerCase().includes(keyword)
  )
})

const detectionTotals = computed(() => filteredGroups.value.reduce((totals, group) => {
  const { success, fail } = getGroupStatusSummary(group)
  totals.success += success
  totals.fail += fail
  totals.other += group.sites.length - success - fail
  return totals
}, { success: 0, fail: 0, other: 0 }))
const visibleModelIds = computed(() => filteredGroups.value.map(g => g.modelLibraryItemId))

function getGroupStatusSummary(group: DetectionModelGroup): { success: number; fail: number } {
  let success = 0
  let fail = 0
  for (const site of group.sites) {
    if (site.lastStatus === 'success') success += 1
    else if (site.lastStatus === 'fail') fail += 1
  }
  return { success, fail }
}

function getStatusDisplay(status: string): { label: string; kind: 'success' | 'danger' | 'neutral' } {
  if (status === 'success') return { label: '成功', kind: 'success' }
  if (status === 'fail') return { label: '失败', kind: 'danger' }
  if (!status || status === 'imported' || status === 'updated' || status === 'manual') {
    return { label: '待检测', kind: 'neutral' }
  }
  return { label: status, kind: 'neutral' }
}

async function flushOrderPrefsSave(): Promise<void> {
  if (orderSaveInFlight) return
  orderSaveInFlight = true
  try {
    while (pendingOrderSave) {
      const task = pendingOrderSave
      pendingOrderSave = null
      try {
        const saved = await api.saveDetectionOrderPrefsApi(task.prefs)
        if (task.seq === orderSaveSeq) {
          const normalized = normalizeDetectionModelOrderPrefs(saved)
          modelOrderPrefs.value = normalized
          saveDetectionModelOrderPrefs(normalized)
        }
      } catch (error) {
        if (!task.silent && task.seq === orderSaveSeq) {
          message.error(`保存模型置顶/排序失败：${(error as Error).message || '请稍后重试'}`)
        }
      }
    }
  } finally {
    orderSaveInFlight = false
  }
}

function enqueueOrderPrefsSave(prefs: DetectionModelOrderPrefs, silent = false): void {
  const normalized = normalizeDetectionModelOrderPrefs(prefs)
  orderSaveSeq += 1
  pendingOrderSave = { seq: orderSaveSeq, prefs: normalized, silent }
  void flushOrderPrefsSave()
}

function updateOrderPrefs(next: DetectionModelOrderPrefs): void {
  const normalized = normalizeDetectionModelOrderPrefs(next)
  modelOrderPrefs.value = normalized
  saveDetectionModelOrderPrefs(normalized)
  enqueueOrderPrefsSave(normalized)
}

function isPinned(modelId: string): boolean {
  return pinnedModelIdSet.value.has(normalizeDetectionModelId(modelId))
}

function handleTogglePin(modelId: string): void {
  updateOrderPrefs(togglePinDetectionModel(groups.value, modelOrderPrefs.value, modelId))
}

function canMove(modelId: string, delta: -1 | 1): boolean {
  return canMoveDetectionModel(groups.value, modelOrderPrefs.value, modelId, delta, visibleModelIds.value)
}

function handleMove(modelId: string, delta: -1 | 1): void {
  updateOrderPrefs(moveDetectionModel(groups.value, modelOrderPrefs.value, modelId, delta, visibleModelIds.value))
}

function handleResetOrder(): void {
  updateOrderPrefs({ pinnedIds: [], orderIds: [] })
  message.success('已恢复默认模型排序')
}

function onDragStart(event: DragEvent, modelId: string): void {
  draggingModelId.value = modelId
  dragOverModelId.value = null
  if (event.dataTransfer) {
    event.dataTransfer.effectAllowed = 'move'
    event.dataTransfer.setData('text/plain', modelId)
  }
}

function onDragOver(event: DragEvent, targetId: string): void {
  const draggedId = draggingModelId.value
  if (!draggedId || draggedId === targetId) return
  // 仅允许在相同分组内拖拽（已置顶 ↔ 已置顶，普通 ↔ 普通），置顶切换使用专属按钮。
  if (isPinned(draggedId) !== isPinned(targetId)) return
  event.preventDefault()
  dragOverModelId.value = targetId
}

function onDrop(targetId: string): void {
  const draggedId = draggingModelId.value
  dragOverModelId.value = null
  draggingModelId.value = null
  if (!draggedId || draggedId === targetId) return
  updateOrderPrefs(reorderDetectionModelToTarget(groups.value, modelOrderPrefs.value, draggedId, targetId))
}

function onDragEnd(): void {
  draggingModelId.value = null
  dragOverModelId.value = null
}

function formatDuration(durationMs: number | null): string {
  return durationMs != null ? `${durationMs} ms` : '-'
}

const progressPercent = computed(() => {
  if (!probeProgress.value || probeProgress.value.total === 0) return 0
  return Math.round(
    (probeProgress.value.completed / probeProgress.value.total) * 100
  )
})

const isBatchRunning = computed(() => probingAll.value || probingModelId.value !== null)
const hasSingleProbe = computed(() => probingMappingIds.value.size > 0)

async function load(): Promise<void> {
  loading.value = true
  const seqBeforeLoad = orderSaveSeq
  try {
    const response = await api.getDetectionMatrix()
    groups.value = response.modelGroups
    if (orderSaveSeq === seqBeforeLoad && response.orderPrefs) {
      const serverPrefs = normalizeDetectionModelOrderPrefs(response.orderPrefs)
      if (hasDetectionModelOrderPrefs(serverPrefs)) {
        hasMigratedLocalOrder = true
        modelOrderPrefs.value = serverPrefs
        saveDetectionModelOrderPrefs(serverPrefs)
      } else if (!hasMigratedLocalOrder && hasDetectionModelOrderPrefs(modelOrderPrefs.value)) {
        // 首次升级迁移：服务端尚无记录时将浏览器已有的本地置顶/排序自动同步到数据库。
        hasMigratedLocalOrder = true
        enqueueOrderPrefsSave(modelOrderPrefs.value, true)
      } else {
        hasMigratedLocalOrder = true
        modelOrderPrefs.value = serverPrefs
        saveDetectionModelOrderPrefs(serverPrefs)
      }
    }
  } finally {
    loading.value = false
  }
}

function setMappingProbing(mappingId: string, probing: boolean): void {
  const next = new Set(probingMappingIds.value)
  if (probing) next.add(mappingId)
  else next.delete(mappingId)
  probingMappingIds.value = next
}

async function handleProbe(mappingId: string): Promise<void> {
  if (probingMappingIds.value.has(mappingId) || isBatchRunning.value) return

  setMappingProbing(mappingId, true)
  try {
    const result = await api.probeMapping(mappingId)
    applyDetectionProbeResult(groups.value, result)
    if (result.status === 'success') {
      message.success(`检测成功（${result.durationMs ?? '-'} ms）`)
    } else {
      message.error(result.error || '检测失败')
    }
  } catch (error) {
    message.error((error as Error).message)
  } finally {
    setMappingProbing(mappingId, false)
  }
}

async function handleProbeModel(modelId: string): Promise<void> {
  if (isBatchRunning.value || hasSingleProbe.value) return

  probingModelId.value = modelId
  try {
    const response = await api.probeModel(modelId)
    message.info(`已提交批量检测任务 ${response.taskId}`)
    startProgressPolling(response.taskId)
  } catch (error) {
    probingModelId.value = null
    message.error((error as Error).message)
  }
}

async function handleProbeAll(): Promise<void> {
  if (isBatchRunning.value || hasSingleProbe.value) return

  probingAll.value = true
  try {
    const response = await api.probeAll()
    message.info(`已提交全量检测任务 ${response.taskId}`)
    startProgressPolling(response.taskId)
  } catch (error) {
    probingAll.value = false
    message.error((error as Error).message)
  }
}

function clearProgressTimer(): void {
  if (progressTimer !== undefined) {
    window.clearTimeout(progressTimer)
    progressTimer = undefined
  }
}

function scheduleProgressPoll(taskId: string, delay: number): void {
  clearProgressTimer()
  progressTimer = window.setTimeout(() => {
    void pollProgress(taskId)
  }, delay)
}

function startProgressPolling(taskId: string): void {
  clearProgressTimer()
  probeProgress.value = {
    taskId,
    total: 0,
    completed: 0,
    isCompleted: false,
    newResults: [],
    successCount: 0,
    failedCount: 0
  }
  void pollProgress(taskId)
}

async function pollProgress(taskId: string): Promise<void> {
  if (probeProgress.value?.taskId !== taskId) return

  try {
    const progress = await api.getProbeProgress(taskId)
    if (probeProgress.value?.taskId !== taskId) return

    let successCount = probeProgress.value.successCount
    let failedCount = probeProgress.value.failedCount
    for (const result of progress.newResults ?? []) {
      applyDetectionProbeResult(groups.value, result)
      if (result.status === 'success') successCount += 1
      else failedCount += 1
    }

    probeProgress.value = {
      ...progress,
      successCount,
      failedCount
    }

    if (!progress.isCompleted) {
      scheduleProgressPoll(taskId, 1200)
      return
    }

    clearProgressTimer()
    probingAll.value = false
    probingModelId.value = null
    const summary = `检测完成：${successCount} 成功，${failedCount} 失败`
    if (failedCount > 0) message.warning(summary)
    else message.success(summary)

    // 任务完成后重新同步矩阵，包含本页未显示映射产生的最终状态。
    try {
      await load()
    } catch {
      // 请求层已经统一提示刷新错误，检测任务本身仍视为完成。
    }
  } catch (error) {
    if (probeProgress.value?.taskId !== taskId) return
    if (shouldRetryDetectionProgress(error)) {
      scheduleProgressPoll(taskId, 2000)
      return
    }

    clearProgressTimer()
    probeProgress.value = null
    probingAll.value = false
    probingModelId.value = null
    message.error('检测任务已过期，请重新发起检测')
  }
}

onMounted(() => {
  void load()
})

onBeforeUnmount(() => {
  clearProgressTimer()
  probeProgress.value = null
})
</script>

<template>
  <div :class="[embedded ? 'detection-embedded' : 'page-container detection-page']">
    <PageHeader v-if="!embedded" title="模型检测" subtitle="按模型分组查看各站点的可用性和响应状态">
      <template #actions>
        <NTag v-if="groups.length" round :bordered="false" size="small">
          {{ filteredGroups.length }} / {{ groups.length }} 个模型
        </NTag>
        <NButton
          size="small"
          type="primary"
          :loading="probingAll"
          :disabled="groups.length === 0 || isBatchRunning || hasSingleProbe"
          @click="handleProbeAll"
        >
          全部检测
        </NButton>
        <NButton size="small" :loading="loading" @click="load">刷新</NButton>
      </template>
    </PageHeader>

    <PineSummary v-if="pine && !loading" :items="[
      ['筛选后模型', filteredGroups.length], ['成功映射', detectionTotals.success, 'good'],
      ['失败映射', detectionTotals.fail, 'bad'], ['待检及其他', detectionTotals.other]
    ]" />
    <NCard size="small" class="detection-toolbar-card">
      <div class="detection-toolbar">
        <div class="detection-toolbar-left">
          <NInput
            v-model:value="modelKeyword"
            class="detection-search-input"
            clearable
            placeholder="搜索模型名称..."
          >
            <template #prefix>
              <svg class="toolbar-search-icon" viewBox="0 0 20 20" fill="none" aria-hidden="true">
                <circle cx="9" cy="9" r="5.75" stroke="currentColor" stroke-width="1.6" />
                <path d="M13.25 13.25L17 17" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" />
              </svg>
            </template>
          </NInput>
        </div>

        <div class="detection-toolbar-actions">
          <span v-if="pinnedCount > 0" class="toolbar-chip info">
            已置顶 <strong>{{ pinnedCount }}</strong>
          </span>
          <span v-if="groups.length" class="toolbar-chip neutral">
            模型 <strong>{{ filteredGroups.length }}</strong> / {{ groups.length }}
          </span>
          <NButton
            v-if="hasCustomOrder"
            size="small"
            secondary
            @click="handleResetOrder"
          >
            恢复默认排序
          </NButton>
          <template v-if="embedded">
            <NButton
              size="small"
              type="primary"
              :loading="probingAll"
              :disabled="groups.length === 0 || isBatchRunning || hasSingleProbe"
              @click="handleProbeAll"
            >
              全部检测
            </NButton>
            <NButton size="small" secondary :loading="loading" @click="load">刷新</NButton>
          </template>
        </div>
      </div>
    </NCard>

    <NCard
      v-if="probeProgress"
      class="detection-progress-card"
      :class="{
        completed: probeProgress.isCompleted,
        failed: probeProgress.isCompleted && probeProgress.failedCount > 0
      }"
      size="small"
    >
      <div class="progress-header">
        <strong>
          {{ probeProgress.isCompleted ? '检测完成' : '批量检测进度' }}：
          {{ probeProgress.completed }} / {{ probeProgress.total }}
        </strong>
        <span v-if="probeProgress.isCompleted" class="progress-summary">
          {{ probeProgress.successCount }} 成功，{{ probeProgress.failedCount }} 失败
        </span>
      </div>
      <NProgress
        type="line"
        :percentage="progressPercent"
        :status="probeProgress.failedCount > 0 ? 'error' : 'success'"
        :show-indicator="false"
      />
    </NCard>

    <NCard v-if="!loading && groups.length === 0" class="detection-empty-card">
      <NEmpty description="🔍 暂无映射数据，请先配置站点和模型" />
    </NCard>
    <NCard v-else-if="!loading && filteredGroups.length === 0" class="detection-empty-card">
      <NEmpty description="没有匹配的模型" />
    </NCard>

    <div v-else class="detection-groups">
      <NCard
        v-for="group in filteredGroups"
        :key="group.modelLibraryItemId"
        size="small"
        class="model-group-card"
        :class="{
          pinned: isPinned(group.modelLibraryItemId),
          dragging: draggingModelId === group.modelLibraryItemId,
          'drag-over': dragOverModelId === group.modelLibraryItemId
        }"
        @dragover="onDragOver($event, group.modelLibraryItemId)"
        @drop.prevent="onDrop(group.modelLibraryItemId)"
      >
        <template #header>
          <div class="model-group-header">
            <div class="model-group-title-wrap">
              <span
                class="drag-handle"
                draggable="true"
                title="拖拽调整同分组内排序"
                @dragstart="onDragStart($event, group.modelLibraryItemId)"
                @dragend="onDragEnd"
              >
                <svg viewBox="0 0 16 16" fill="currentColor" aria-hidden="true">
                  <circle cx="5.5" cy="3.5" r="1.15" />
                  <circle cx="10.5" cy="3.5" r="1.15" />
                  <circle cx="5.5" cy="8" r="1.15" />
                  <circle cx="10.5" cy="8" r="1.15" />
                  <circle cx="5.5" cy="12.5" r="1.15" />
                  <circle cx="10.5" cy="12.5" r="1.15" />
                </svg>
              </span>
              <div class="model-group-title">
                <div class="model-group-name-row">
                  <strong class="model-display-name" :title="group.displayName">{{ group.displayName }}</strong>
                  <code
                    v-if="group.modelName && group.modelName !== group.displayName"
                    class="model-id-code"
                    :title="group.modelName"
                  >
                    {{ group.modelName }}
                  </code>
                  <span v-if="isPinned(group.modelLibraryItemId)" class="meta-chip info">已置顶</span>
                </div>
                <div class="model-group-chips">
                  <span class="meta-chip neutral">{{ group.sites.length }} 个站点</span>
                  <span
                    v-if="getGroupStatusSummary(group).success > 0"
                    class="meta-chip success"
                  >
                    {{ getGroupStatusSummary(group).success }} 可用
                  </span>
                  <span
                    v-if="getGroupStatusSummary(group).fail > 0"
                    class="meta-chip danger"
                  >
                    {{ getGroupStatusSummary(group).fail }} 异常
                  </span>
                </div>
              </div>
            </div>
            <div class="model-group-actions">
              <div class="model-order-buttons">
                <NButton
                  size="small"
                  secondary
                  class="order-step-btn"
                  :disabled="!canMove(group.modelLibraryItemId, -1)"
                  title="上移"
                  @click="handleMove(group.modelLibraryItemId, -1)"
                >
                  <svg class="btn-icon" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <path d="M4 9.75L8 5.75L12 9.75" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" />
                  </svg>
                </NButton>
                <NButton
                  size="small"
                  secondary
                  class="order-step-btn"
                  :disabled="!canMove(group.modelLibraryItemId, 1)"
                  title="下移"
                  @click="handleMove(group.modelLibraryItemId, 1)"
                >
                  <svg class="btn-icon" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <path d="M4 6.25L8 10.25L12 6.25" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" />
                  </svg>
                </NButton>
              </div>
              <NButton
                size="small"
                secondary
                class="pin-action-btn"
                :type="isPinned(group.modelLibraryItemId) ? 'warning' : 'default'"
                @click="handleTogglePin(group.modelLibraryItemId)"
              >
                {{ isPinned(group.modelLibraryItemId) ? '取消置顶' : '置顶' }}
              </NButton>
              <NButton
                size="small"
                secondary
                type="primary"
                class="probe-model-btn"
                :loading="probingModelId === group.modelLibraryItemId"
                :disabled="isBatchRunning || hasSingleProbe"
                @click="handleProbeModel(group.modelLibraryItemId)"
              >
                {{ probingModelId === group.modelLibraryItemId ? '检测中...' : '检测该模型' }}
              </NButton>
            </div>
          </div>
        </template>

        <div class="detection-table-scroll">
          <div class="detection-table">
            <div class="detection-table-head">
              <span class="col-site">站点名称</span>
              <span class="col-remote">远程模型名</span>
              <span class="col-status">最近状态</span>
              <span class="col-time">最近检测时间</span>
              <span class="col-duration">耗时</span>
              <span class="col-action">操作</span>
            </div>
            <div
              v-for="site in group.sites"
              :key="site.mappingId"
              class="detection-row"
              :class="{ 'site-disabled-row': site.siteIsEnabled === false }"
            >
              <span class="col-site site-name-cell">
                <span class="site-name text-ellipsis" :title="site.siteName">
                  {{ site.siteName }}
                </span>
                <span v-if="site.siteIsEnabled === false" class="meta-chip warning">
                  已禁用
                </span>
              </span>
              <span class="col-remote">
                <code class="remote-model-name text-ellipsis" :title="site.remoteModelName">
                  {{ site.remoteModelName }}
                </code>
              </span>
              <span class="col-status">
                <span
                  class="status-pill"
                  :class="getStatusDisplay(site.lastStatus).kind"
                  :title="site.lastStatus || '未检测'"
                >
                  <span class="status-dot" />
                  {{ getStatusDisplay(site.lastStatus).label }}
                </span>
              </span>
              <span class="col-time muted tabular-cell" :title="formatDetectionDateTime(site.lastCheckedAt)">
                {{ formatDetectionDateTime(site.lastCheckedAt) }}
              </span>
              <span class="col-duration muted tabular-cell">
                {{ formatDuration(site.lastDurationMs) }}
              </span>
              <span class="col-action">
                <NButton
                  size="small"
                  type="primary"
                  class="probe-row-btn"
                  :loading="probingMappingIds.has(site.mappingId)"
                  :disabled="isBatchRunning || probingMappingIds.has(site.mappingId)"
                  @click="handleProbe(site.mappingId)"
                >
                  {{ probingMappingIds.has(site.mappingId) ? '检测中' : '检测' }}
                </NButton>
              </span>
            </div>
          </div>
        </div>
      </NCard>
    </div>
  </div>
</template>

<style scoped>
.detection-toolbar-card,
.detection-progress-card,
.detection-empty-card {
  margin-bottom: 18px;
}

.detection-toolbar-card :deep(.n-card__content) {
  padding: 14px 20px;
}

.detection-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  flex-wrap: wrap;
}

.detection-toolbar-left {
  flex: 1 1 260px;
  max-width: 380px;
  min-width: 200px;
}

.detection-search-input {
  width: 100%;
}

.toolbar-search-icon {
  width: 15px;
  height: 15px;
  color: var(--text-color-secondary);
}

.detection-toolbar-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.toolbar-chip,
.meta-chip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 26px;
  padding: 0 10px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 500;
  line-height: 1;
  white-space: nowrap;
}

.meta-chip {
  height: 22px;
  padding: 0 8px;
  font-size: 11.5px;
}

.toolbar-chip.neutral,
.meta-chip.neutral {
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
}

.toolbar-chip.info,
.meta-chip.info {
  background: var(--status-info-bg);
  color: var(--status-info-text);
}

.meta-chip.success {
  background: var(--status-success-bg);
  color: var(--status-success-text);
}

.meta-chip.warning {
  background: var(--status-warning-bg);
  color: var(--status-warning-text);
}

.meta-chip.danger {
  background: var(--status-danger-bg);
  color: var(--status-danger-text);
}

.toolbar-chip strong {
  color: var(--text-primary);
  font-weight: 600;
}

.toolbar-chip.info strong {
  color: var(--status-info-text);
}

.progress-header {
  display: flex;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: 10px;
  color: var(--text-color-secondary);
  font-size: 13px;
}

.detection-progress-card.completed {
  border-color: rgba(16, 185, 129, 0.4);
  background: rgba(16, 185, 129, 0.05);
}

.detection-progress-card.completed.failed {
  border-color: rgba(245, 158, 11, 0.4);
  background: rgba(245, 158, 11, 0.06);
}

.progress-summary {
  white-space: nowrap;
}

.detection-groups {
  display: grid;
  min-width: 0;
  gap: 16px;
}

.model-group-card {
  min-width: 0;
  overflow: hidden;
  border-radius: 12px;
  box-shadow: var(--card-shadow);
  transition: border-color 0.15s ease, box-shadow 0.15s ease, opacity 0.15s ease;
}

.model-group-card.pinned {
  border-left: 3px solid #3b82f6;
}

.model-group-card.pinned :deep(.n-card-header) {
  background: var(--status-info-bg);
}

.model-group-card.dragging {
  opacity: 0.6;
}

.model-group-card.drag-over {
  border-color: #3b82f6;
  box-shadow: 0 0 0 2px rgba(59, 130, 246, 0.22);
}

.model-group-card :deep(.n-card-header) {
  padding: 14px 20px;
  border-bottom: 1px solid var(--border-color-soft);
  background: var(--bg-surface-soft);
}

.model-group-card :deep(.n-card__content) {
  padding: 0;
}

.model-group-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
}

.model-group-title-wrap {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}

.drag-handle {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 26px;
  height: 26px;
  flex-shrink: 0;
  border-radius: 6px;
  color: var(--text-color-secondary);
  cursor: grab;
  user-select: none;
  transition: background-color 0.15s ease, color 0.15s ease;
}

.drag-handle:hover {
  background: rgba(148, 163, 184, 0.16);
  color: var(--text-primary);
}

.drag-handle:active {
  cursor: grabbing;
}

.drag-handle svg {
  width: 14px;
  height: 14px;
}

.model-group-title {
  display: grid;
  min-width: 0;
  gap: 6px;
}

.model-group-name-row {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  flex-wrap: wrap;
}

.model-display-name {
  color: var(--text-primary);
  font-size: 15px;
  font-weight: 700;
  line-height: 1.3;
}

.model-group-chips {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.model-group-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}

.model-order-buttons {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}

.order-step-btn {
  width: 28px;
  padding: 0;
}

.btn-icon {
  width: 14px;
  height: 14px;
}

.pin-action-btn {
  min-width: 82px;
  justify-content: center;
}

.probe-model-btn {
  min-width: 96px;
  justify-content: center;
}

.model-id-code,
.remote-model-name {
  border-radius: 6px;
  background: var(--status-info-bg);
  color: var(--status-info-text);
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12px;
}

.model-id-code {
  padding: 2px 7px;
}

.detection-table-scroll {
  min-width: 0;
  overflow-x: auto;
}

.detection-table {
  min-width: 780px;
}

.detection-table-head,
.detection-row {
  display: grid;
  grid-template-columns: minmax(160px, 1.1fr) minmax(180px, 1.35fr) 104px 176px 96px 88px;
  gap: 16px;
  align-items: center;
  padding: 11px 20px;
}

.detection-table-head {
  border-bottom: 1px solid var(--border-color-soft);
  background: var(--bg-card);
  color: var(--text-color-secondary);
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.3px;
}

.detection-row {
  border-bottom: 1px solid var(--border-color-soft);
  transition: background-color 0.15s ease;
}

.detection-row:hover {
  background: rgba(59, 130, 246, 0.035);
}

.detection-row:last-child {
  border-bottom: 0;
}

.site-disabled-row .site-name {
  color: var(--text-color-secondary);
}

.col-site {
  justify-self: stretch;
  min-width: 0;
}

.col-remote {
  justify-self: start;
  min-width: 0;
  max-width: 100%;
}

.col-status {
  justify-self: center;
  text-align: center;
}

.col-time {
  justify-self: center;
  text-align: center;
}

.col-duration {
  justify-self: end;
  text-align: right;
}

.col-action {
  justify-self: center;
  text-align: center;
}

.site-name-cell {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.site-name {
  color: var(--text-primary);
  font-weight: 600;
}

.remote-model-name {
  display: inline-block;
  max-width: 100%;
  padding: 3px 8px;
  vertical-align: middle;
}

.status-pill {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  min-width: 68px;
  height: 24px;
  padding: 0 10px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 600;
  line-height: 1;
}

.status-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
}

.status-pill.success {
  background: var(--status-success-bg);
  color: var(--status-success-text);
}

.status-pill.danger {
  background: var(--status-danger-bg);
  color: var(--status-danger-text);
}

.status-pill.neutral {
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
}

.probe-row-btn {
  min-width: 72px;
}

.text-ellipsis {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.tabular-cell {
  font-variant-numeric: tabular-nums;
}

.muted {
  overflow: hidden;
  color: var(--text-color-secondary);
  font-size: 12.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

@media (max-width: 768px) {
  .detection-toolbar-left {
    max-width: 100%;
    flex-basis: 100%;
  }

  .model-group-header,
  .progress-header {
    align-items: flex-start;
    flex-direction: column;
  }

  .model-group-actions {
    width: 100%;
    justify-content: flex-end;
    flex-wrap: wrap;
  }

  .progress-summary {
    white-space: normal;
  }
}
</style>
