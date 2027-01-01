<script setup lang="ts">
import { usePine } from '@/composables/usePine'
import PineSummary from '@/components/PineSummary.vue'

import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import {
  NAlert,
  NButton,
  NCard,
  NCheckbox,
  NCollapse,
  NCollapseItem,
  NDrawer,
  NDrawerContent,
  NEmpty,
  NInput,
  NInputNumber,
  NPopconfirm,
  NRadioButton,
  NRadioGroup,
  NSpace,
  NSwitch,
  NTag,
  NTooltip,
  useMessage
} from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import * as api from '@/api/detectionTasks'
import type {
  DetectionJitterMode,
  DetectionScheduleMode,
  DetectionTargetOption,
  DetectionTaskItem,
  DetectionTaskScheduleConfig
} from '@/api/detectionTasks'
import { formatDetectionDateTime } from './detectionState'
import {
  CRON_PRESETS,
  DAILY_PRESETS,
  INTERVAL_PRESETS,
  MAX_CUSTOM_JITTER_SECONDS,
  MAX_INTERVAL_SECONDS,
  MIN_INTERVAL_SECONDS,
  WEEKDAY_OPTIONS,
  computeJitterSeconds,
  formatDurationLabel,
  formatManagedSourceTag,
  formatTaskScheduleBadge,
  formatWeekdaysLabel,
  intervalPartsToSeconds,
  isTargetDisabled,
  maskSiteName,
  mergeUniqueMappingIds,
  normalizeHHMMInput,
  platformCategoryKey,
  resolveTaskTargets,
  secondsToIntervalParts
} from './detectionTasksState'

const pine = usePine()
const props = withDefaults(defineProps<{ embedded?: boolean }>(), { embedded: false })
const message = useMessage()

// ---- 列表页状态 ----
const loading = ref(false)
const tasks = ref<DetectionTaskItem[]>([])
const availableTargets = ref<DetectionTargetOption[]>([])
const executing = ref<string | null>(null)
const searchKeyword = ref('')
const statusFilter = ref<'all' | 'enabled' | 'disabled'>('all')
const privacyMask = ref(false)
const expandedTargets = reactive<Record<string, boolean>>({})
const expandedHistory = reactive<Record<string, boolean>>({})

// ---- 抽屉编辑器状态（新建 & 编辑共用） ----
const drawerVisible = ref(false)
const editingTaskId = ref<string | null>(null)
const editingFallbackTargets = ref<DetectionTargetOption[]>([])
const saving = ref(false)

interface EditorState {
  name: string
  targetMode: 'mappings' | 'all'
  targetMappingIds: string[]
  scheduleMode: DetectionScheduleMode
  hours: number | null
  minutes: number | null
  seconds: number | null
  dailyTimes: string[]
  weekdays: number[]
  cronExpr: string
  jitterMode: DetectionJitterMode
  jitterSeconds: number | null
  activeWindowEnabled: boolean
  activeWindowStart: string
  activeWindowEnd: string
  staggerDelaySeconds: number | null
  concurrency: number | null
  customPrompt: string
  maxOutputTokens: number | null
  executeImmediately: boolean
}

const editor = reactive<EditorState>({
  name: '',
  targetMode: 'mappings',
  targetMappingIds: [],
  scheduleMode: 'interval',
  hours: 4,
  minutes: 45,
  seconds: 0,
  dailyTimes: ['07:30', '12:15', '17:00', '21:45'],
  weekdays: [],
  cronExpr: '5 */5 * * *',
  jitterMode: 'auto',
  jitterSeconds: 300,
  activeWindowEnabled: false,
  activeWindowStart: '07:00',
  activeWindowEnd: '23:30',
  staggerDelaySeconds: 0,
  concurrency: 0,
  customPrompt: '',
  maxOutputTokens: 0,
  executeImmediately: false
})

const newDailyTimeInput = ref('')

// ---- 目标可视化选择器筛选状态 ----
const targetSearch = ref('')
const targetViewBy = ref<'site' | 'model'>('site')
const targetPlatformFilter = ref<string>('all')
const targetEnableFilter = ref<'all' | 'enabled' | 'disabled'>('all')

// ---- 调度预览状态 ----
const previewRuns = ref<string[]>([])
const previewError = ref('')
const previewLoading = ref(false)
let previewTimer: number | null = null
let previewSeq = 0

async function load(): Promise<void> {
  loading.value = true
  try {
    const resp = await api.listDetectionTasks()
    tasks.value = resp.tasks
    availableTargets.value = resp.availableTargets
  } finally {
    loading.value = false
  }
}

// ---- 脱敏映射表（同一视图内保持一致的匿名编号） ----
const siteMaskIndexMap = computed(() => {
  const map = new Map<string, number>()
  for (const t of availableTargets.value) {
    maskSiteName(t.siteName, map)
  }
  for (const task of tasks.value) {
    for (const tgt of resolveTaskTargets(task)) {
      maskSiteName(tgt.siteName, map)
    }
  }
  return map
})

function displaySiteName(rawName: string): string {
  if (!privacyMask.value) return rawName
  return maskSiteName(rawName, siteMaskIndexMap.value)
}

function formatDisplayTarget(
  t: Pick<
    DetectionTargetOption,
    'siteName' | 'siteIsEnabled' | 'mappingIsEnabled' | 'modelIsEnabled' | 'remoteModelName' | 'managedSource'
  >
): string {
  const site = displaySiteName(t.siteName)
  const tags: string[] = []
  const src = formatManagedSourceTag(t.managedSource)
  if (src) tags.push(src)
  if (t.siteIsEnabled === false) tags.push('站点已禁用')
  if (t.mappingIsEnabled === false) tags.push('映射已禁用')
  if (t.modelIsEnabled === false) tags.push('模型已禁用')
  const suffix = tags.length > 0 ? `（${tags.join(' · ')}）` : ''
  return `${site}${suffix} / ${t.remoteModelName}`
}

// ---- KPI 与列表筛选 ----
const summaryStats = computed(() => {
  const total = tasks.value.length
  const enabled = tasks.value.filter((t) => t.isEnabled).length
  const coveredMappings = new Set<string>()
  let hasAllTask = false
  let failedRecent = 0
  for (const t of tasks.value) {
    if (t.isEnabled) {
      if (t.targetMode === 'all') {
        hasAllTask = true
      } else {
        for (const tgt of resolveTaskTargets(t)) {
          coveredMappings.add(tgt.mappingId.toLowerCase())
        }
      }
    }
    if (t.lastExecutionStatus === 'failed' || (t.lastExecutionSummary && /失败\s*[1-9]/.test(t.lastExecutionSummary))) {
      failedRecent++
    }
  }
  const coveredCount = hasAllTask ? availableTargets.value.length : coveredMappings.size
  return { total, enabled, coveredCount, failedRecent }
})

const filteredTasks = computed(() => {
  const kw = searchKeyword.value.trim().toLowerCase()
  return tasks.value.filter((t) => {
    if (statusFilter.value === 'enabled' && !t.isEnabled) return false
    if (statusFilter.value === 'disabled' && t.isEnabled) return false
    if (!kw) return true
    if (t.name.toLowerCase().includes(kw)) return true
    const targets = resolveTaskTargets(t)
    return targets.some((tgt) =>
      `${tgt.siteName} ${tgt.remoteModelName} ${tgt.modelName} ${tgt.managedSource ?? ''}`.toLowerCase().includes(kw)
    )
  })
})

// ---- 编辑器派生数据 ----
const editorIntervalSeconds = computed(() =>
  intervalPartsToSeconds({
    hours: editor.hours ?? 0,
    minutes: editor.minutes ?? 0,
    seconds: editor.seconds ?? 0
  })
)

const allPickerTargets = computed<DetectionTargetOption[]>(() => {
  if (editingFallbackTargets.value.length === 0) return availableTargets.value
  const seen = new Set(availableTargets.value.map((t) => t.mappingId.toLowerCase()))
  const merged = [...availableTargets.value]
  for (const t of editingFallbackTargets.value) {
    if (!seen.has(t.mappingId.toLowerCase())) {
      seen.add(t.mappingId.toLowerCase())
      merged.push(t)
    }
  }
  return merged
})

const pickerPlatformFilters = computed<Array<{ key: string; label: string; count: number }>>(() => {
  const counts = new Map<string, number>()
  for (const t of allPickerTargets.value) {
    const k = platformCategoryKey(t.managedSource)
    counts.set(k, (counts.get(k) || 0) + 1)
  }
  const labelMap: Record<string, string> = {
    codex: 'Codex',
    google: 'Google',
    kimi: 'Kimi',
    xai: 'xAI',
    device: 'Device',
    custom: '普通站点'
  }
  const order = ['codex', 'google', 'kimi', 'xai', 'device', 'custom']
  const items: Array<{ key: string; label: string; count: number }> = [
    { key: 'all', label: '全部平台', count: allPickerTargets.value.length }
  ]
  for (const k of order) {
    const c = counts.get(k) || 0
    if (c > 0) {
      items.push({ key: k, label: labelMap[k] || k, count: c })
    }
  }
  return items
})

const filteredPickerTargets = computed(() => {
  const kw = targetSearch.value.trim().toLowerCase()
  return allPickerTargets.value.filter((t) => {
    const dis = isTargetDisabled(t)
    if (targetEnableFilter.value === 'enabled' && dis) return false
    if (targetEnableFilter.value === 'disabled' && !dis) return false
    if (targetPlatformFilter.value !== 'all' && platformCategoryKey(t.managedSource) !== targetPlatformFilter.value) {
      return false
    }
    if (!kw) return true
    return `${t.siteName} ${t.remoteModelName} ${t.modelName} ${t.managedSource ?? ''}`.toLowerCase().includes(kw)
  })
})

const selectedIdSet = computed(() => new Set(editor.targetMappingIds.map((id) => id.toLowerCase())))

const selectedTargetsDetailed = computed(() => {
  const byId = new Map(allPickerTargets.value.map((t) => [t.mappingId.toLowerCase(), t]))
  return editor.targetMappingIds
    .map((id) => byId.get(id.toLowerCase()))
    .filter((x): x is DetectionTargetOption => !!x)
})

const selectedSiteCount = computed(() => {
  const sites = new Set(selectedTargetsDetailed.value.map((t) => (t.siteId || t.siteName).toLowerCase()))
  return sites.size
})

interface PickerGroup {
  key: string
  title: string
  badges: Array<{ text: string; type: 'info' | 'warning' | 'default' }>
  items: DetectionTargetOption[]
}

const pickerGroups = computed<PickerGroup[]>(() => {
  const map = new Map<string, PickerGroup>()
  if (targetViewBy.value === 'site') {
    for (const t of filteredPickerTargets.value) {
      const key = t.siteId || t.siteName
      let g = map.get(key)
      if (!g) {
        const badges: PickerGroup['badges'] = []
        const src = formatManagedSourceTag(t.managedSource)
        if (src) badges.push({ text: src, type: 'info' })
        if (t.siteIsEnabled === false) badges.push({ text: '已禁用（执行时跳过）', type: 'warning' })
        g = { key, title: displaySiteName(t.siteName), badges, items: [] }
        map.set(key, g)
      }
      g.items.push(t)
    }
  } else {
    for (const t of filteredPickerTargets.value) {
      const key = t.modelLibraryItemId || t.modelName || t.remoteModelName
      let g = map.get(key)
      if (!g) {
        const badges: PickerGroup['badges'] = []
        if (t.modelIsEnabled === false) badges.push({ text: '模型已禁用', type: 'warning' })
        g = { key, title: t.modelName || t.remoteModelName, badges, items: [] }
        map.set(key, g)
      }
      g.items.push(t)
    }
  }
  return Array.from(map.values()).sort((a, b) => a.title.localeCompare(b.title))
})

function isSelected(mappingId: string): boolean {
  return selectedIdSet.value.has(mappingId.toLowerCase())
}

function toggleMapping(mappingId: string): void {
  const low = mappingId.toLowerCase()
  if (selectedIdSet.value.has(low)) {
    editor.targetMappingIds = editor.targetMappingIds.filter((id) => id.toLowerCase() !== low)
  } else {
    editor.targetMappingIds = [...editor.targetMappingIds, mappingId]
  }
}

function selectGroupItems(items: DetectionTargetOption[]): void {
  editor.targetMappingIds = mergeUniqueMappingIds(
    editor.targetMappingIds,
    items.map((i) => i.mappingId)
  )
}

function unselectGroupItems(items: DetectionTargetOption[]): void {
  const drop = new Set(items.map((i) => i.mappingId.toLowerCase()))
  editor.targetMappingIds = editor.targetMappingIds.filter((id) => !drop.has(id.toLowerCase()))
}

function isGroupAllSelected(items: DetectionTargetOption[]): boolean {
  return items.length > 0 && items.every((i) => isSelected(i.mappingId))
}

function selectAllFiltered(): void {
  selectGroupItems(filteredPickerTargets.value)
}

function invertFiltered(): void {
  const next = new Set(editor.targetMappingIds.map((id) => id.toLowerCase()))
  const mapCanonical = new Map<string, string>()
  for (const id of editor.targetMappingIds) mapCanonical.set(id.toLowerCase(), id)
  for (const t of filteredPickerTargets.value) {
    const low = t.mappingId.toLowerCase()
    if (next.has(low)) {
      next.delete(low)
    } else {
      next.add(low)
      mapCanonical.set(low, t.mappingId)
    }
  }
  editor.targetMappingIds = Array.from(next).map((k) => mapCanonical.get(k) || k)
}

// ---- 调度配置构造与实时预览 ----
function buildScheduleConfigFromEditor(): DetectionTaskScheduleConfig {
  const cfg: DetectionTaskScheduleConfig = {
    scheduleMode: editor.scheduleMode,
    jitterMode: editor.jitterMode,
    staggerDelaySeconds: Math.max(0, Math.floor(Number(editor.staggerDelaySeconds) || 0)),
    concurrency: Math.max(0, Math.floor(Number(editor.concurrency) || 0)),
    customPrompt: editor.customPrompt.trim() || undefined,
    maxOutputTokens: Math.max(0, Math.floor(Number(editor.maxOutputTokens) || 0))
  }
  if (editor.scheduleMode === 'daily') {
    cfg.dailyTimes = [...editor.dailyTimes]
    if (editor.weekdays.length > 0 && editor.weekdays.length < 7) {
      cfg.weekdays = [...editor.weekdays]
    }
  } else if (editor.scheduleMode === 'cron') {
    cfg.cronExpr = editor.cronExpr.trim()
  }
  if (editor.jitterMode === 'custom') {
    cfg.jitterSeconds = Math.max(0, Math.floor(Number(editor.jitterSeconds) || 0))
  }
  if (editor.activeWindowEnabled && editor.activeWindowStart.trim() && editor.activeWindowEnd.trim()) {
    cfg.activeWindowStart = editor.activeWindowStart.trim()
    cfg.activeWindowEnd = editor.activeWindowEnd.trim()
  }
  return cfg
}

async function refreshSchedulePreview(): Promise<void> {
  if (!drawerVisible.value) return
  const seq = ++previewSeq
  const iv = editor.scheduleMode === 'interval' ? editorIntervalSeconds.value : 3600
  if (editor.scheduleMode === 'interval' && (iv < MIN_INTERVAL_SECONDS || iv > MAX_INTERVAL_SECONDS)) {
    previewRuns.value = []
    previewError.value = iv < MIN_INTERVAL_SECONDS ? `间隔需至少 ${MIN_INTERVAL_SECONDS} 秒` : '间隔最长不超过 7 天（168 小时）'
    return
  }
  if (editor.scheduleMode === 'daily' && editor.dailyTimes.length === 0) {
    previewRuns.value = []
    previewError.value = '请至少添加一个每日执行时间点'
    return
  }
  if (editor.scheduleMode === 'cron' && !editor.cronExpr.trim()) {
    previewRuns.value = []
    previewError.value = '请输入 5 段标准 Cron 表达式'
    return
  }

  previewLoading.value = true
  previewError.value = ''
  try {
    const res = await api.previewDetectionTaskSchedule({
      intervalSeconds: Math.max(MIN_INTERVAL_SECONDS, iv),
      scheduleConfig: buildScheduleConfigFromEditor(),
      count: 4
    })
    if (seq !== previewSeq) return
    previewRuns.value = res.nextRuns || []
  } catch (e) {
    if (seq !== previewSeq) return
    previewRuns.value = []
    previewError.value = (e as Error).message || '调度配置无效'
  } finally {
    if (seq === previewSeq) {
      previewLoading.value = false
    }
  }
}

function schedulePreviewDebounced(): void {
  if (!drawerVisible.value) return
  if (previewTimer !== null) {
    window.clearTimeout(previewTimer)
  }
  previewTimer = window.setTimeout(() => {
    void refreshSchedulePreview()
  }, 260)
}

watch(
  () => [
    drawerVisible.value,
    editor.scheduleMode,
    editor.hours,
    editor.minutes,
    editor.seconds,
    editor.dailyTimes.join(','),
    editor.weekdays.join(','),
    editor.cronExpr,
    editor.jitterMode,
    editor.jitterSeconds,
    editor.activeWindowEnabled,
    editor.activeWindowStart,
    editor.activeWindowEnd
  ],
  () => {
    schedulePreviewDebounced()
  }
)

onBeforeUnmount(() => {
  if (previewTimer !== null) window.clearTimeout(previewTimer)
})

// ---- 打开新建 / 编辑抽屉 ----
function resetPickerFilters(): void {
  targetSearch.value = ''
  targetPlatformFilter.value = 'all'
  targetEnableFilter.value = 'all'
}

function openCreateDrawer(preset?: 'keepalive4h45m'): void {
  editingTaskId.value = null
  editingFallbackTargets.value = []
  resetPickerFilters()
  newDailyTimeInput.value = ''
  Object.assign(editor, {
    name: preset === 'keepalive4h45m' ? '5 小时窗口保活' : '',
    targetMode: 'mappings' as const,
    targetMappingIds: [],
    scheduleMode: 'interval' as const,
    hours: 4,
    minutes: 45,
    seconds: 0,
    dailyTimes: ['07:30', '12:15', '17:00', '21:45'],
    weekdays: [],
    cronExpr: '5 */5 * * *',
    jitterMode: 'auto' as const,
    jitterSeconds: 300,
    activeWindowEnabled: false,
    activeWindowStart: '07:00',
    activeWindowEnd: '23:30',
    staggerDelaySeconds: 0,
    concurrency: 0,
    customPrompt: '',
    maxOutputTokens: 0,
    executeImmediately: false
  })
  drawerVisible.value = true
}

function openEditDrawer(task: DetectionTaskItem): void {
  editingTaskId.value = task.id
  const targets = resolveTaskTargets(task)
  editingFallbackTargets.value = targets
  resetPickerFilters()
  newDailyTimeInput.value = ''

  const parts = secondsToIntervalParts(task.intervalSeconds)
  const cfg = task.scheduleConfig
  const isMappings = task.targetMode === 'mappings' || targets.length > 0
  const hasWindow = !!(cfg?.activeWindowStart && cfg?.activeWindowEnd)

  Object.assign(editor, {
    name: task.name,
    targetMode: isMappings ? 'mappings' : 'all',
    targetMappingIds: targets.map((t) => t.mappingId),
    scheduleMode: cfg?.scheduleMode || 'interval',
    hours: parts.hours,
    minutes: parts.minutes,
    seconds: parts.seconds,
    dailyTimes: cfg?.dailyTimes?.length ? [...cfg.dailyTimes] : ['07:30', '12:15', '17:00', '21:45'],
    weekdays: cfg?.weekdays ? [...cfg.weekdays] : [],
    cronExpr: cfg?.cronExpr || '5 */5 * * *',
    jitterMode: cfg?.jitterMode || (cfg?.scheduleMode && cfg.scheduleMode !== 'interval' ? 'off' : 'auto'),
    jitterSeconds: cfg?.jitterSeconds || 300,
    activeWindowEnabled: hasWindow,
    activeWindowStart: cfg?.activeWindowStart || '07:00',
    activeWindowEnd: cfg?.activeWindowEnd || '23:30',
    staggerDelaySeconds: cfg?.staggerDelaySeconds ?? 0,
    concurrency: cfg?.concurrency ?? 0,
    customPrompt: cfg?.customPrompt || '',
    maxOutputTokens: cfg?.maxOutputTokens ?? 0,
    executeImmediately: false
  })
  drawerVisible.value = true
}

function applyIntervalPreset(seconds: number): void {
  const parts = secondsToIntervalParts(seconds)
  editor.hours = parts.hours
  editor.minutes = parts.minutes
  editor.seconds = parts.seconds
}

function handleScheduleModeChange(mode: DetectionScheduleMode): void {
  editor.scheduleMode = mode
  // 切换至定点/Cron 时默认切到精确触发（用户仍可手动开启抖动）；切回间隔时默认自动抖动
  if (mode === 'interval' && editor.jitterMode === 'off') {
    editor.jitterMode = 'auto'
  } else if (mode !== 'interval' && editor.jitterMode === 'auto') {
    editor.jitterMode = 'off'
  }
}

function addDailyTime(): void {
  const norm = normalizeHHMMInput(newDailyTimeInput.value)
  if (!norm) {
    message.warning('时间格式应为 HH:MM（例如 07:30 或 21:45）')
    return
  }
  if (!editor.dailyTimes.includes(norm)) {
    editor.dailyTimes = [...editor.dailyTimes, norm].sort()
  }
  newDailyTimeInput.value = ''
}

function removeDailyTime(t: string): void {
  editor.dailyTimes = editor.dailyTimes.filter((x) => x !== t)
}

function toggleWeekday(day: number): void {
  if (editor.weekdays.includes(day)) {
    editor.weekdays = editor.weekdays.filter((d) => d !== day)
  } else {
    editor.weekdays = [...editor.weekdays, day]
  }
}

// ---- 保存任务 ----
async function handleSaveDrawer(): Promise<void> {
  if (!editor.name.trim()) {
    message.warning('请填写任务名称')
    return
  }
  const totalSec = editor.scheduleMode === 'interval' ? editorIntervalSeconds.value : 3600
  if (editor.scheduleMode === 'interval') {
    if (totalSec < MIN_INTERVAL_SECONDS) {
      message.warning(`执行间隔最小 ${MIN_INTERVAL_SECONDS} 秒`)
      return
    }
    if (totalSec > MAX_INTERVAL_SECONDS) {
      message.warning('执行间隔最长不超过 7 天（168 小时）')
      return
    }
  } else if (editor.scheduleMode === 'daily' && editor.dailyTimes.length === 0) {
    message.warning('请至少设置一个每日执行时间点')
    return
  } else if (editor.scheduleMode === 'cron' && !editor.cronExpr.trim()) {
    message.warning('请填写 5 段标准 Cron 表达式')
    return
  }

  if (editor.activeWindowEnabled) {
    if (!normalizeHHMMInput(editor.activeWindowStart) || !normalizeHHMMInput(editor.activeWindowEnd)) {
      message.warning('生效时段开始/结束时间格式应为 HH:MM')
      return
    }
  }
  if (editor.targetMode === 'mappings' && editor.targetMappingIds.length === 0) {
    message.warning('请至少勾选一个站点模型，或切换为「全部站点模型」')
    return
  }

  const payload: api.UpsertDetectionTaskRequest = {
    name: editor.name.trim(),
    intervalSeconds: totalSec,
    targetMode: editor.targetMode,
    siteModelMappingIds: editor.targetMode === 'mappings' ? [...editor.targetMappingIds] : [],
    scheduleConfig: buildScheduleConfigFromEditor()
  }

  saving.value = true
  try {
    if (editingTaskId.value) {
      await api.updateDetectionTask(editingTaskId.value, payload)
      message.success('任务已更新并重新排期')
    } else {
      const created = await api.createDetectionTask(payload)
      if (editor.executeImmediately && created?.id) {
        try {
          await api.executeDetectionTask(created.id)
          message.success('任务已创建并完成首次执行')
        } catch {
          message.warning('任务已创建，但首次立即执行未成功，请展开历史查看')
        }
      } else {
        message.success('定时任务已创建')
      }
    }
    drawerVisible.value = false
    editingTaskId.value = null
    await load()
  } finally {
    saving.value = false
  }
}

// ---- 任务行操作 ----
function taskExtraPolicyTags(task: DetectionTaskItem): string[] {
  const cfg = task.scheduleConfig
  if (!cfg) return []
  const out: string[] = []
  if (cfg.activeWindowStart && cfg.activeWindowEnd) {
    out.push(`时段 ${cfg.activeWindowStart}~${cfg.activeWindowEnd}`)
  }
  if ((cfg.staggerDelaySeconds || 0) > 0) out.push(`错峰 ${cfg.staggerDelaySeconds}s`)
  if ((cfg.concurrency || 0) > 0) out.push(`并发 ${cfg.concurrency}`)
  if ((cfg.maxOutputTokens || 0) > 0) out.push(`max_tokens ${cfg.maxOutputTokens}`)
  if (cfg.customPrompt) out.push('自定义提示词')
  return out
}

function visibleTargetsForTask(task: DetectionTaskItem): DetectionTargetOption[] {
  const targets = resolveTaskTargets(task)
  if (expandedTargets[task.id] || targets.length <= 10) {
    return targets
  }
  return targets.slice(0, 10)
}

async function handleToggle(row: DetectionTaskItem): Promise<void> {
  await api.toggleDetectionTask(row.id)
  await load()
}

async function handleExecute(row: DetectionTaskItem): Promise<void> {
  executing.value = row.id
  try {
    await api.executeDetectionTask(row.id)
    message.success('任务已执行完成')
    await load()
  } finally {
    executing.value = null
  }
}

async function handleDelete(row: DetectionTaskItem): Promise<void> {
  await api.deleteDetectionTask(row.id)
  message.success('任务已删除')
  await load()
}

function historyDuration(startedAt: string, finishedAt: string | null): string {
  if (!startedAt || !finishedAt) return '-'
  return `${((new Date(finishedAt).getTime() - new Date(startedAt).getTime()) / 1000).toFixed(1)}s`
}

function historyStatusType(status: string): 'success' | 'error' | 'warning' {
  if (status === 'completed') return 'success'
  if (status === 'failed') return 'error'
  return 'warning'
}

function formatShortPreviewTime(iso: string): string {
  const full = formatDetectionDateTime(iso)
  return full.length >= 16 ? full.slice(5, 16) : full
}

onMounted(load)
</script>

<template>
  <div :class="[embedded ? 'detection-tasks-embedded' : 'page-container detection-tasks-page']">
    <PageHeader v-if="!embedded" title="定时巡检任务" subtitle="自由编排多站点模型的周期保活、定点触发与可用性巡检" />

    <PineSummary
      v-if="pine"
      :items="[
        ['定时计划', summaryStats.total],
        ['运行中', summaryStats.enabled, 'good'],
        ['覆盖站点模型', summaryStats.coveredCount],
        ['近期含失败', summaryStats.failedRecent, summaryStats.failedRecent > 0 ? 'bad' : undefined]
      ]"
    />

    <NCard size="small" class="tasks-toolbar-card">
      <div class="tasks-toolbar">
        <div class="tasks-toolbar-left">
          <NInput
            v-model:value="searchKeyword"
            class="tasks-search-input"
            clearable
            placeholder="搜索任务名、站点或模型..."
          />
          <div class="pine-segments" role="group" aria-label="按启用状态筛选">
            <button type="button" :aria-pressed="statusFilter === 'all'" @click="statusFilter = 'all'">
              全部 ({{ tasks.length }})
            </button>
            <button type="button" :aria-pressed="statusFilter === 'enabled'" @click="statusFilter = 'enabled'">
              已启用 ({{ summaryStats.enabled }})
            </button>
            <button type="button" :aria-pressed="statusFilter === 'disabled'" @click="statusFilter = 'disabled'">
              已禁用 ({{ tasks.length - summaryStats.enabled }})
            </button>
          </div>
        </div>
        <div class="tasks-toolbar-right">
          <NTooltip trigger="hover">
            <template #trigger>
              <NButton
                size="small"
                :type="privacyMask ? 'warning' : 'default'"
                secondary
                @click="privacyMask = !privacyMask"
              >
                {{ privacyMask ? '已开启脱敏' : '脱敏显示' }}
              </NButton>
            </template>
            开启后将页面中的站点名称匿名化为「站点 #01」，方便截屏或演示时保护隐私。
          </NTooltip>
          <NButton size="small" secondary :loading="loading" @click="load">刷新</NButton>
          <NButton size="small" type="primary" @click="openCreateDrawer()">+ 新建定时任务</NButton>
        </div>
      </div>
    </NCard>

    <NCard v-if="!loading && tasks.length === 0" class="tasks-empty-card">
      <NEmpty description="暂无定时巡检计划，点击下方按钮即可快速编排多站点定时触发任务">
        <template #extra>
          <NSpace justify="center">
            <NButton type="primary" @click="openCreateDrawer('keepalive4h45m')">
              + 新建 4h45m 窗口保活任务
            </NButton>
            <NButton secondary @click="openCreateDrawer()">自定义新建</NButton>
          </NSpace>
        </template>
      </NEmpty>
    </NCard>

    <NCard v-else-if="!loading && filteredTasks.length === 0" class="tasks-empty-card">
      <NEmpty description="当前筛选条件下没有匹配的定时任务" />
    </NCard>

    <div v-else class="task-card-list">
      <NCard v-for="task in filteredTasks" :key="task.id" class="task-card" :class="{ paused: !task.isEnabled }" size="small">
        <div class="task-card-top">
          <div class="task-card-title-area">
            <div class="task-title-line">
              <span class="status-dot" :class="task.isEnabled ? 'on' : 'off'" />
              <strong class="task-name">{{ task.name }}</strong>
              <NTag size="tiny" :type="task.isEnabled ? 'success' : 'default'" :bordered="false">
                {{ task.isEnabled ? '运行中' : '已暂停' }}
              </NTag>
              <NTag v-if="task.isEnabled && task.nextRunAt" size="tiny" type="info" :bordered="false">
                下次：{{ formatDetectionDateTime(task.nextRunAt) }}
              </NTag>
            </div>
            <div class="task-badges-row">
              <NTag size="tiny" :bordered="false">
                {{ formatTaskScheduleBadge(task.intervalSeconds, task.scheduleConfig, task.jitterSeconds) }}
              </NTag>
              <NTag
                v-for="tag in taskExtraPolicyTags(task)"
                :key="tag"
                size="tiny"
                :bordered="false"
                type="default"
              >
                {{ tag }}
              </NTag>
              <NTag v-if="(task.missingTargetCount || 0) > 0" size="tiny" type="warning" :bordered="false">
                {{ task.missingTargetCount }} 个原目标已失效
              </NTag>
            </div>
          </div>

          <NSpace :size="6" :wrap="false" class="task-actions">
            <NButton size="tiny" secondary @click="openEditDrawer(task)">编辑</NButton>
            <NButton size="tiny" secondary @click="handleToggle(task)">{{ task.isEnabled ? '暂停' : '启用' }}</NButton>
            <NButton size="tiny" type="primary" secondary :loading="executing === task.id" @click="handleExecute(task)">
              立即执行
            </NButton>
            <NPopconfirm @positive-click="handleDelete(task)">
              <template #trigger>
                <NButton size="tiny" quaternary type="error">删除</NButton>
              </template>
              确定删除定时任务「{{ task.name }}」吗？
            </NPopconfirm>
          </NSpace>
        </div>

        <div class="task-targets-section">
          <span class="task-targets-label">
            <template v-if="task.targetMode === 'all'">执行目标：全部站点模型</template>
            <template v-else-if="task.targetMode === 'model'">
              执行目标：{{ task.modelName || '指定模型' }}（按模型，旧任务）
            </template>
            <template v-else-if="resolveTaskTargets(task).length === 0">
              执行目标：所选目标已全部失效（请点击「编辑」重新选择）
            </template>
            <template v-else>
              执行目标（{{ resolveTaskTargets(task).length }}）：
            </template>
          </span>
          <div v-if="resolveTaskTargets(task).length > 0" class="task-targets-chips">
            <NTag
              v-for="tgt in visibleTargetsForTask(task)"
              :key="tgt.mappingId"
              size="small"
              :type="isTargetDisabled(tgt) ? 'warning' : 'default'"
              :bordered="false"
              class="target-chip"
            >
              {{ formatDisplayTarget(tgt) }}
            </NTag>
            <NButton
              v-if="resolveTaskTargets(task).length > 10"
              size="tiny"
              text
              type="primary"
              @click="expandedTargets[task.id] = !expandedTargets[task.id]"
            >
              {{ expandedTargets[task.id] ? '收起' : `展开全部 (${resolveTaskTargets(task).length})` }}
            </NButton>
          </div>
        </div>

        <div class="task-footer-bar">
          <div class="task-last-summary">
            <span>上次执行：{{ formatDetectionDateTime(task.lastExecutionStartedAt) }}</span>
            <NTag v-if="task.lastExecutionStatus" size="tiny" :type="historyStatusType(task.lastExecutionStatus)" :bordered="false">
              {{ task.lastExecutionStatus }}
            </NTag>
            <span v-if="task.lastExecutionSummary" class="last-summary-text">{{ task.lastExecutionSummary }}</span>
          </div>
          <NButton
            size="tiny"
            quaternary
            @click="expandedHistory[task.id] = !expandedHistory[task.id]"
          >
            {{ expandedHistory[task.id] ? '收起历史 ▲' : `执行历史 (${task.executionHistory.length}) ▾` }}
          </NButton>
        </div>

        <div v-if="expandedHistory[task.id]" class="history-table-scroll">
          <div class="history-table">
            <div class="history-head"><span>开始时间</span><span>耗时</span><span>状态</span><span>摘要</span></div>
            <div v-for="(h, idx) in task.executionHistory" :key="idx" class="history-row">
              <span>{{ formatDetectionDateTime(h.startedAt) }}</span>
              <span>{{ historyDuration(h.startedAt, h.finishedAt) }}</span>
              <NTag size="tiny" :type="historyStatusType(h.status)" :bordered="false">{{ h.status }}</NTag>
              <span class="history-summary">{{ h.summary || '-' }}</span>
            </div>
            <div v-if="task.executionHistory.length === 0" class="history-empty">暂无执行历史</div>
          </div>
        </div>
      </NCard>
    </div>

    <!-- 新建 / 编辑抽屉：结构清晰、分块对齐、高自由度 -->
    <NDrawer v-model:show="drawerVisible" placement="right" :width="'min(800px, 96vw)'" :mask-closable="false">
      <NDrawerContent :title="editingTaskId ? '编辑定时检测任务' : '新建定时检测任务'" closable :native-scrollbar="false">
        <div class="drawer-stack">
          <!-- 区块 1：基本信息 -->
          <section class="drawer-section">
            <div class="drawer-section-head">
              <span class="section-step">1</span>
              <h4>任务名称</h4>
            </div>
            <NInput
              v-model:value="editor.name"
              placeholder="例如：5 小时滚动额度定时保活 / 每日早晚可用性巡检"
              maxlength="200"
            />
          </section>

          <!-- 区块 2：调度策略（间隔 / 每日定点 / Cron + 抖动 + 生效时段 + 实时预览） -->
          <section class="drawer-section">
            <div class="drawer-section-head">
              <span class="section-step">2</span>
              <h4>调度策略</h4>
              <NRadioGroup
                :value="editor.scheduleMode"
                size="small"
                class="section-head-right"
                @update:value="handleScheduleModeChange"
              >
                <NRadioButton value="interval">固定周期</NRadioButton>
                <NRadioButton value="daily">每日定点</NRadioButton>
                <NRadioButton value="cron">Cron 表达式</NRadioButton>
              </NRadioGroup>
            </div>

            <!-- 模式 A：固定周期 -->
            <div v-if="editor.scheduleMode === 'interval'" class="schedule-mode-panel">
              <div class="interval-inputs-row">
                <div class="interval-field">
                  <NInputNumber v-model:value="editor.hours" :min="0" :max="168" :precision="0" size="small" />
                  <span>小时</span>
                </div>
                <div class="interval-field">
                  <NInputNumber v-model:value="editor.minutes" :min="0" :max="59" :precision="0" size="small" />
                  <span>分钟</span>
                </div>
                <div class="interval-field">
                  <NInputNumber v-model:value="editor.seconds" :min="0" :max="59" :precision="0" size="small" />
                  <span>秒</span>
                </div>
                <span
                  class="interval-total-badge"
                  :class="{ invalid: editorIntervalSeconds < MIN_INTERVAL_SECONDS || editorIntervalSeconds > MAX_INTERVAL_SECONDS }"
                >
                  <template v-if="editorIntervalSeconds < MIN_INTERVAL_SECONDS">最少 {{ MIN_INTERVAL_SECONDS }} 秒</template>
                  <template v-else-if="editorIntervalSeconds > MAX_INTERVAL_SECONDS">最多 7 天</template>
                  <template v-else>每 {{ formatDurationLabel(editorIntervalSeconds) }}</template>
                </span>
              </div>
              <div class="preset-chips-row">
                <span class="sub-label">快捷周期：</span>
                <NTooltip v-for="p in INTERVAL_PRESETS" :key="p.seconds" :disabled="!p.hint" trigger="hover">
                  <template #trigger>
                    <NButton
                      size="tiny"
                      :type="editorIntervalSeconds === p.seconds ? 'primary' : 'default'"
                      :secondary="editorIntervalSeconds === p.seconds || !!p.hint"
                      @click="applyIntervalPreset(p.seconds)"
                    >
                      {{ p.label }}
                    </NButton>
                  </template>
                  {{ p.hint }}
                </NTooltip>
              </div>
            </div>

            <!-- 模式 B：每日指定时间点 -->
            <div v-else-if="editor.scheduleMode === 'daily'" class="schedule-mode-panel">
              <div class="daily-times-row">
                <NTag
                  v-for="t in editor.dailyTimes"
                  :key="t"
                  type="info"
                  closable
                  :bordered="false"
                  @close="removeDailyTime(t)"
                >
                  {{ t }}
                </NTag>
                <div class="add-time-inline">
                  <NInput
                    v-model:value="newDailyTimeInput"
                    size="small"
                    placeholder="HH:MM 如 07:30"
                    style="width: 126px"
                    @keyup.enter="addDailyTime"
                  />
                  <NButton size="small" secondary @click="addDailyTime">添加</NButton>
                </div>
              </div>
              <div class="preset-chips-row">
                <span class="sub-label">时间模板：</span>
                <NTooltip v-for="p in DAILY_PRESETS" :key="p.label" :disabled="!p.hint" trigger="hover">
                  <template #trigger>
                    <NButton size="tiny" secondary @click="editor.dailyTimes = [...p.times]">
                      {{ p.label }}
                    </NButton>
                  </template>
                  {{ p.hint }}
                </NTooltip>
              </div>
              <div class="preset-chips-row">
                <span class="sub-label">生效星期：</span>
                <NButton
                  size="tiny"
                  :type="editor.weekdays.length === 0 ? 'primary' : 'default'"
                  :secondary="editor.weekdays.length === 0"
                  @click="editor.weekdays = []"
                >
                  每天
                </NButton>
                <NButton
                  v-for="w in WEEKDAY_OPTIONS"
                  :key="w.value"
                  size="tiny"
                  :type="editor.weekdays.includes(w.value) ? 'primary' : 'default'"
                  :secondary="editor.weekdays.includes(w.value)"
                  @click="toggleWeekday(w.value)"
                >
                  {{ w.label }}
                </NButton>
                <span class="sub-hint">（当前：{{ formatWeekdaysLabel(editor.weekdays) }}）</span>
              </div>
            </div>

            <!-- 模式 C：Cron 表达式 -->
            <div v-else class="schedule-mode-panel">
              <div class="cron-input-row">
                <NInput
                  v-model:value="editor.cronExpr"
                  class="mono-input"
                  placeholder="分 时 日 月 周，例如 5 */5 * * * 或 0 8 * * 1"
                />
              </div>
              <div class="preset-chips-row">
                <span class="sub-label">常用 Cron：</span>
                <NTooltip v-for="p in CRON_PRESETS" :key="p.expr" trigger="hover">
                  <template #trigger>
                    <NButton
                      size="tiny"
                      :type="editor.cronExpr.trim() === p.expr ? 'primary' : 'default'"
                      secondary
                      @click="editor.cronExpr = p.expr"
                    >
                      {{ p.label }}
                    </NButton>
                  </template>
                  <code>{{ p.expr }}</code> · {{ p.hint }}
                </NTooltip>
              </div>
            </div>

            <!-- 抖动与生效时段 -->
            <div class="policy-two-col">
              <div class="policy-box">
                <div class="policy-box-label">随机抖动</div>
                <div class="policy-box-control">
                  <NRadioGroup v-model:value="editor.jitterMode" size="small">
                    <NRadioButton v-if="editor.scheduleMode === 'interval'" value="auto">
                      自动（±{{ formatDurationLabel(computeJitterSeconds(editorIntervalSeconds)) }}）
                    </NRadioButton>
                    <NRadioButton value="off">精确不抖动</NRadioButton>
                    <NRadioButton value="custom">自定义</NRadioButton>
                  </NRadioGroup>
                  <div v-if="editor.jitterMode === 'custom'" class="inline-mini-field">
                    <NInputNumber
                      v-model:value="editor.jitterSeconds"
                      :min="5"
                      :max="MAX_CUSTOM_JITTER_SECONDS"
                      :precision="0"
                      size="small"
                      style="width: 110px"
                    />
                    <span class="sub-hint">秒（上限 30 分钟）</span>
                  </div>
                </div>
              </div>

              <div class="policy-box">
                <div class="policy-box-label">
                  <span>生效时段（免打扰）</span>
                  <NSwitch v-model:value="editor.activeWindowEnabled" size="small" />
                </div>
                <div v-if="editor.activeWindowEnabled" class="window-time-row">
                  <NInput v-model:value="editor.activeWindowStart" size="small" placeholder="07:00" style="width: 96px" />
                  <span class="sub-hint">至</span>
                  <NInput v-model:value="editor.activeWindowEnd" size="small" placeholder="23:30" style="width: 96px" />
                  <span class="sub-hint">支持跨午夜</span>
                </div>
                <div v-else class="sub-hint">全天 24 小时生效</div>
              </div>
            </div>

            <!-- 未来触发时间实时预览 -->
            <div class="preview-strip">
              <span class="preview-title">未来触发预览：</span>
              <span v-if="previewLoading" class="sub-hint">计算中...</span>
              <span v-else-if="previewError" class="preview-error">{{ previewError }}</span>
              <template v-else-if="previewRuns.length > 0">
                <NTag v-for="(t, idx) in previewRuns" :key="idx" size="tiny" type="success" :bordered="false">
                  {{ formatShortPreviewTime(t) }}
                </NTag>
              </template>
              <span v-else class="sub-hint">-</span>
            </div>
          </section>

          <!-- 区块 3：执行目标（可视化分组勾选面板） -->
          <section class="drawer-section">
            <div class="drawer-section-head">
              <span class="section-step">3</span>
              <h4>执行目标</h4>
              <NRadioGroup v-model:value="editor.targetMode" size="small" class="section-head-right">
                <NRadioButton value="mappings">指定站点模型（多选）</NRadioButton>
                <NRadioButton value="all">全部站点模型</NRadioButton>
              </NRadioGroup>
            </div>

            <NAlert type="info" :show-icon="true" class="rule-guarantee-alert">
              <template v-if="editor.targetMode === 'all'">
                将按启停状态巡检全部站点模型映射（共 {{ availableTargets.length }} 个）：<strong>未禁用即执行，已禁用自动跳过</strong>。
              </template>
              <template v-else>
                <strong>执行规则</strong>：不管额度与否，仅看启停状态——站点、模型与映射均未禁用时直接执行，处于禁用状态时自动跳过（恢复启用后下次自动执行）。
              </template>
            </NAlert>

            <div v-if="editor.targetMode === 'mappings'" class="visual-picker">
              <div class="picker-filter-bar">
                <NInput
                  v-model:value="targetSearch"
                  size="small"
                  clearable
                  class="picker-search"
                  placeholder="搜索站点名、模型名或平台关键字..."
                />
                <NRadioGroup v-model:value="targetViewBy" size="small">
                  <NRadioButton value="site">按站点</NRadioButton>
                  <NRadioButton value="model">按模型</NRadioButton>
                </NRadioGroup>
                <NRadioGroup v-model:value="targetEnableFilter" size="small">
                  <NRadioButton value="all">全部</NRadioButton>
                  <NRadioButton value="enabled">仅已启用</NRadioButton>
                  <NRadioButton value="disabled">仅已禁用</NRadioButton>
                </NRadioGroup>
              </div>

              <div class="picker-platform-bar">
                <div class="platform-pills">
                  <button
                    v-for="pf in pickerPlatformFilters"
                    :key="pf.key"
                    type="button"
                    class="platform-pill"
                    :class="{ active: targetPlatformFilter === pf.key }"
                    @click="targetPlatformFilter = pf.key"
                  >
                    {{ pf.label }} <span>{{ pf.count }}</span>
                  </button>
                </div>
                <div class="picker-bulk-actions">
                  <span class="selected-stat">
                    已选 <strong>{{ editor.targetMappingIds.length }}</strong> 项（{{ selectedSiteCount }} 站点）
                  </span>
                  <NButton size="tiny" quaternary @click="selectAllFiltered">全选筛选</NButton>
                  <NButton size="tiny" quaternary @click="invertFiltered">反选</NButton>
                  <NButton
                    v-if="editor.targetMappingIds.length > 0"
                    size="tiny"
                    quaternary
                    type="error"
                    @click="editor.targetMappingIds = []"
                  >
                    清空
                  </NButton>
                </div>
              </div>

              <div class="picker-groups-scroll">
                <NEmpty v-if="pickerGroups.length === 0" description="没有符合筛选条件的站点模型" size="small" />
                <div v-for="grp in pickerGroups" :key="grp.key" class="picker-group-card">
                  <div class="picker-group-head">
                    <div class="picker-group-title-wrap">
                      <strong class="picker-group-title">{{ grp.title }}</strong>
                      <NTag
                        v-for="b in grp.badges"
                        :key="b.text"
                        size="tiny"
                        :type="b.type"
                        :bordered="false"
                      >
                        {{ b.text }}
                      </NTag>
                    </div>
                    <NButton
                      size="tiny"
                      quaternary
                      type="primary"
                      @click="isGroupAllSelected(grp.items) ? unselectGroupItems(grp.items) : selectGroupItems(grp.items)"
                    >
                      {{ isGroupAllSelected(grp.items) ? '取消本组' : `全选本组 (${grp.items.length})` }}
                    </NButton>
                  </div>
                  <div class="picker-chip-grid">
                    <button
                      v-for="item in grp.items"
                      :key="item.mappingId"
                      type="button"
                      class="selectable-chip"
                      :class="{ selected: isSelected(item.mappingId), disabledTarget: isTargetDisabled(item) }"
                      :title="isTargetDisabled(item) ? '当前已禁用，定时任务执行时将自动跳过；恢复启用后自动执行' : ''"
                      @click="toggleMapping(item.mappingId)"
                    >
                      <span class="chip-check">{{ isSelected(item.mappingId) ? '✓' : '' }}</span>
                      <span class="chip-text">
                        {{ targetViewBy === 'site' ? item.remoteModelName : displaySiteName(item.siteName) }}
                      </span>
                      <span v-if="targetViewBy === 'model' && item.siteIsEnabled === false" class="chip-badge">已禁用</span>
                      <span v-if="item.mappingIsEnabled === false" class="chip-badge">映射禁用</span>
                      <span v-if="targetViewBy === 'site' && item.modelIsEnabled === false" class="chip-badge">模型禁用</span>
                    </button>
                  </div>
                </div>
              </div>

              <div v-if="selectedTargetsDetailed.length > 0" class="selected-preview-box">
                <span class="sub-label">已选目标：</span>
                <div class="selected-preview-tags">
                  <NTag
                    v-for="item in selectedTargetsDetailed.slice(0, 12)"
                    :key="item.mappingId"
                    size="tiny"
                    type="info"
                    closable
                    :bordered="false"
                    @close="toggleMapping(item.mappingId)"
                  >
                    {{ formatDisplayTarget(item) }}
                  </NTag>
                  <span v-if="selectedTargetsDetailed.length > 12" class="sub-hint">
                    等共 {{ selectedTargetsDetailed.length }} 项
                  </span>
                </div>
              </div>
            </div>
          </section>

          <!-- 区块 4：高级执行策略（默认折叠，高自由度按需配置） -->
          <section class="drawer-section drawer-section-collapse">
            <NCollapse>
              <NCollapseItem title="高级执行选项（错峰延迟 / 并发上限 / 自定义提示词 / Token 上限）" name="adv">
                <div class="adv-grid">
                  <div class="adv-field">
                    <div class="adv-label">站点间错峰延迟（秒）</div>
                    <NInputNumber v-model:value="editor.staggerDelaySeconds" :min="0" :max="60" :precision="0" size="small" />
                    <div class="sub-hint">多站点依次请求时的间隔秒数（0 表示不等待），可防同秒并发撞风控。</div>
                  </div>

                  <div class="adv-field">
                    <div class="adv-label">单任务并发上限</div>
                    <NInputNumber v-model:value="editor.concurrency" :min="0" :max="10" :precision="0" size="small" />
                    <div class="sub-hint">0 表示跟随系统全局检测并发；1 表示严格串行逐个请求。</div>
                  </div>

                  <div class="adv-field">
                    <div class="adv-label">最大输出 Token（max_tokens）</div>
                    <NInputNumber v-model:value="editor.maxOutputTokens" :min="0" :max="256" :precision="0" size="small" />
                    <div class="sub-hint">0 为默认 64；调小可进一步省额度（Responses 协议自动保底 16）。</div>
                  </div>

                  <div class="adv-field adv-field-full">
                    <div class="adv-label">自定义探测提示词</div>
                    <NInput
                      v-model:value="editor.customPrompt"
                      size="small"
                      placeholder="留空则使用系统内置随机轻量短题；也可填写如：1+1=? 或 回复 OK"
                      maxlength="500"
                    />
                  </div>
                </div>
              </NCollapseItem>
            </NCollapse>
          </section>
        </div>

        <template #footer>
          <div class="drawer-footer-bar">
            <NCheckbox v-if="!editingTaskId" v-model:checked="editor.executeImmediately">
              创建后立即执行一次
            </NCheckbox>
            <span v-else class="sub-hint">保存后将立即按新策略重新计算下次执行时间</span>
            <NSpace>
              <NButton @click="drawerVisible = false">取消</NButton>
              <NButton type="primary" :loading="saving" @click="handleSaveDrawer">
                {{ editingTaskId ? '保存修改' : '创建任务' }}
              </NButton>
            </NSpace>
          </div>
        </template>
      </NDrawerContent>
    </NDrawer>
  </div>
</template>

<style scoped>
.detection-tasks-page,
.detection-tasks-embedded {
  min-width: 0;
}

.tasks-toolbar-card {
  margin-bottom: 14px;
}

.tasks-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px;
}

.tasks-toolbar-left,
.tasks-toolbar-right {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
}

.tasks-search-input {
  width: min(260px, 100%);
}

.tasks-empty-card {
  padding: 20px 0;
}

.task-card-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.task-card {
  min-width: 0;
  transition: border-color 0.2s ease;
}

.task-card.paused {
  opacity: 0.82;
}

.task-card-top {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}

.task-card-title-area {
  min-width: 0;
  flex: 1 1 320px;
}

.task-title-line {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}

.status-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
}

.status-dot.on {
  background: #18a058;
  box-shadow: 0 0 0 3px rgba(24, 160, 88, 0.16);
}

.status-dot.off {
  background: #94a3b8;
}

.task-name {
  font-size: 15px;
  color: var(--text-primary);
}

.task-badges-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 8px;
}

.task-targets-section {
  margin-top: 12px;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.08));
  border: 1px solid var(--border-color-soft, rgba(148, 163, 184, 0.18));
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.task-targets-label {
  font-size: 12px;
  font-weight: 500;
  color: var(--text-color-secondary);
}

.task-targets-chips {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.target-chip {
  font-size: 12px;
}

.task-footer-bar {
  margin-top: 12px;
  padding-top: 10px;
  border-top: 1px solid var(--border-color-soft, rgba(148, 163, 184, 0.18));
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
}

.task-last-summary {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  font-size: 12px;
  color: var(--text-color-secondary);
}

.last-summary-text {
  color: var(--text-primary);
}

.history-table-scroll {
  width: 100%;
  overflow-x: auto;
  margin-top: 10px;
}

.history-table {
  min-width: 600px;
  border: 1px solid var(--border-color-soft, rgba(148, 163, 184, 0.2));
  border-radius: 8px;
  overflow: hidden;
}

.history-head,
.history-row {
  display: grid;
  grid-template-columns: 168px 72px 86px minmax(180px, 1fr);
  gap: 10px;
  align-items: center;
  padding: 9px 12px;
  font-size: 12.5px;
}

.history-head {
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.08));
  color: var(--text-color-secondary);
  font-weight: 600;
}

.history-row {
  border-top: 1px solid var(--border-color-soft, rgba(148, 163, 184, 0.14));
}

.history-summary {
  color: var(--text-primary);
  word-break: break-word;
}

.history-empty {
  padding: 12px;
  text-align: center;
  font-size: 12px;
  color: var(--text-color-secondary);
}

/* ---- Drawer 结构化编辑样式 ---- */
.drawer-stack {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.drawer-section {
  background: var(--bg-card);
  border: 1px solid var(--border-color-global);
  border-radius: 12px;
  padding: 14px 16px;
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.drawer-section-collapse {
  padding: 10px 16px;
}

.drawer-section-head {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}

.drawer-section-head h4 {
  margin: 0;
  font-size: 14px;
  font-weight: 650;
  color: var(--text-primary);
}

.section-step {
  width: 20px;
  height: 20px;
  border-radius: 50%;
  background: var(--pine-wash, rgba(23, 100, 206, 0.12));
  color: var(--primary-color, #1764ce);
  font-size: 12px;
  font-weight: 700;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

.section-head-right {
  margin-left: auto;
}

.schedule-mode-panel {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.interval-inputs-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}

.interval-field {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--text-color-secondary);
}

.interval-field :deep(.n-input-number) {
  width: 92px;
}

.interval-total-badge {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--primary-color, #1764ce);
  background: var(--pine-wash, rgba(23, 100, 206, 0.1));
  padding: 3px 10px;
  border-radius: 999px;
}

.interval-total-badge.invalid {
  color: #d03050;
  background: rgba(208, 48, 80, 0.1);
}

.preset-chips-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.sub-label {
  font-size: 12px;
  color: var(--text-color-secondary);
  flex-shrink: 0;
}

.sub-hint {
  font-size: 12px;
  color: var(--text-color-secondary);
}

.daily-times-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.add-time-inline {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.mono-input :deep(input) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
}

.policy-two-col {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
  padding-top: 8px;
  border-top: 1px dashed var(--border-color-soft, rgba(148, 163, 184, 0.28));
}

.policy-box {
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.06));
  border: 1px solid var(--border-color-soft, rgba(148, 163, 184, 0.18));
  border-radius: 10px;
  padding: 10px 12px;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.policy-box-label {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 12.5px;
  font-weight: 600;
  color: var(--text-primary);
}

.policy-box-control {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.inline-mini-field,
.window-time-row {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}

.preview-strip {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.08));
  font-size: 12px;
}

.preview-title {
  color: var(--text-color-secondary);
  font-weight: 500;
}

.preview-error {
  color: #d03050;
  font-weight: 500;
}

/* ---- 可视化多选目标面板 ---- */
.visual-picker {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.picker-filter-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}

.picker-search {
  flex: 1 1 200px;
  min-width: 160px;
}

.picker-platform-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
}

.platform-pills {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.platform-pill {
  border: 1px solid var(--border-color-global);
  background: var(--bg-card);
  color: var(--text-color-secondary);
  border-radius: 999px;
  padding: 3px 10px;
  font-size: 12px;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 4px;
  transition: all 0.15s ease;
}

.platform-pill:hover {
  border-color: var(--primary-color, #1764ce);
  color: var(--primary-color, #1764ce);
}

.platform-pill.active {
  background: var(--pine-wash, rgba(23, 100, 206, 0.12));
  border-color: var(--primary-color, #1764ce);
  color: var(--primary-color, #1764ce);
  font-weight: 600;
}

.platform-pill span {
  opacity: 0.78;
  font-variant-numeric: tabular-nums;
}

.picker-bulk-actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 4px;
}

.selected-stat {
  font-size: 12px;
  color: var(--text-color-secondary);
  margin-right: 4px;
}

.picker-groups-scroll {
  max-height: 290px;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 2px;
}

.picker-group-card {
  border: 1px solid var(--border-color-soft, rgba(148, 163, 184, 0.24));
  border-radius: 10px;
  padding: 10px 12px;
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.05));
}

.picker-group-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}

.picker-group-title-wrap {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  min-width: 0;
}

.picker-group-title {
  font-size: 13px;
  color: var(--text-primary);
}

.picker-chip-grid {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.selectable-chip {
  border: 1px solid var(--border-color-global);
  background: var(--bg-card);
  color: var(--text-primary);
  border-radius: 8px;
  padding: 5px 10px;
  font-size: 12px;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  transition: all 0.15s ease;
}

.selectable-chip:hover {
  border-color: var(--primary-color, #1764ce);
}

.selectable-chip.selected {
  background: var(--pine-wash, rgba(23, 100, 206, 0.12));
  border-color: var(--primary-color, #1764ce);
  color: var(--primary-color, #1764ce);
  font-weight: 600;
}

.selectable-chip.disabledTarget:not(.selected) {
  opacity: 0.72;
}

.chip-check {
  width: 14px;
  height: 14px;
  border-radius: 4px;
  border: 1px solid currentColor;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  font-size: 10px;
  line-height: 1;
  opacity: 0.65;
}

.selectable-chip.selected .chip-check {
  background: var(--primary-color, #1764ce);
  border-color: var(--primary-color, #1764ce);
  color: #fff;
  opacity: 1;
}

.chip-badge {
  font-size: 10.5px;
  padding: 0 4px;
  border-radius: 4px;
  background: rgba(240, 160, 32, 0.18);
  color: #b4690e;
}

.rule-guarantee-alert {
  font-size: 12.5px;
}

.selected-preview-box {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.06));
  border: 1px dashed var(--border-color-global);
}

.selected-preview-tags {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 5px;
}

/* ---- 高级执行选项 ---- */
.adv-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px 16px;
}

.adv-field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.adv-field-full {
  grid-column: 1 / -1;
}

.adv-label {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 12.5px;
  font-weight: 600;
  color: var(--text-primary);
}

.drawer-footer-bar {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
}

@media (max-width: 760px) {
  .policy-two-col,
  .adv-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
