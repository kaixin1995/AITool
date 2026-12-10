<script setup lang="ts">
import { computed, h, onMounted, onUnmounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import {
  NAlert,
  NBadge,
  NButton,
  NCollapse,
  NCollapseItem,
  NDrawer,
  NDrawerContent,
  NEmpty,
  NForm,
  NFormItem,
  NGrid,
  NGridItem,
  NInput,
  NInputNumber,
  NModal,
  NPopconfirm,
  NProgress,
  NSelect,
  NSpace,
  NSwitch,
  NTag,
  NTooltip,
  useDialog,
  useMessage,
  type SelectOption
} from 'naive-ui'
import {
  getHeaderProfiles,
  createHeaderProfile,
  updateHeaderProfile,
  deleteHeaderProfile,
  previewHeaders,
  startAiLatestVersionTask,
  getAiLatestVersionTask,
  cancelAiLatestVersionTask,
  getAiLatestVersionLogs,
  clearAiLatestVersionLogs,
  type HeaderProfile,
  type HeaderProfilePayload,
  type AiLatestVersionResponse,
  type VersionCheckTaskSnapshot,
  type VersionCheckLogEntry
} from '@/api/headerProfiles'
import JsonDiffView from '@/components/JsonDiffView.vue'
import { validateHeaderProfileForWorkBuddy } from '@/utils/workbuddyHeaderGuard'
import { validateAndFormatExtraHeadersJson } from '@/views/models/headerPresetState'
import { isNewerVersion, proposeClaudeDesktopHeaders } from './claudeDesktopVersionState'
import {
  buildSlowCheckHint,
  formatDurationMs,
  getProgressStatus,
  getVersionCheckStatusMeta,
  getVersionCheckTriggerLabel,
  summarizeVersionCheckLogs
} from './headerVersionCheckState'

const message = useMessage()
const dialog = useDialog()
const router = useRouter()
const loading = ref(false)
const profiles = ref<HeaderProfile[]>([])

// —— AI 查最新版（异步实时进度任务 + 排查明细） ——
const aiCheckingId = ref<string | null>(null)
const showAiModal = ref(false)
const aiResult = ref<AiLatestVersionResponse | null>(null)
const aiTask = ref<VersionCheckTaskSnapshot | null>(null)
const aiTaskStarting = ref(false)
const aiTaskCanceling = ref(false)
const aiTaskLocalStartedAt = ref<number>(0)
const aiLiveElapsedMs = ref<number>(0)
const aiDiagnosticsExpanded = ref<string[]>([])
const aiApplying = ref(false)
const aiProfileId = ref<string | null>(null)
const aiProfileName = ref('')
const updateClaudeCli = ref(false)
const updateClaudeDesktop = ref(false)
let pollTimer: number | undefined
let elapsedTimer: number | undefined
let activePollSeq = 0

// —— 查版操作与调用日志抽屉 ——
const showLogsDrawer = ref(false)
const logsLoading = ref(false)
const logsClearing = ref(false)
const versionLogs = ref<VersionCheckLogEntry[]>([])
const logFilterProfileId = ref<string | null>(null)
const logFilterStatus = ref<string>('')
const expandedLogIds = ref<string[]>([])

const logStatusOptions: SelectOption[] = [
  { label: '全部状态', value: '' },
  { label: '成功', value: 'succeeded' },
  { label: '失败', value: 'failed' },
  { label: '已中止', value: 'canceled' }
]
const logProfileOptions = computed<SelectOption[]>(() => [
  { label: '全部模板', value: '' },
  ...profiles.value.map((p) => ({ label: `${p.name} (${p.key})`, value: p.id }))
])
const logsSummary = computed(() => summarizeVersionCheckLogs(versionLogs.value))
const isAiTaskRunning = computed(() => aiTaskStarting.value || aiTask.value?.status === 'running')
const effectiveElapsedMs = computed(() => {
  if (!aiTask.value) return aiLiveElapsedMs.value
  if (aiTask.value.status === 'running') {
    return Math.max(aiTask.value.elapsedMs ?? 0, aiLiveElapsedMs.value)
  }
  return aiTask.value.elapsedMs ?? 0
})
const aiSlowHint = computed(() => buildSlowCheckHint(aiTask.value, effectiveElapsedMs.value))
const aiTaskProgressPercent = computed(() => {
  if (aiTaskStarting.value && !aiTask.value) return 5
  return Math.max(0, Math.min(100, aiTask.value?.percent ?? 0))
})
const aiTaskProgressStatus = computed(() => getProgressStatus(aiTask.value?.status))
const aiTaskStatusMeta = computed(() =>
  getVersionCheckStatusMeta(aiTaskStarting.value && !aiTask.value ? 'running' : aiTask.value?.status)
)

const isClaudeDesktopResult = computed(() => !!aiResult.value?.sources)
const claudeProposedHeaders = computed(() => {
  const result = aiResult.value
  if (!result?.currentHeadersJson) return ''
  return proposeClaudeDesktopHeaders(result.currentHeadersJson,
    updateClaudeCli.value && !result.cliConflict ? result.latestVersion ?? null : null,
    updateClaudeDesktop.value ? result.latestDesktopVersion ?? null : null)
})

// upToDate=true 且无 latestVersion 表示 AI 无法确定该客户端的最新版本（非「已是最新」）。
const aiResultTagType = computed(() =>
  !aiResult.value?.upToDate ? 'warning' : aiResult.value.latestVersion ? 'success' : 'default'
)
const aiResultTagLabel = computed(() => {
  if (!aiResult.value?.upToDate) return '发现新版本'
  return aiResult.value.latestVersion ? '已是最新' : '无法确认最新版本'
})

// 编辑/新建弹窗
const showModal = ref(false)
const isEditing = ref(false)
const currentId = ref<string | null>(null)
const isCurrentBuiltIn = ref(false)
const modalSubmitting = ref(false)

const formModel = ref<HeaderProfilePayload>({
  key: '',
  name: '',
  description: '',
  headersJson: '',
  isEnabled: true,
  sortOrder: 10
})

const workbuddyGuard = computed(() =>
  validateHeaderProfileForWorkBuddy({
    key: formModel.value.key,
    isBuiltIn: isCurrentBuiltIn.value,
    isEnabled: formModel.value.isEnabled,
    headersJson: formModel.value.headersJson
  })
)

// 实时预览
const previewLoading = ref(false)
const previewResult = ref<Record<string, string> | null>(null)

// 占位符列表
const placeholderList = [
  { tag: '${guid}', desc: '生成标准 GUID (带连字符: 8-4-4-4-12)' },
  { tag: '${guid:N}', desc: '生成无连字符 GUID (32位十六进制)' },
  { tag: '${nanoid:12}', desc: '生成指定长度的 NanoId (如 12 位)' },
  { tag: '${timestamp}', desc: '当前秒级时间戳 (Unix Timestamp)' },
  { tag: '${timestamp_ms}', desc: '当前毫秒级时间戳' },
  { tag: '${model}', desc: '当前请求调用的远端模型名称' }
]

// 网关内置全栈 Payload 虚拟化控制头（出站前网关自动剥离，绝不透传给上游）
const virtualizerControlHeaders = [
  {
    label: 'X-AITool-Schema-Mode',
    snippet: '"X-AITool-Schema-Mode": "flatten"',
    desc: '工具 Schema 安全编译模式：flatten（默认展平 oneOf/anyOf/$ref）| off（原样透传）。出站前自动剥离。'
  },
  {
    label: 'X-AITool-Prompt-Mode',
    snippet: '"X-AITool-Prompt-Mode": "auto"',
    desc: '提示词脱壳与官方框装：auto（默认）| official_framing（强制注入官方身份壳）| strip_only | off。出站前自动剥离。'
  },
  {
    label: 'X-AITool-Tool-Mode',
    snippet: '"X-AITool-Tool-Mode": "official_shadow"',
    desc: '工具虚拟化模式：auto | official_shadow（官方替身+MCP借壳）| mcp_namespace | text_bridge（零tools纯正文桥）| standard。出站前自动剥离。'
  }
]

async function loadProfiles() {
  loading.value = true
  try {
    profiles.value = await getHeaderProfiles()
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '加载请求头方案列表失败')
  } finally {
    loading.value = false
  }
}

function openCreateModal() {
  isEditing.value = false
  currentId.value = null
  isCurrentBuiltIn.value = false
  previewResult.value = null
  formModel.value = {
    key: '',
    name: '',
    description: '',
    headersJson: JSON.stringify(
      {
        'User-Agent': 'my-custom-client/1.0.0',
        'x-request-id': '${guid}',
        'x-client-trace': '${nanoid:12}'
      },
      null,
      2
    ),
    isEnabled: true,
    sortOrder: 20
  }
  showModal.value = true
}

function openEditModal(profile: HeaderProfile) {
  isEditing.value = true
  currentId.value = profile.id
  isCurrentBuiltIn.value = profile.isBuiltIn
  previewResult.value = null
  formModel.value = {
    key: profile.key,
    name: profile.name,
    description: profile.description || '',
    headersJson: profile.headersJson || '',
    isEnabled: profile.isEnabled,
    sortOrder: profile.sortOrder
  }
  showModal.value = true
}

function cloneProfile(profile: HeaderProfile) {
  isEditing.value = false
  currentId.value = null
  isCurrentBuiltIn.value = false
  previewResult.value = null
  formModel.value = {
    key: `${profile.key}_copy`,
    name: `${profile.name} (副本)`,
    description: profile.description || '',
    headersJson: profile.headersJson || '',
    isEnabled: true,
    sortOrder: profile.sortOrder + 10
  }
  showModal.value = true
}

async function executeSave(payload: HeaderProfilePayload) {
  modalSubmitting.value = true
  try {
    if (isEditing.value && currentId.value) {
      await updateHeaderProfile(currentId.value, payload)
      message.success('请求头方案已更新')
    } else {
      await createHeaderProfile(payload)
      message.success('请求头方案已创建')
    }
    showModal.value = false
    await loadProfiles()
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '保存失败')
  } finally {
    modalSubmitting.value = false
  }
}

async function handleSave() {
  const key = formModel.value.key?.trim()
  const name = formModel.value.name?.trim()

  if (!key) {
    message.warning('请输入方案 Key')
    return
  }
  if (!name) {
    message.warning('请输入方案名称')
    return
  }

  const rawHeaders = formModel.value.headersJson?.trim()
  if (rawHeaders) {
    const validation = validateAndFormatExtraHeadersJson(rawHeaders)
    if (!validation.valid) {
      if (validation.error === 'JSON 格式无效，请检查括号与引号') {
        message.error('请求头 JSON 格式不合法，请检查括号与引号')
      } else if (validation.error.startsWith('自定义请求头必须是合法的 JSON 对象')) {
        message.error('请求头 JSON 必须为合法的对象格式，例如 {"User-Agent": "..."}')
      } else {
        message.error(validation.error)
      }
      return
    }
  }

  const payload: HeaderProfilePayload = {
    key,
    name,
    description: formModel.value.description?.trim() || null,
    headersJson: rawHeaders || null,
    isEnabled: formModel.value.isEnabled,
    sortOrder: formModel.value.sortOrder
  }

  if (workbuddyGuard.value.hasWarnings) {
    const issues = workbuddyGuard.value.issues
    dialog.warning({
      title: 'WorkBuddy 请求头变更确认',
      content: () =>
        h('div', { class: 'workbuddy-dialog-body' }, [
          h('p', { style: 'margin: 0 0 8px;' }, '检测到以下 WorkBuddy 渠道配置风险，继续保存可能导致工具适配或流式解析异常：'),
          h(
            'ul',
            { style: 'margin: 0; padding-left: 18px; display: flex; flex-direction: column; gap: 4px;' },
            issues.map((issue) => h('li', `${issue.title}：${issue.message}`))
          )
        ]),
      positiveText: '仍然保存',
      negativeText: '返回修改',
      onPositiveClick: async () => {
        try {
          await executeSave(payload)
        } catch (err: any) {
          message.error(err?.response?.data?.message || err?.message || '保存失败')
        }
      }
    })
    return
  }

  await executeSave(payload)
}

async function handleDelete(profile: HeaderProfile) {
  try {
    await deleteHeaderProfile(profile.id)
    message.success('请求头方案已删除')
    await loadProfiles()
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '删除失败')
  }
}

async function handleLivePreview() {
  previewLoading.value = true
  try {
    const res = await previewHeaders({
      emulationPreset: isCurrentBuiltIn.value ? formModel.value.key : undefined,
      headersJson: formModel.value.headersJson,
      modelName: 'gpt-4o'
    })
    previewResult.value = res.previewHeaders
    message.success('实时求值成功')
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '求值失败')
  } finally {
    previewLoading.value = false
  }
}

function copyPlaceholder(tag: string) {
  navigator.clipboard.writeText(tag)
  message.success(`已复制占位符: ${tag}`)
}

function stopAiPolling() {
  activePollSeq++
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
  if (elapsedTimer !== undefined) {
    window.clearInterval(elapsedTimer)
    elapsedTimer = undefined
  }
}

function startElapsedTicker() {
  if (elapsedTimer !== undefined) {
    window.clearInterval(elapsedTimer)
  }
  elapsedTimer = window.setInterval(() => {
    if (aiTaskLocalStartedAt.value > 0) {
      aiLiveElapsedMs.value = Math.max(0, Date.now() - aiTaskLocalStartedAt.value)
    }
  }, 250)
}

function applyTaskSnapshot(snap: VersionCheckTaskSnapshot) {
  aiTask.value = snap
  if (snap.status !== 'running') {
    stopAiPolling()
    aiCheckingId.value = null
    aiLiveElapsedMs.value = snap.elapsedMs
    if (snap.status === 'succeeded' && snap.result && snap.result.success) {
      aiResult.value = snap.result
      aiDiagnosticsExpanded.value = []
    } else {
      aiResult.value = null
      aiDiagnosticsExpanded.value = ['diagnostics']
    }
    void loadVersionCheckLogs(true)
  }
}

function scheduleNextPoll(taskId: string, pollSeq: number) {
  if (pollSeq !== activePollSeq) return
  pollTimer = window.setTimeout(async () => {
    if (pollSeq !== activePollSeq) return
    try {
      const snap = await getAiLatestVersionTask(taskId)
      if (pollSeq !== activePollSeq) return
      applyTaskSnapshot(snap)
      if (snap.status === 'running') {
        scheduleNextPoll(taskId, pollSeq)
      }
    } catch (err: any) {
      if (pollSeq !== activePollSeq) return
      stopAiPolling()
      aiCheckingId.value = null
      const errMsg = err?.response?.data?.message || err?.message || '轮询版本查询进度失败'
      if (aiTask.value) {
        aiTask.value = {
          ...aiTask.value,
          status: 'failed',
          stageLabel: '进度轮询失败',
          stageDetail: errMsg,
          error: errMsg
        }
      }
      aiDiagnosticsExpanded.value = ['diagnostics']
      message.error(errMsg)
    }
  }, 500)
}

async function handleAiCheckVersion(profile: HeaderProfile) {
  // 若该模板任务已在后台运行中，直接重新打开进度窗口继续观测
  if (aiCheckingId.value === profile.id && aiTask.value?.status === 'running') {
    showAiModal.value = true
    return
  }

  stopAiPolling()
  aiCheckingId.value = profile.id
  aiProfileId.value = profile.id
  aiProfileName.value = profile.name
  aiResult.value = null
  aiTask.value = null
  aiTaskStarting.value = true
  aiTaskCanceling.value = false
  aiTaskLocalStartedAt.value = Date.now()
  aiLiveElapsedMs.value = 0
  aiDiagnosticsExpanded.value = ['diagnostics']
  updateClaudeCli.value = false
  updateClaudeDesktop.value = false
  showAiModal.value = true
  startElapsedTicker()

  const seq = activePollSeq
  try {
    const snap = await startAiLatestVersionTask(profile.id)
    if (seq !== activePollSeq) return
    aiTaskStarting.value = false
    applyTaskSnapshot(snap)
    if (snap.status === 'running') {
      scheduleNextPoll(snap.taskId, seq)
    }
  } catch (err: any) {
    if (seq !== activePollSeq) return
    stopAiPolling()
    aiTaskStarting.value = false
    aiCheckingId.value = null
    const errMsg = err?.response?.data?.message || err?.message || '启动 AI 版本查询失败'
    aiTask.value = {
      taskId: '',
      profileId: profile.id,
      profileKey: profile.key,
      profileName: profile.name,
      status: 'failed',
      percent: 100,
      stage: 'done',
      stageLabel: '启动失败',
      stageDetail: errMsg,
      startedAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
      elapsedMs: aiLiveElapsedMs.value,
      feedDurationMs: 0,
      feedCached: false,
      aiDurationMs: 0,
      error: errMsg
    }
    message.error(errMsg)
  }
}

async function handleCancelAiCheck() {
  const taskId = aiTask.value?.taskId
  if (!taskId || aiTaskCanceling.value) return
  aiTaskCanceling.value = true
  try {
    const snap = await cancelAiLatestVersionTask(taskId)
    applyTaskSnapshot(snap)
    message.warning('已中止当前版本查询')
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '中止查询失败')
  } finally {
    aiTaskCanceling.value = false
  }
}

function handleRetryAiCheck() {
  const profile = profiles.value.find((p) => p.id === aiProfileId.value)
  if (profile) {
    void handleAiCheckVersion(profile)
  }
}

async function loadVersionCheckLogs(silent = false) {
  if (!silent) logsLoading.value = true
  try {
    const res = await getAiLatestVersionLogs({
      profileId: logFilterProfileId.value || undefined,
      status: logFilterStatus.value || undefined,
      limit: 60
    })
    versionLogs.value = res?.items ?? []
  } catch (err: any) {
    if (!silent) {
      message.error(err?.response?.data?.message || err?.message || '加载查版调用日志失败')
    }
  } finally {
    if (!silent) logsLoading.value = false
  }
}

async function openLogsDrawer(profileId?: string) {
  logFilterProfileId.value = profileId ?? null
  logFilterStatus.value = ''
  showLogsDrawer.value = true
  await loadVersionCheckLogs()
  if (versionLogs.value.length > 0) {
    expandedLogIds.value = [versionLogs.value[0].id]
  }
}

async function handleClearLogs() {
  logsClearing.value = true
  try {
    await clearAiLatestVersionLogs()
    versionLogs.value = []
    expandedLogIds.value = []
    message.success('查版操作与调用日志已清空')
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '清空日志失败')
  } finally {
    logsClearing.value = false
  }
}

function goToAiAssistantUsageLogs() {
  showLogsDrawer.value = false
  void router.push({ name: 'usage-logs', query: { source: 'ai-assistant' } })
}

function formatDateTimeText(iso?: string | null): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString('zh-CN', { hour12: false })
}

async function handleApplyAiVersion() {
  const result = aiResult.value
  const profile = profiles.value.find((p) => p.id === aiProfileId.value)
  const proposed = isClaudeDesktopResult.value ? claudeProposedHeaders.value : result?.proposedHeadersJson
  if (!result || !proposed || !profile || (isClaudeDesktopResult.value ? !(updateClaudeCli.value || updateClaudeDesktop.value) : !result.changed)) return

  aiApplying.value = true
  try {
    await updateHeaderProfile(profile.id, {
      key: profile.key,
      name: profile.name,
      description: profile.description || null,
      headersJson: proposed,
      isEnabled: profile.isEnabled,
      sortOrder: profile.sortOrder
    })
    message.success(`已更新「${profile.name}」请求头方案`)
    showAiModal.value = false
    await loadProfiles()
  } catch (err: any) {
    message.error(err?.response?.data?.message || err?.message || '应用更新失败')
  } finally {
    aiApplying.value = false
  }
}

function parseHeadersCount(json?: string | null): number {
  if (!json?.trim()) return 0
  try {
    const obj = JSON.parse(json)
    return Object.keys(obj).length
  } catch {
    return 0
  }
}

onMounted(() => {
  void loadProfiles()
  void loadVersionCheckLogs(true)
})

onUnmounted(() => {
  stopAiPolling()
})
</script>

<template>
  <div class="header-profiles-tab">
    <div class="tab-header">
      <div>
        <h3 class="tab-title">请求头模板与客户端仿真库</h3>
        <p class="tab-desc">
          集中管理所有客户端特征预设与自定义请求头。在模型库与站点映射中直接通过下拉框引用，网关在转发时自动注入官方客户端指纹并计算动态占位符。
        </p>
      </div>
      <NSpace>
        <NBadge :value="logsSummary.failed" :max="99" :show="logsSummary.failed > 0" type="error">
          <NButton secondary size="small" @click="openLogsDrawer()">
            📋 查版调用日志{{ logsSummary.total > 0 ? ` (${logsSummary.total})` : '' }}
          </NButton>
        </NBadge>
        <NButton secondary size="small" :loading="loading" @click="loadProfiles">🔄 刷新</NButton>
        <NButton type="primary" size="small" @click="openCreateModal">+ 新增自定义方案</NButton>
      </NSpace>
    </div>

    <div v-if="loading" class="loading-state">
      <span>加载方案中...</span>
    </div>

    <div v-else-if="profiles.length === 0" class="empty-state">
      <NEmpty description="暂无请求头方案" />
    </div>

    <div v-else class="profile-grid">
      <div
        v-for="p in profiles"
        :key="p.id"
        class="profile-card"
        :class="{ 'profile-card-builtin': p.isBuiltIn, 'profile-card-disabled': !p.isEnabled }"
      >
        <div class="card-head">
          <div class="title-wrap">
            <span class="profile-name">{{ p.name }}</span>
            <NTag v-if="p.isBuiltIn" size="tiny" type="primary" :bordered="false">系统内置</NTag>
            <NTag v-else size="tiny" type="info" :bordered="false">自定义</NTag>
            <NTag v-if="!p.isEnabled" size="tiny" type="default" :bordered="false">已禁用</NTag>
          </div>
          <span class="profile-key">Key: <code>{{ p.key }}</code></span>
        </div>

        <div class="card-body">
          <p v-if="p.description && p.description.trim()" class="profile-desc">{{ p.description }}</p>

          <div class="headers-summary">
            <span class="summary-label">包含特征头：</span>
            <span class="summary-count">{{ parseHeadersCount(p.headersJson) }} 个</span>
          </div>

          <pre v-if="p.headersJson" class="headers-code-preview">{{ p.headersJson }}</pre>
        </div>

        <div class="card-foot">
          <div class="foot-left">
            <span class="order-label">排序: {{ p.sortOrder }}</span>
          </div>
          <NSpace size="small">
            <NTooltip>
              <template #trigger>
                <NButton
                  size="tiny"
                  secondary
                  :loading="aiCheckingId === p.id && !showAiModal"
                  :disabled="aiCheckingId !== null && aiCheckingId !== p.id"
                  @click="handleAiCheckVersion(p)"
                >
                  {{ aiCheckingId === p.id ? '查看进度' : 'AI 查最新版' }}
                </NButton>
              </template>
              通过设置页配置的默认 AI 站点/模型查询该客户端的最新版本，实时展示进度、阶段耗时与调用日志
            </NTooltip>
            <NButton size="tiny" secondary @click="cloneProfile(p)">克隆</NButton>
            <NButton size="tiny" type="primary" ghost @click="openEditModal(p)">
              {{ p.isBuiltIn ? '查看 / 自定义' : '编辑' }}
            </NButton>
            <NPopconfirm v-if="!p.isBuiltIn" @positive-click="handleDelete(p)">
              <template #trigger>
                <NButton size="tiny" type="error" ghost>删除</NButton>
              </template>
              确定删除此自定义请求头方案吗？
            </NPopconfirm>
          </NSpace>
        </div>
      </div>
    </div>

    <!-- 方案编辑/创建弹窗 -->
    <NModal
      v-model:show="showModal"
      preset="card"
      :title="isEditing ? (isCurrentBuiltIn ? `查看 / 配置系统预设 [${formModel.name}]` : `编辑方案 [${formModel.name}]`) : '新建自定义请求头方案'"
      style="width: 720px; max-width: 95vw;"
    >
      <NForm label-placement="top" size="small">
        <NGrid :cols="24" :x-gap="12">
          <NGridItem :span="12">
            <NFormItem label="方案标识 Key（全局唯一，供系统引用）" required>
              <NInput
                v-model:value="formModel.key"
                :disabled="isCurrentBuiltIn"
                placeholder="例如：my-cursor-emulation"
              />
            </NFormItem>
          </NGridItem>

          <NGridItem :span="12">
            <NFormItem label="显示名称" required>
              <NInput v-model:value="formModel.name" placeholder="例如：Cursor IDE 客户端模拟" />
            </NFormItem>
          </NGridItem>

          <NGridItem :span="24">
            <NFormItem label="说明与用途">
              <NInput
                v-model:value="formModel.description"
                placeholder="例如：模拟 Cursor 插件请求头，附带动态 Session 与 Request ID"
              />
            </NFormItem>
          </NGridItem>

          <NGridItem :span="12">
            <NFormItem label="排序序号">
              <NInputNumber v-model:value="formModel.sortOrder" :min="0" :max="999" style="width: 100%;" />
            </NFormItem>
          </NGridItem>

          <NGridItem :span="12">
            <NFormItem label="启用状态">
              <NSwitch v-model:value="formModel.isEnabled" />
              <span style="margin-left: 8px; font-size: 12px; color: var(--n-text-color-3);">
                {{ formModel.isEnabled ? '启用' : '禁用' }}
              </span>
            </NFormItem>
          </NGridItem>

          <NGridItem :span="24">
            <NFormItem label="请求头模板（JSON 键值对字典，支持动态占位符）">
              <div class="json-editor-wrap">
                <div class="placeholder-bar">
                  <span class="placeholder-label">可用动态占位符（点击复制）：</span>
                  <div class="placeholder-chips">
                    <NTooltip v-for="item in placeholderList" :key="item.tag">
                      <template #trigger>
                        <button
                          type="button"
                          class="placeholder-chip-btn"
                          @click="copyPlaceholder(item.tag)"
                        >
                          {{ item.tag }}
                        </button>
                      </template>
                      {{ item.desc }}
                    </NTooltip>
                  </div>
                </div>

                <div class="placeholder-bar">
                  <span class="placeholder-label">全栈仿真控制头（点击复制，发往上游前自动剥离）：</span>
                  <div class="placeholder-chips">
                    <NTooltip v-for="item in virtualizerControlHeaders" :key="item.label">
                      <template #trigger>
                        <button
                          type="button"
                          class="placeholder-chip-btn"
                          @click="copyPlaceholder(item.snippet)"
                        >
                          {{ item.label }}
                        </button>
                      </template>
                      {{ item.desc }}
                    </NTooltip>
                  </div>
                </div>

                <NInput
                  v-model:value="formModel.headersJson"
                  type="textarea"
                  :rows="8"
                  placeholder='{\n  "User-Agent": "my-client/1.0.0",\n  "x-request-id": "${guid}"\n}'
                  style="font-family: monospace; font-size: 12px;"
                />

                <div class="preview-action-row">
                  <NButton size="tiny" secondary :loading="previewLoading" @click="handleLivePreview">
                    ⚡ 实时求值与测试
                  </NButton>
                </div>

                <div v-if="previewResult" class="preview-result-panel">
                  <div class="preview-result-title">实时求值结果预览（发往上游时的真实请求头）：</div>
                  <pre class="preview-pre">{{ JSON.stringify(previewResult, null, 2) }}</pre>
                </div>
              </div>
            </NFormItem>
          </NGridItem>
        </NGrid>
      </NForm>

      <NAlert
        v-if="workbuddyGuard.hasWarnings"
        type="warning"
        title="WorkBuddy 渠道防呆警告"
        style="margin-top: 12px;"
      >
        <ul class="workbuddy-guard-list">
          <li v-for="(issue, idx) in workbuddyGuard.issues" :key="`${issue.code}-${idx}`">
            <strong>{{ issue.title }}：</strong>{{ issue.message }}
          </li>
        </ul>
      </NAlert>

      <template #footer>
        <NSpace justify="end">
          <NButton @click="showModal = false">取消</NButton>
          <NButton type="primary" :loading="modalSubmitting" @click="handleSave">保存方案</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- AI 查最新版实时进度与结果弹窗 -->
    <NModal
      v-model:show="showAiModal"
      preset="card"
      :title="`AI 查最新版 [${aiProfileName}]`"
      style="width: 820px; max-width: 96vw;"
    >
      <!-- 顶部实时进度条与阶段概览 -->
      <div v-if="aiTask || aiTaskStarting" class="ai-progress-panel">
        <div class="ai-progress-head">
          <div class="ai-progress-title-row">
            <NTag size="small" :type="aiTaskStatusMeta.type" :bordered="false">
              {{ aiTaskStatusMeta.label }}
            </NTag>
            <span class="ai-progress-stage">
              {{ aiTask?.stageLabel || '正在创建查询任务...' }}
            </span>
          </div>
          <div class="ai-progress-metrics">
            <span class="metric-chip">总耗时：<strong>{{ formatDurationMs(effectiveElapsedMs) }}</strong></span>
            <span v-if="(aiTask?.feedDurationMs ?? 0) > 0 || aiTask?.feedCached" class="metric-chip">
              官方源：<strong>{{ aiTask?.feedCached ? '缓存 0ms' : formatDurationMs(aiTask?.feedDurationMs) }}</strong>
            </span>
            <span v-if="(aiTask?.aiDurationMs ?? 0) > 0" class="metric-chip">
              AI 助手：<strong>{{ formatDurationMs(aiTask?.aiDurationMs) }}</strong>
            </span>
          </div>
        </div>

        <NProgress
          type="line"
          :percentage="aiTaskProgressPercent"
          :status="aiTaskProgressStatus"
          :processing="isAiTaskRunning"
          indicator-placement="inside"
        />

        <p v-if="aiTask?.stageDetail" class="ai-stage-detail">{{ aiTask.stageDetail }}</p>

        <NAlert v-if="aiSlowHint" type="info" style="margin-top: 8px;">
          {{ aiSlowHint }}
        </NAlert>

        <NAlert
          v-if="aiTask && (aiTask.status === 'failed' || aiTask.status === 'canceled')"
          :type="aiTask.status === 'canceled' ? 'warning' : 'error'"
          :title="aiTask.status === 'canceled' ? '查询已中止' : '查询失败'"
          style="margin-top: 8px;"
        >
          {{ aiTask.error || aiTask.stageDetail || '版本查询未完成，请展开下方步骤与调用明细排查原因。' }}
        </NAlert>
      </div>

      <!-- 成功后的版本结果与差异对比 -->
      <div v-if="aiResult && isClaudeDesktopResult" class="ai-result-section">
        <p>查询时间：{{ aiResult.checkedAt ? new Date(aiResult.checkedAt).toLocaleString() : '未知' }}</p>
        <p v-for="source in aiResult.sources" :key="source.key">
          {{ source.label }}：<code>{{ source.version || source.error || '无法确认' }}</code>
          <span v-if="source.durationMs !== undefined" class="inline-dur">（{{ formatDurationMs(source.durationMs) }}）</span>
        </p>
        <NAlert v-if="aiResult.cliConflict" type="warning">官方更新日志与 npm 版本不一致，暂不提供 CLI 更新。</NAlert>
        <NAlert type="warning" style="margin-top: 8px;">Desktop 来源为第三方，Windows 版本未核实。SDK、Node、Stainless 和 beta 不会自动改变，更新版本号不代表整套请求头经过真实验证。</NAlert>
        <p v-if="aiResult.summary" style="margin-top: 8px;">AI 说明：{{ aiResult.summary }}</p>
        <p><NSwitch v-model:value="updateClaudeCli" :disabled="!isNewerVersion(aiResult.latestVersion, aiResult.currentVersion) || aiResult.cliConflict" /> 更新 Claude Code：{{ aiResult.currentVersion }} → {{ aiResult.latestVersion || '无法确认' }}</p>
        <p><NSwitch v-model:value="updateClaudeDesktop" :disabled="!isNewerVersion(aiResult.latestDesktopVersion, aiResult.currentDesktopVersion)" /> 更新 Desktop：{{ aiResult.currentDesktopVersion || '未配置' }} → {{ aiResult.latestDesktopVersion || '无法确认' }}</p>
        <JsonDiffView v-if="updateClaudeCli || updateClaudeDesktop" :before="aiResult.currentHeadersJson || ''" :after="claudeProposedHeaders" />
      </div>
      <div v-else-if="aiResult" class="ai-result-section">
        <div class="ai-version-summary">
          <!-- AI 表示不确定时 latestVersion 为空且 upToDate=true，须与「真是最新」区分展示 -->
          <NTag :type="aiResultTagType" :bordered="false">
            {{ aiResultTagLabel }}
          </NTag>
          <span class="ai-version-text">
            当前版本：<code>{{ aiResult.currentVersion }}</code>
            <template v-if="aiResult.latestVersion">
              &nbsp;→&nbsp;最新版本：<code class="ai-version-latest">{{ aiResult.latestVersion }}</code>
            </template>
          </span>
        </div>
        <p v-if="aiResult.note" class="ai-version-note">{{ aiResult.note }}</p>
        <p v-if="aiResult.sourceNote" class="ai-version-note">{{ aiResult.sourceNote }}</p>

        <div v-if="aiResult.changed && aiResult.proposedHeadersJson" class="ai-diff-wrap">
          <div class="ai-diff-title">更新后的请求头对比（仅替换 User-Agent 版本段，确认后才会写入）：</div>
          <JsonDiffView :before="aiResult.currentHeadersJson || ''" :after="aiResult.proposedHeadersJson" />
        </div>
      </div>

      <!-- 实时步骤轨迹、官方源抓取明细与 AI 助手调用明细 -->
      <NCollapse v-if="aiTask" v-model:expanded-names="aiDiagnosticsExpanded" class="ai-diag-collapse">
        <NCollapseItem name="diagnostics" title="实时执行步骤与调用排查明细">
          <div class="diag-blocks">
            <div v-if="aiTask.steps && aiTask.steps.length > 0" class="diag-block">
              <div class="diag-block-title">执行步骤时间线</div>
              <div class="step-list">
                <div v-for="(step, idx) in aiTask.steps" :key="`${step.stage}-${idx}`" class="step-row">
                  <div class="step-row-head">
                    <div class="step-row-left">
                      <NTag size="tiny" :type="getVersionCheckStatusMeta(step.status).type" :bordered="false">
                        {{ getVersionCheckStatusMeta(step.status).label }}
                      </NTag>
                      <span class="step-label">{{ step.label }}</span>
                    </div>
                    <span class="step-dur">{{ formatDurationMs(step.durationMs) }}</span>
                  </div>
                  <div v-if="step.detail" class="step-detail">{{ step.detail }}</div>
                </div>
              </div>
            </div>

            <div v-if="aiTask.feedSources && aiTask.feedSources.length > 0" class="diag-block">
              <div class="diag-block-title">官方发布源探测明细</div>
              <div class="probe-list">
                <div v-for="(src, idx) in aiTask.feedSources" :key="`${src.key}-${idx}`" class="probe-row">
                  <div class="probe-row-head">
                    <div class="probe-row-left">
                      <NTag size="tiny" :type="getVersionCheckStatusMeta(src.status).type" :bordered="false">
                        {{ getVersionCheckStatusMeta(src.status).label }}
                      </NTag>
                      <span class="probe-label">{{ src.label }}</span>
                      <span v-if="src.httpStatus" class="probe-meta">HTTP {{ src.httpStatus }}</span>
                    </div>
                    <span class="step-dur">{{ formatDurationMs(src.durationMs) }}</span>
                  </div>
                  <div class="probe-url">{{ src.url }}</div>
                  <div v-if="src.parsedInfo" class="probe-info">解析摘录：{{ src.parsedInfo }}</div>
                  <div v-if="src.error" class="probe-error">原因：{{ src.error }}</div>
                </div>
              </div>
            </div>

            <div v-if="aiTask.aiAttempts && aiTask.aiAttempts.length > 0" class="diag-block">
              <div class="diag-block-title">AI 助手上游调用明细（同步写入「使用日志 → AI 助手」）</div>
              <div class="probe-list">
                <div v-for="att in aiTask.aiAttempts" :key="att.attemptIndex" class="probe-row">
                  <div class="probe-row-head">
                    <div class="probe-row-left">
                      <NTag size="tiny" :type="getVersionCheckStatusMeta(att.status).type" :bordered="false">
                        {{ getVersionCheckStatusMeta(att.status).label }}
                      </NTag>
                      <span class="probe-label">
                        #{{ att.attemptIndex }} {{ att.siteName || '默认站点' }} / {{ att.modelName || '默认模型' }}
                      </span>
                      <span v-if="att.candidateTotal > 1" class="probe-meta">
                        候选 {{ att.candidateIndex }}/{{ att.candidateTotal }}
                      </span>
                      <span v-if="att.protocolType" class="probe-meta">{{ att.protocolType }}</span>
                      <span class="probe-meta">思考：{{ att.reasoningEffort || '默认' }}</span>
                      <span v-if="att.httpStatus" class="probe-meta">HTTP {{ att.httpStatus }}</span>
                    </div>
                    <span class="step-dur">{{ formatDurationMs(att.durationMs) }}</span>
                  </div>
                  <div v-if="(att.inputTokens ?? 0) > 0 || (att.outputTokens ?? 0) > 0 || (att.firstTokenMs ?? 0) > 0" class="probe-info">
                    <span v-if="(att.firstTokenMs ?? 0) > 0">首字：{{ formatDurationMs(att.firstTokenMs) }}　</span>
                    Token：输入 {{ att.inputTokens ?? 0 }} / 缓存 {{ att.cachedTokens ?? 0 }} / 输出 {{ att.outputTokens ?? 0 }}
                  </div>
                  <div v-if="att.responsePreview" class="probe-info">返回摘录：<code>{{ att.responsePreview }}</code></div>
                  <div v-if="att.error" class="probe-error">错误：{{ att.error }}</div>
                </div>
              </div>
            </div>
          </div>
        </NCollapseItem>
      </NCollapse>

      <template #footer>
        <div class="ai-modal-footer">
          <NSpace size="small">
            <NButton size="small" quaternary @click="openLogsDrawer(aiProfileId || undefined)">
              查看查版调用日志
            </NButton>
            <NButton size="small" quaternary @click="goToAiAssistantUsageLogs">
              查看使用日志 (AI 助手)
            </NButton>
          </NSpace>
          <NSpace justify="end">
            <NButton
              v-if="isAiTaskRunning"
              type="error"
              secondary
              :loading="aiTaskCanceling"
              :disabled="!aiTask?.taskId"
              @click="handleCancelAiCheck"
            >
              中止查询
            </NButton>
            <NButton
              v-else-if="aiTask && (aiTask.status === 'failed' || aiTask.status === 'canceled')"
              secondary
              @click="handleRetryAiCheck"
            >
              重新查询
            </NButton>
            <NButton @click="showAiModal = false">{{ isAiTaskRunning ? '后台运行' : '关闭' }}</NButton>
            <NButton
              v-if="isClaudeDesktopResult ? (updateClaudeCli || updateClaudeDesktop) : aiResult?.changed"
              type="primary"
              :loading="aiApplying"
              @click="handleApplyAiVersion"
            >
              应用所选更新
            </NButton>
          </NSpace>
        </div>
      </template>
    </NModal>

    <!-- 查版操作与调用日志抽屉 -->
    <NDrawer v-model:show="showLogsDrawer" :width="780" style="max-width: 96vw;" placement="right">
      <NDrawerContent title="AI 查版操作与调用日志" closable>
        <div class="logs-drawer-body">
          <div class="logs-summary-bar">
            <span class="summary-pill">共 <strong>{{ logsSummary.total }}</strong> 条</span>
            <span class="summary-pill summary-pill-ok">成功 <strong>{{ logsSummary.succeeded }}</strong></span>
            <span class="summary-pill summary-pill-err">失败 <strong>{{ logsSummary.failed }}</strong></span>
            <span v-if="logsSummary.canceled > 0" class="summary-pill summary-pill-warn">中止 <strong>{{ logsSummary.canceled }}</strong></span>
            <span v-if="logsSummary.total > 0" class="summary-pill">平均耗时 <strong>{{ formatDurationMs(logsSummary.avgDurationMs) }}</strong></span>
          </div>

          <div class="logs-toolbar">
            <NSelect
              v-model:value="logFilterProfileId"
              size="small"
              clearable
              placeholder="按模板筛选"
              :options="logProfileOptions"
              style="width: 210px;"
              @update:value="loadVersionCheckLogs()"
            />
            <NSelect
              v-model:value="logFilterStatus"
              size="small"
              :options="logStatusOptions"
              style="width: 120px;"
              @update:value="loadVersionCheckLogs()"
            />
            <NButton size="small" secondary :loading="logsLoading" @click="loadVersionCheckLogs()">刷新</NButton>
            <NButton size="small" secondary type="primary" ghost @click="goToAiAssistantUsageLogs">
              使用日志 (AI 助手)
            </NButton>
            <NPopconfirm @positive-click="handleClearLogs">
              <template #trigger>
                <NButton size="small" quaternary type="error" :loading="logsClearing" :disabled="versionLogs.length === 0">
                  清空日志
                </NButton>
              </template>
              确定清空所有查版操作与调用日志吗？
            </NPopconfirm>
          </div>

          <div v-if="logsLoading" class="loading-state">
            <span>加载调用日志中...</span>
          </div>
          <div v-else-if="versionLogs.length === 0" class="empty-state">
            <NEmpty description="暂无查版操作与调用日志，执行一次「AI 查最新版」后将自动记录每步耗时与明细" />
          </div>
          <NCollapse v-else v-model:expanded-names="expandedLogIds" class="logs-collapse">
            <NCollapseItem v-for="entry in versionLogs" :key="entry.id" :name="entry.id">
              <template #header>
                <div class="log-item-header">
                  <div class="log-item-main">
                    <NTag size="tiny" :type="getVersionCheckStatusMeta(entry.status).type" :bordered="false">
                      {{ getVersionCheckStatusMeta(entry.status).label }}
                    </NTag>
                    <NTag size="tiny" type="default" :bordered="false">
                      {{ getVersionCheckTriggerLabel(entry.trigger) }}
                    </NTag>
                    <span class="log-profile-name">{{ entry.profileName }}</span>
                    <code v-if="entry.currentVersion" class="log-ver">
                      {{ entry.currentVersion }}<template v-if="entry.latestVersion"> → {{ entry.latestVersion }}</template>
                    </code>
                    <NTag v-if="entry.changed" size="tiny" type="warning" :bordered="false">有新版</NTag>
                  </div>
                  <div class="log-item-meta">
                    <span>总 {{ formatDurationMs(entry.durationMs) }}</span>
                    <span v-if="entry.feedDurationMs > 0 || entry.feedCached">
                      源 {{ entry.feedCached ? '缓存' : formatDurationMs(entry.feedDurationMs) }}
                    </span>
                    <span v-if="entry.aiDurationMs > 0">AI {{ formatDurationMs(entry.aiDurationMs) }}</span>
                    <span class="log-time">{{ formatDateTimeText(entry.startedAt) }}</span>
                  </div>
                </div>
              </template>

              <div class="diag-blocks">
                <p v-if="entry.summary" class="log-summary-text">{{ entry.summary }}</p>
                <p v-if="entry.error && entry.error !== entry.summary" class="probe-error">错误：{{ entry.error }}</p>

                <div v-if="entry.steps && entry.steps.length > 0" class="diag-block">
                  <div class="diag-block-title">步骤轨迹</div>
                  <div class="step-list">
                    <div v-for="(step, idx) in entry.steps" :key="`${entry.id}-s-${idx}`" class="step-row">
                      <div class="step-row-head">
                        <div class="step-row-left">
                          <NTag size="tiny" :type="getVersionCheckStatusMeta(step.status).type" :bordered="false">
                            {{ getVersionCheckStatusMeta(step.status).label }}
                          </NTag>
                          <span class="step-label">{{ step.label }}</span>
                        </div>
                        <span class="step-dur">{{ formatDurationMs(step.durationMs) }}</span>
                      </div>
                      <div v-if="step.detail" class="step-detail">{{ step.detail }}</div>
                    </div>
                  </div>
                </div>

                <div v-if="entry.feedSources && entry.feedSources.length > 0" class="diag-block">
                  <div class="diag-block-title">官方发布源探测</div>
                  <div class="probe-list">
                    <div v-for="(src, idx) in entry.feedSources" :key="`${entry.id}-f-${idx}`" class="probe-row">
                      <div class="probe-row-head">
                        <div class="probe-row-left">
                          <NTag size="tiny" :type="getVersionCheckStatusMeta(src.status).type" :bordered="false">
                            {{ getVersionCheckStatusMeta(src.status).label }}
                          </NTag>
                          <span class="probe-label">{{ src.label }}</span>
                          <span v-if="src.httpStatus" class="probe-meta">HTTP {{ src.httpStatus }}</span>
                        </div>
                        <span class="step-dur">{{ formatDurationMs(src.durationMs) }}</span>
                      </div>
                      <div class="probe-url">{{ src.url }}</div>
                      <div v-if="src.parsedInfo" class="probe-info">解析摘录：{{ src.parsedInfo }}</div>
                      <div v-if="src.error" class="probe-error">原因：{{ src.error }}</div>
                    </div>
                  </div>
                </div>

                <div v-if="entry.aiAttempts && entry.aiAttempts.length > 0" class="diag-block">
                  <div class="diag-block-title">AI 助手调用明细</div>
                  <div class="probe-list">
                    <div v-for="att in entry.aiAttempts" :key="`${entry.id}-a-${att.attemptIndex}`" class="probe-row">
                      <div class="probe-row-head">
                        <div class="probe-row-left">
                          <NTag size="tiny" :type="getVersionCheckStatusMeta(att.status).type" :bordered="false">
                            {{ getVersionCheckStatusMeta(att.status).label }}
                          </NTag>
                          <span class="probe-label">
                            #{{ att.attemptIndex }} {{ att.siteName || '默认站点' }} / {{ att.modelName || '默认模型' }}
                          </span>
                          <span v-if="att.candidateTotal > 1" class="probe-meta">
                            候选 {{ att.candidateIndex }}/{{ att.candidateTotal }}
                          </span>
                          <span v-if="att.protocolType" class="probe-meta">{{ att.protocolType }}</span>
                          <span class="probe-meta">思考：{{ att.reasoningEffort || '默认' }}</span>
                          <span v-if="att.httpStatus" class="probe-meta">HTTP {{ att.httpStatus }}</span>
                        </div>
                        <span class="step-dur">{{ formatDurationMs(att.durationMs) }}</span>
                      </div>
                      <div v-if="(att.inputTokens ?? 0) > 0 || (att.outputTokens ?? 0) > 0 || (att.firstTokenMs ?? 0) > 0" class="probe-info">
                        <span v-if="(att.firstTokenMs ?? 0) > 0">首字：{{ formatDurationMs(att.firstTokenMs) }}　</span>
                        Token：输入 {{ att.inputTokens ?? 0 }} / 缓存 {{ att.cachedTokens ?? 0 }} / 输出 {{ att.outputTokens ?? 0 }}
                      </div>
                      <div v-if="att.responsePreview" class="probe-info">返回摘录：<code>{{ att.responsePreview }}</code></div>
                      <div v-if="att.error" class="probe-error">错误：{{ att.error }}</div>
                    </div>
                  </div>
                </div>
              </div>
            </NCollapseItem>
          </NCollapse>
        </div>
      </NDrawerContent>
    </NDrawer>
  </div>
</template>

<style scoped>
.header-profiles-tab {
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-width: 0;
}

.tab-header {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  flex-wrap: wrap;
  gap: 12px;
  background: var(--n-card-color);
  padding: 14px 16px;
  border-radius: 8px;
  border: 1px solid var(--n-border-color);
}

.tab-title {
  margin: 0 0 4px 0;
  font-size: 15px;
  font-weight: 600;
  color: var(--n-text-color);
}

.tab-desc {
  margin: 0;
  font-size: 13px;
  color: var(--n-text-color-3);
  line-height: 1.5;
}

.profile-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 14px;
}

.profile-card {
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  background: var(--n-card-color);
  border: 1px solid var(--n-border-color);
  border-radius: 8px;
  padding: 14px;
  transition: all 0.2s ease;
}

.profile-card:hover {
  border-color: var(--n-primary-color);
  box-shadow: 0 2px 8px rgba(0, 0, 0, 0.05);
}

.profile-card-builtin {
  border-left: 3px solid var(--n-primary-color);
}

.profile-card-disabled {
  opacity: 0.65;
}

.card-head {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  gap: 8px;
  margin-bottom: 8px;
}

.title-wrap {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.profile-name {
  font-weight: 600;
  font-size: 14px;
  color: var(--n-text-color);
}

.profile-key {
  font-size: 12px;
  color: var(--n-text-color-3);
}

.profile-key code {
  background: var(--n-color-embedded);
  padding: 1px 4px;
  border-radius: 3px;
  font-family: monospace;
}

.card-body {
  flex: 1;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.profile-desc {
  margin: 0;
  font-size: 12px;
  color: var(--n-text-color-2);
  line-height: 1.5;
}

.headers-summary {
  display: flex;
  align-items: center;
  font-size: 12px;
  color: var(--n-text-color-3);
}

.summary-count {
  font-weight: 600;
  color: var(--n-primary-color);
}

.headers-code-preview {
  margin: 0;
  padding: 8px;
  background: var(--n-color-embedded);
  border-radius: 4px;
  font-family: monospace;
  font-size: 11px;
  color: var(--n-text-color-2);
  max-height: 120px;
  overflow-y: auto;
  white-space: pre-wrap;
  word-break: break-all;
}

.card-foot {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-top: 12px;
  padding-top: 8px;
  border-top: 1px solid var(--n-border-color);
}

.foot-left {
  font-size: 12px;
  color: var(--n-text-color-3);
}

.json-editor-wrap {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.placeholder-bar {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  padding: 4px 6px;
  background: var(--n-color-embedded);
  border-radius: 4px;
  font-size: 11px;
}

.placeholder-label {
  color: var(--n-text-color-3);
}

.placeholder-chips {
  display: flex;
  align-items: center;
  gap: 4px;
  flex-wrap: wrap;
}

.placeholder-chip-btn {
  background: var(--n-card-color);
  border: 1px solid var(--n-border-color);
  border-radius: 3px;
  padding: 1px 5px;
  font-family: monospace;
  font-size: 11px;
  color: var(--n-primary-color);
  cursor: pointer;
  transition: all 0.15s;
}

.placeholder-chip-btn:hover {
  background: var(--n-primary-color);
  color: #fff;
}

.preview-action-row {
  display: flex;
  justify-content: flex-end;
}

.preview-result-panel {
  background: var(--n-color-embedded);
  border-radius: 6px;
  padding: 8px 10px;
  font-size: 11px;
}

.preview-result-title {
  font-weight: 600;
  color: var(--n-text-color-2);
  margin-bottom: 4px;
}

.preview-pre {
  margin: 0;
  font-family: monospace;
  color: var(--n-primary-color);
  white-space: pre-wrap;
  word-break: break-all;
}

.loading-state,
.empty-state {
  display: flex;
  justify-content: center;
  align-items: center;
  padding: 48px 0;
}

.ai-version-summary {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}

.ai-version-text {
  font-size: 13px;
  color: var(--n-text-color-2);
}

.ai-version-text code {
  background: var(--n-color-embedded);
  padding: 1px 5px;
  border-radius: 3px;
  font-family: monospace;
}

.ai-version-latest {
  color: var(--n-primary-color);
  font-weight: 600;
}

.ai-version-note {
  margin: 8px 0 0;
  font-size: 12px;
  color: var(--n-text-color-3);
}

.ai-diff-wrap {
  margin-top: 12px;
}

.ai-diff-title {
  font-size: 12px;
  color: var(--n-text-color-3);
  margin-bottom: 6px;
}

.workbuddy-guard-list {
  margin: 0;
  padding-left: 18px;
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 12px;
  line-height: 1.5;
}

.ai-progress-panel {
  background: var(--n-color-embedded);
  border: 1px solid var(--n-border-color);
  border-radius: 8px;
  padding: 12px 14px;
  margin-bottom: 14px;
}

.ai-progress-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 8px;
}

.ai-progress-title-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.ai-progress-stage {
  font-size: 13px;
  font-weight: 600;
  color: var(--n-text-color);
}

.ai-progress-metrics {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  font-size: 12px;
  color: var(--n-text-color-2);
}

.metric-chip {
  background: var(--n-card-color);
  border: 1px solid var(--n-border-color);
  border-radius: 4px;
  padding: 2px 7px;
}

.ai-stage-detail {
  margin: 8px 0 0;
  font-size: 12px;
  color: var(--n-text-color-2);
  line-height: 1.5;
  word-break: break-word;
}

.ai-result-section {
  margin-bottom: 12px;
}

.inline-dur {
  font-size: 12px;
  color: var(--n-text-color-3);
}

.ai-diag-collapse {
  margin-top: 12px;
}

.diag-blocks {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.diag-block {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.diag-block-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--n-text-color-2);
}

.step-list,
.probe-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.step-row,
.probe-row {
  background: var(--n-color-embedded);
  border: 1px solid var(--n-border-color);
  border-radius: 6px;
  padding: 8px 10px;
  font-size: 12px;
}

.step-row-head,
.probe-row-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.step-row-left,
.probe-row-left {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.step-label,
.probe-label {
  font-weight: 600;
  color: var(--n-text-color);
}

.step-dur {
  font-family: monospace;
  font-size: 11px;
  color: var(--n-text-color-3);
}

.step-detail,
.probe-info {
  margin-top: 4px;
  color: var(--n-text-color-2);
  line-height: 1.45;
  word-break: break-word;
}

.probe-meta {
  font-size: 11px;
  color: var(--n-text-color-3);
  background: var(--n-card-color);
  border: 1px solid var(--n-border-color);
  border-radius: 3px;
  padding: 0 5px;
}

.probe-url {
  margin-top: 4px;
  font-family: monospace;
  font-size: 11px;
  color: var(--n-text-color-3);
  word-break: break-all;
}

.probe-error {
  margin-top: 4px;
  color: var(--n-error-color, #d03050);
  line-height: 1.45;
  word-break: break-word;
}

.ai-modal-footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}

.logs-drawer-body {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.logs-summary-bar {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.summary-pill {
  font-size: 12px;
  padding: 3px 9px;
  border-radius: 999px;
  background: var(--n-color-embedded);
  border: 1px solid var(--n-border-color);
  color: var(--n-text-color-2);
}

.summary-pill-ok {
  color: var(--n-success-color, #18a058);
}

.summary-pill-err {
  color: var(--n-error-color, #d03050);
}

.summary-pill-warn {
  color: var(--n-warning-color, #f0a020);
}

.logs-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.log-item-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  width: 100%;
  padding-right: 6px;
}

.log-item-main {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}

.log-profile-name {
  font-weight: 600;
  font-size: 13px;
  color: var(--n-text-color);
}

.log-ver {
  font-family: monospace;
  font-size: 11px;
  background: var(--n-color-embedded);
  padding: 1px 5px;
  border-radius: 3px;
}

.log-item-meta {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 11px;
  color: var(--n-text-color-3);
  font-family: monospace;
}

.log-summary-text {
  margin: 0;
  font-size: 12px;
  color: var(--n-text-color-2);
  line-height: 1.5;
}
</style>
