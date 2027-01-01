import { httpGet, httpPost, httpPut, httpDelete } from './http'

/** 可选站点模型目标（包含已禁用站点上的映射，便于预先加入任务；执行时仅看启停状态，未禁用就执行，禁用则跳过）。 */
export interface DetectionTargetOption {
  mappingId: string
  siteId: string
  siteName: string
  siteIsEnabled?: boolean
  mappingIsEnabled?: boolean
  modelIsEnabled?: boolean
  managedSource?: string
  remoteModelName: string
  modelLibraryItemId: string
  modelName: string
}

export type DetectionTaskTargetMode = 'all' | 'mappings' | 'model'
export type DetectionScheduleMode = 'interval' | 'daily' | 'cron'
export type DetectionJitterMode = 'auto' | 'off' | 'custom'

export interface DetectionTaskScheduleConfig {
  scheduleMode: DetectionScheduleMode
  dailyTimes?: string[]
  /** 0=周日, 1=周一 .. 6=周六；留空表示每天。 */
  weekdays?: number[]
  cronExpr?: string

  jitterMode: DetectionJitterMode
  jitterSeconds?: number

  activeWindowStart?: string
  activeWindowEnd?: string

  staggerDelaySeconds?: number
  concurrency?: number
  customPrompt?: string
  maxOutputTokens?: number
}

export interface DetectionTaskItem {
  id: string
  name: string
  /** 执行间隔（秒），范围 10 ~ 604800（7 天）。 */
  intervalSeconds: number
  /** 本任务实际生效的随机抖动上限（秒；0 表示精确不抖动）。 */
  jitterSeconds?: number
  /** 高自由度调度与执行策略。 */
  scheduleConfig?: DetectionTaskScheduleConfig
  isEnabled: boolean
  /** 目标模式：all=全部站点模型，mappings=指定多个站点模型，model=遗留按模型。 */
  targetMode?: DetectionTaskTargetMode
  /** 遗留单选字段（当且仅当只绑定了 1 个站点模型时填充）。 */
  siteModelMappingId: string | null
  /** 绑定的多个站点模型映射 ID（多选）。 */
  siteModelMappingIds?: string[]
  /** 绑定的多个站点模型详情。 */
  targets?: DetectionTargetOption[]
  /** 已失效或被删除的绑定目标数（不会静默回退为全量探测）。 */
  missingTargetCount?: number
  siteName: string | null
  siteIsEnabled?: boolean | null
  remoteModelName: string | null
  /** 遗留字段：按模型检测的旧任务。 */
  modelLibraryItemId: string | null
  modelName: string | null
  createdAt: string
  /** 下次预计自动执行时间（启用中任务）。 */
  nextRunAt?: string | null
  lastExecutionSummary: string | null
  lastExecutionStatus: string | null
  lastExecutionStartedAt: string | null
  lastExecutionFinishedAt: string | null
  executionHistory: Array<{ startedAt: string; finishedAt: string | null; status: string; summary: string | null }>
}

export interface UpsertDetectionTaskRequest {
  name: string
  intervalSeconds: number
  targetMode?: 'all' | 'mappings'
  siteModelMappingIds?: string[]
  siteModelMappingId?: string | null
  modelLibraryItemId?: string | null
  scheduleConfig?: DetectionTaskScheduleConfig
}

export type CreateDetectionTaskRequest = UpsertDetectionTaskRequest

export interface SchedulePreviewResponse {
  nextRuns: string[]
  jitterSeconds: number
  scheduleConfig: DetectionTaskScheduleConfig
}

export async function listDetectionTasks(): Promise<{ tasks: DetectionTaskItem[]; availableTargets: DetectionTargetOption[] }> {
  return httpGet('/api/admin/detection-tasks')
}
export async function createDetectionTask(payload: CreateDetectionTaskRequest): Promise<{ id: string }> {
  return httpPost<{ id: string }>('/api/admin/detection-tasks', payload)
}
export async function updateDetectionTask(id: string, payload: UpsertDetectionTaskRequest): Promise<{ id: string }> {
  return httpPut<{ id: string }>(`/api/admin/detection-tasks/${id}`, payload)
}
export async function previewDetectionTaskSchedule(payload: {
  intervalSeconds: number
  scheduleConfig: DetectionTaskScheduleConfig
  count?: number
}): Promise<SchedulePreviewResponse> {
  return httpPost<SchedulePreviewResponse>(
    '/api/admin/detection-tasks/preview-schedule',
    payload,
    { skipErrorNotify: true }
  )
}
export async function toggleDetectionTask(id: string): Promise<{ isEnabled: boolean }> {
  return httpPost<{ isEnabled: boolean }>(`/api/admin/detection-tasks/${id}/toggle`)
}
export async function executeDetectionTask(id: string): Promise<void> {
  // 多站点同步探测可能超过默认 30s 超时，放宽至 3 分钟避免误报超时。
  await httpPost(`/api/admin/detection-tasks/${id}/execute`, undefined, { timeout: 180000 })
}
export async function deleteDetectionTask(id: string): Promise<void> {
  await httpDelete(`/api/admin/detection-tasks/${id}`)
}
