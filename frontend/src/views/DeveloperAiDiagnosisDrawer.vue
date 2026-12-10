<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  NAlert,
  NButton,
  NCollapse,
  NCollapseItem,
  NDrawer,
  NDrawerContent,
  NSelect,
  NSpace,
  NSwitch,
  NTag,
  useMessage,
  type SelectOption
} from 'naive-ui'
import { getChatTargets, type ChatModelTarget } from '@/api/chat'
import {
  applyAiConfigProposals,
  listAiConfigSnapshots,
  revertAiConfigSnapshot,
  runAiDiagnose,
  type ConfigPatchSnapshot,
  type DeveloperAiDiagnosePayload,
  type DeveloperAiDiagnoseResult
} from '@/api/developer'
import ConfigProposalComparePanel from '@/components/ConfigProposalComparePanel.vue'
import { buildApplyPayload } from './aiConfigProposalState'
import { setProtocolDiagnosticsPrefill } from './developerInvocationsState'

const props = defineProps<{
  show: boolean
  context: DeveloperAiDiagnosePayload | null
}>()

const emit = defineEmits<{
  (e: 'update:show', value: boolean): void
  (e: 'openDiagnostics'): void
  (e: 'configUpdated'): void
}>()

const message = useMessage()
const targets = ref<ChatModelTarget[]>([])
const selectedMappingId = ref<string | null>(null)
const selectedModelId = ref<string | null>(null)
const enableReasoning = ref(false)
const diagnosing = ref(false)
const result = ref<DeveloperAiDiagnoseResult | null>(null)

const snapshots = ref<ConfigPatchSnapshot[]>([])
const applyingProposals = ref(false)
const revertingId = ref<string | null>(null)

const isBatchMode = computed(() => props.context?.mode === 'batch')

const drawerTitle = computed(() =>
  isBatchMode.value
    ? '🩺 AI 抓包综合体检与配置优化'
    : '🤖 AI 智能诊断与配置优化'
)

const statusCodeTagType = computed<'success' | 'warning' | 'error'>(() => {
  const code = props.context?.statusCode ?? 0
  if (code >= 200 && code < 300) return 'success'
  if (code >= 300 && code < 400) return 'warning'
  return 'error'
})

function formatTargetLabel(target: ChatModelTarget): string {
  const siteName = target.siteName?.trim() || '未命名站点'
  const remoteModelName = target.siteModelName?.trim()
  const displayName = target.modelDisplayName?.trim()
  const modelLabel = displayName || remoteModelName || '未知模型'
  return `${siteName} / ${modelLabel}`
}

const targetOptions = computed<SelectOption[]>(() => {
  const uniqueTargets = new Map<string, ChatModelTarget>()
  for (const target of targets.value) {
    if (!uniqueTargets.has(target.mappingId)) uniqueTargets.set(target.mappingId, target)
  }
  return [...uniqueTargets.values()].map((target) => ({
    label: formatTargetLabel(target),
    value: target.mappingId
  }))
})

async function loadTargets(): Promise<void> {
  try {
    targets.value = await getChatTargets()
  } catch {
    // 静默降级：缺省使用设置页默认 AI 助手模型
  }
}

async function loadSnapshots(): Promise<void> {
  try {
    const list = await listAiConfigSnapshots()
    snapshots.value = Array.isArray(list) ? list : []
  } catch {
    // 静默忽略
  }
}

watch(selectedMappingId, (mappingId) => {
  const target = targets.value.find((item) => item.mappingId === mappingId)
  selectedModelId.value = target?.modelId ?? null
})

watch(() => props.show, async (val) => {
  if (val) {
    result.value = null
    await Promise.all([loadTargets(), loadSnapshots()])
  }
})

async function handleStartDiagnose(): Promise<void> {
  if (!props.context) return

  diagnosing.value = true
  result.value = null

  try {
    const res = await runAiDiagnose({
      ...props.context,
      modelId: selectedModelId.value || undefined,
      mappingId: selectedMappingId.value || undefined,
      enableReasoning: enableReasoning.value
    })
    result.value = res
    if (!res.success) {
      message.error(res.error || 'AI 诊断失败')
    } else {
      const proposalCount = res.configProposals?.length ?? 0
      message.success(
        proposalCount > 0
          ? `AI 诊断完成，已生成 ${proposalCount} 项配置替换对比方案`
          : 'AI 诊断完成'
      )
    }
  } catch (err) {
    message.error(err instanceof Error ? err.message : '诊断请求失败')
  } finally {
    diagnosing.value = false
  }
}

async function handleApplyProposals(selectedIds: string[]): Promise<void> {
  const proposals = result.value?.configProposals ?? []
  if (proposals.length === 0 || selectedIds.length === 0) return

  applyingProposals.value = true
  try {
    const sourceSummary = isBatchMode.value
      ? `抓包综合体检优化（${result.value?.analyzedCount ?? 1} 条样本）`
      : `单条抓包诊断优化（${props.context?.requestModel || props.context?.targetSiteName || '系统配置'}）`
    const payload = buildApplyPayload(proposals, selectedIds, sourceSummary)
    const res = await applyAiConfigProposals(payload)
    if (res.appliedCount > 0) {
      message.success(`已一键替换 ${res.appliedCount} 项配置并立即热生效！已自动保存回退快照。`)
      await loadSnapshots()
      emit('configUpdated')
    } else {
      message.info('所选配置与当前生效值一致，无需重复写入')
    }
  } catch (err) {
    message.error(err instanceof Error ? err.message : '一键替换配置失败')
  } finally {
    applyingProposals.value = false
  }
}

async function handleRevertSnapshot(snapshotId: string): Promise<void> {
  revertingId.value = snapshotId
  try {
    await revertAiConfigSnapshot(snapshotId)
    message.success('已成功一键回退到替换前配置并立即热生效！')
    await loadSnapshots()
    emit('configUpdated')
  } catch (err) {
    message.error(err instanceof Error ? err.message : '回退快照失败')
  } finally {
    revertingId.value = null
  }
}

function handleGoToDiagnostics(): void {
  if (!props.context) return
  setProtocolDiagnosticsPrefill({
    direction: 'request',
    sourceProtocol: props.context.clientProtocol || 'OpenAI',
    targetProtocol: props.context.upstreamProtocolType || 'OpenAI',
    streaming: false,
    modelName: props.context.requestModel || '',
    payload: props.context.originalRequestBody || '',
    targetSiteName: props.context.targetSiteName,
    attemptedModel: props.context.attemptedModel,
    statusCode: props.context.statusCode,
    errorMessage: props.context.errorMessage,
    trialRules: result.value?.rules ?? []
  })
  emit('update:show', false)
  emit('openDiagnostics')
}
</script>

<template>
  <NDrawer
    :show="show"
    :width="880"
    style="max-width: 96vw;"
    placement="right"
    @update:show="(v) => emit('update:show', v)"
  >
    <NDrawerContent :title="drawerTitle" closable>
      <div class="ai-diagnose-container">
        <!-- 顶部选择诊断模型区；不选则使用设置页默认 AI 助手模型 -->
        <div class="ai-model-selector-bar">
          <div class="selector-row">
            <div class="selector-item flex-1">
              <span class="selector-label">诊断 AI 模型</span>
              <NSelect
                v-model:value="selectedMappingId"
                :options="targetOptions"
                filterable
                clearable
                placeholder="默认：设置页 AI 助手模型（可选覆盖）"
                size="small"
              />
            </div>

            <div class="reasoning-toggle">
              <span class="selector-label">深度思考</span>
              <NSwitch v-model:value="enableReasoning" size="small" />
            </div>

            <div class="selector-btn-wrap">
              <NButton
                type="primary"
                size="small"
                :loading="diagnosing"
                @click="handleStartDiagnose"
              >
                {{ diagnosing ? 'AI 诊断分析中...' : (isBatchMode ? '开始配置体检' : '开始诊断分析') }}
              </NButton>
            </div>
          </div>
        </div>

        <!-- 分析现场摘要 -->
        <div
          v-if="context"
          class="context-snapshot-card"
          :class="isBatchMode ? 'context-snapshot-batch' : (statusCodeTagType === 'success' ? 'context-snapshot-ok' : '')"
        >
          <template v-if="isBatchMode">
            <div class="snapshot-header">
              <span class="snapshot-title-info">🩺 综合体检范围（含当前全局/站点/模型/映射/兼容规则脱敏快照）</span>
              <NTag size="small" type="info" round>
                {{
                  (context.dumpFileNames?.length || 0) > 0
                    ? `已选 ${context.dumpFileNames?.length} 条抓包`
                    : ((context.traceSummaries?.length || 0) > 0
                      ? `近期 ${context.traceSummaries?.length} 条调用 + 最近抓包`
                      : '自动拉取最近抓包样本')
                }}
              </NTag>
            </div>
            <div v-if="context.dumpFileNames && context.dumpFileNames.length > 0" class="batch-file-tags">
              <NTag
                v-for="fn in context.dumpFileNames.slice(0, 6)"
                :key="fn"
                size="tiny"
                :bordered="false"
              >
                {{ fn }}
              </NTag>
              <NTag v-if="context.dumpFileNames.length > 6" size="tiny" type="info">
                +{{ context.dumpFileNames.length - 6 }} 条
              </NTag>
            </div>
            <div class="batch-hint">
              AI 将综合分析延迟、超时、429 限流、流中断与协议报错规律，结合当前实际生效配置逐项给出「当前短板 vs 建议替换的优缺点」对比方案。
            </div>
          </template>

          <template v-else>
            <div class="snapshot-header">
              <span :class="statusCodeTagType === 'success' ? 'snapshot-title-ok' : 'snapshot-title'">
                {{ statusCodeTagType === 'success' ? '调用与抓包现场快照' : '故障现场快照' }}
              </span>
              <NSpace :size="6" align="center">
                <NTag v-if="context.totalDurationMs" size="small" type="default">
                  耗时 {{ context.totalDurationMs }}ms
                </NTag>
                <NTag size="small" :type="statusCodeTagType">
                  HTTP {{ context.statusCode || '-' }}
                </NTag>
              </NSpace>
            </div>
            <div class="snapshot-grid">
              <div class="snapshot-item">
                <span class="snapshot-label">目标模型</span>
                <strong>{{ context.requestModel || '-' }} ➔ {{ context.attemptedModel || '-' }}</strong>
              </div>
              <div class="snapshot-item">
                <span class="snapshot-label">上游站点</span>
                <strong>{{ context.targetSiteName || '-' }}</strong>
              </div>
              <div class="snapshot-item">
                <span class="snapshot-label">协议链路</span>
                <strong>{{ context.clientProtocol || '-' }} ➔ {{ context.upstreamProtocolType || '-' }} ({{ context.forwardingMode || '-' }})</strong>
              </div>
            </div>
            <div v-if="context.errorMessage" class="snapshot-error">
              <div class="snapshot-label">上游报错原文</div>
              <pre class="error-pre">{{ context.errorMessage }}</pre>
            </div>
          </template>
        </div>

        <!-- 未诊断时仍保留可回退快照栏，方便随时一键撤回上次替换 -->
        <ConfigProposalComparePanel
          v-if="!result && snapshots.length > 0"
          :proposals="[]"
          :snapshots="snapshots"
          :has-diagnosed="false"
          :reverting-id="revertingId"
          @revert="handleRevertSnapshot"
        />

        <!-- 诊断结果区 -->
        <div v-if="result" class="diagnosis-result-card">
          <div v-if="!result.success" class="result-error">
            <NAlert type="error" :show-icon="true" title="诊断失败">
              {{ result.error || '未能获得有效诊断结果' }}
            </NAlert>
          </div>

          <template v-else>
            <!-- 思考过程 -->
            <div v-if="result.reasoning" class="reasoning-box">
              <div class="reasoning-title">🧠 模型思考过程</div>
              <pre class="reasoning-text">{{ result.reasoning }}</pre>
            </div>

            <!-- 核心结论 -->
            <div v-if="result.summary" class="result-summary-box">
              <div class="summary-title">💡 诊断核心结论</div>
              <p class="summary-text">{{ result.summary }}</p>
            </div>

            <div v-if="result.rootCause" class="result-section">
              <div class="section-title">🔍 根因与现状配置短板分析</div>
              <div class="section-content">{{ result.rootCause }}</div>
            </div>

            <div v-if="result.suggestedAction" class="result-section">
              <div class="section-title">🛠️ 总体调优建议</div>
              <div class="section-content">{{ result.suggestedAction }}</div>
            </div>

            <!-- 核心：左右配置对比与一键替换/回退面板 -->
            <ConfigProposalComparePanel
              :proposals="result.configProposals ?? []"
              :config-health-score="result.configHealthScore"
              :snapshots="snapshots"
              :applying="applyingProposals"
              :reverting-id="revertingId"
              :has-diagnosed="true"
              @apply="handleApplyProposals"
              @revert="handleRevertSnapshot"
            />

            <!-- 原始诊断详情折叠 -->
            <div v-if="result.content" class="raw-content-collapse">
              <NCollapse>
                <NCollapseItem title="📋 查看 AI 诊断原始输出" name="raw">
                  <pre class="raw-pre">{{ result.content }}</pre>
                </NCollapseItem>
              </NCollapse>
            </div>

            <!-- 辅助操作按钮（单条模式下可带入协议诊断台试跑） -->
            <div v-if="!isBatchMode" class="result-actions-bar">
              <NSpace>
                <NButton secondary size="small" @click="handleGoToDiagnostics">
                  🧪 带现场/规则到协议诊断台调试
                </NButton>
              </NSpace>
            </div>
          </template>
        </div>

        <div v-else-if="!diagnosing" class="empty-hint">
          点击上方【{{ isBatchMode ? '开始配置体检' : '开始诊断分析' }}】，AI 将读取抓包现场与当前脱敏系统配置，为您输出左右配置差异、优缺点评估，并支持勾选一键热替换与随时回退。
        </div>
      </div>
    </NDrawerContent>
  </NDrawer>
</template>

<style scoped>
.ai-diagnose-container {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.ai-model-selector-bar {
  padding: 12px;
  background: var(--bg-card, #f8fafc);
  border: 1px solid var(--border-color-global, #e2e8f0);
  border-radius: 8px;
}

.selector-row {
  display: flex;
  align-items: flex-end;
  gap: 12px;
  flex-wrap: wrap;
}

.selector-item {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 220px;
}

.reasoning-toggle {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  padding-bottom: 3px;
}

.selector-btn-wrap {
  padding-bottom: 1px;
}

.selector-label {
  font-size: 11px;
  font-weight: 600;
  color: var(--text-color-secondary, #64748b);
}

.context-snapshot-card {
  padding: 12px;
  background: rgba(239, 68, 68, 0.04);
  border: 1px solid rgba(239, 68, 68, 0.22);
  border-radius: 8px;
}

.context-snapshot-batch {
  background: rgba(59, 130, 246, 0.05);
  border-color: rgba(59, 130, 246, 0.24);
}

.context-snapshot-ok {
  background: rgba(16, 185, 129, 0.05);
  border-color: rgba(16, 185, 129, 0.24);
}

.snapshot-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-bottom: 8px;
}

.snapshot-title {
  font-size: 13px;
  font-weight: 700;
  color: #ef4444;
}

.snapshot-title-info {
  font-size: 13px;
  font-weight: 700;
  color: #2563eb;
}

.snapshot-title-ok {
  font-size: 13px;
  font-weight: 700;
  color: #059669;
}

[data-theme='dark'] .snapshot-title-info {
  color: #60a5fa;
}

[data-theme='dark'] .snapshot-title-ok {
  color: #34d399;
}

.batch-file-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 6px;
}

.batch-hint {
  font-size: 12px;
  color: var(--text-color-secondary, #64748b);
  line-height: 1.5;
}

.snapshot-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 8px;
  font-size: 12px;
  margin-bottom: 8px;
}

@media (max-width: 640px) {
  .snapshot-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

.snapshot-item {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.snapshot-label {
  font-size: 11px;
  color: var(--text-color-secondary, #64748b);
}

.snapshot-error {
  margin-top: 6px;
}

.error-pre {
  margin: 4px 0 0;
  padding: 6px 8px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 11px;
  background: rgba(0, 0, 0, 0.05);
  border-radius: 4px;
  color: #dc2626;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 120px;
  overflow-y: auto;
}

[data-theme='dark'] .error-pre {
  background: rgba(0, 0, 0, 0.28);
  color: #fca5a5;
}

.diagnosis-result-card {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 14px;
  background: var(--bg-card, #ffffff);
  border: 1px solid var(--border-color-global, #e2e8f0);
  border-radius: 8px;
}

.reasoning-box {
  padding: 10px;
  background: rgba(147, 51, 234, 0.05);
  border: 1px solid rgba(147, 51, 234, 0.22);
  border-radius: 6px;
}

.reasoning-title {
  font-size: 12px;
  font-weight: 600;
  color: #9333ea;
  margin-bottom: 4px;
}

[data-theme='dark'] .reasoning-title {
  color: #c084fc;
}

.reasoning-text {
  margin: 0;
  font-size: 11px;
  font-family: inherit;
  color: #6b21a8;
  white-space: pre-wrap;
  max-height: 160px;
  overflow-y: auto;
}

[data-theme='dark'] .reasoning-text {
  color: #e9d5ff;
}

.result-summary-box {
  padding: 10px 12px;
  background: rgba(16, 185, 129, 0.08);
  border-left: 4px solid #10b981;
  border-radius: 4px;
}

.summary-title {
  font-size: 13px;
  font-weight: 700;
  color: #059669;
  margin-bottom: 2px;
}

[data-theme='dark'] .summary-title {
  color: #34d399;
}

.summary-text {
  margin: 0;
  font-size: 13px;
  color: var(--text-primary, #1e293b);
  line-height: 1.5;
}

.result-section {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.section-title {
  font-size: 12px;
  font-weight: 700;
  color: var(--text-primary, #334155);
}

.section-content {
  font-size: 12px;
  line-height: 1.6;
  color: var(--text-primary, #475569);
  white-space: pre-wrap;
}

.raw-content-collapse {
  border-top: 1px dashed var(--border-color-global, #e2e8f0);
  padding-top: 8px;
}

.raw-pre {
  margin: 0;
  font-size: 11px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 240px;
  overflow-y: auto;
  color: var(--text-primary, #334155);
}

.result-actions-bar {
  padding-top: 10px;
  border-top: 1px solid var(--border-color-global, #e2e8f0);
}

.empty-hint {
  text-align: center;
  padding: 36px 20px;
  color: var(--text-color-secondary, #94a3b8);
  font-size: 13px;
  line-height: 1.6;
}
</style>
