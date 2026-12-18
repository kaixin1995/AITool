<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NCard, NForm, NFormItem, NInput, NInputNumber, NSwitch, NButton, NSpace,
  NPopconfirm, NTooltip, NSpin, NSelect, NAlert, NRadioGroup, NRadioButton, NTag,
  NTabs, NTabPane, useMessage
} from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import * as systemApi from '@/api/system'
import type { AiAssistantTargetOption, SystemSettings } from '@/api/system'
import { getChatTargets } from '@/api/chat'
import {
  AI_REASONING_EFFORT_OPTIONS,
  SETTINGS_SECTION_FIELDS,
  buildAiTargetGroupFilterOptions,
  buildFilteredAiTargetSelectOptions,
  buildSettingsSectionPayload,
  countAiTargetsByKind,
  findSelectedAiTarget,
  isSettingsSectionDirty,
  isStaleAiTargetValue,
  resolveSettingsTabFromHash,
  validateSystemSettingsNumbers,
  type AiTargetFilterKind,
  type SettingsSectionKey,
  type SettingsTabKey
} from './systemSettingsState'
import { useAuthStore } from '@/stores/auth'
import { useCurrency } from '@/composables/useCurrency'
import type { SelectOption } from 'naive-ui'
import { httpGet, httpPost } from '@/api/http'

const route = useRoute()
const router = useRouter()
const message = useMessage()
const auth = useAuthStore()
const { currency, setCurrencyDisplay } = useCurrency()

const activeTab = ref<SettingsTabKey>(
  resolveSettingsTabFromHash(route.hash, typeof route.query.tab === 'string' ? route.query.tab : null)
)

watch(activeTab, (tab) => {
  const nextHash = `#${tab}`
  if (route.hash !== nextHash) {
    void router.replace({ hash: nextHash, query: { ...route.query, tab: undefined } })
  }
})

watch(
  () => [route.hash, route.query.tab] as const,
  ([hash, queryTab]) => {
    const resolved = resolveSettingsTabFromHash(hash, typeof queryTab === 'string' ? queryTab : null)
    if (activeTab.value !== resolved) {
      activeTab.value = resolved
    }
  }
)

const currencyOptions: SelectOption[] = [
  { label: '美元（$）', value: 'USD' },
  { label: '人民币（¥）', value: 'CNY' }
]
const loading = ref(false)
const savingSection = ref<SettingsSectionKey | null>(null)
const savedSnapshot = ref<SystemSettings | null>(null)

const pwdChanging = ref(false)
const pwdForm = reactive({
  currentPassword: '',
  newPassword: '',
  confirmPassword: ''
})

async function handleChangePassword(): Promise<void> {
  if (!pwdForm.currentPassword) {
    message.warning('请输入当前密码')
    return
  }
  if (!pwdForm.newPassword || pwdForm.newPassword.length < 6) {
    message.warning('新密码长度至少 6 位')
    return
  }
  if (pwdForm.newPassword !== pwdForm.confirmPassword) {
    message.warning('两次输入的新密码不一致')
    return
  }
  if (pwdForm.newPassword === pwdForm.currentPassword) {
    message.warning('新密码不能与当前密码相同')
    return
  }
  pwdChanging.value = true
  try {
    await auth.changePassword(pwdForm.currentPassword, pwdForm.newPassword, pwdForm.confirmPassword)
    pwdForm.currentPassword = ''
    pwdForm.newPassword = ''
    pwdForm.confirmPassword = ''
    message.success('管理密码修改成功')
  } catch (e) {
    message.error((e as Error).message || '密码修改失败')
  } finally {
    pwdChanging.value = false
  }
}

const stabilityLoading = ref(false)
const stabilitySaving = ref(false)
const stabilityLoaded = ref(false)
const stabilityError = ref('')
const initialStabilitySnapshot = ref('')

interface StabilitySettings {
  keepAliveEnabled: boolean
  keepAliveSeconds: number | null
  loopDetectionEnabled: boolean
  extendedHeadBufferEnabled: boolean
}
interface GatewaySettingsSnapshot extends StabilitySettings {
  revision: string
  [key: string]: unknown
}
const stability = reactive<StabilitySettings>({
  keepAliveEnabled: false,
  keepAliveSeconds: 15,
  loopDetectionEnabled: false,
  extendedHeadBufferEnabled: false
})
const stabilityFields = Object.keys(stability) as (keyof StabilitySettings)[]
function stabilitySnapshot(value: StabilitySettings): string {
  return JSON.stringify(stabilityFields.map(field => value[field]))
}
const isStabilityDirty = computed(
  () => stabilityLoaded.value && stabilitySnapshot(stability) !== initialStabilitySnapshot.value
)

async function loadStability(): Promise<void> {
  stabilityLoading.value = true
  stabilityError.value = ''
  try {
    const health = await httpGet<{ configurationError: string | null }>('/api/admin/gateway-enhancements/status')
    if (health.configurationError) throw new Error(health.configurationError)
    const snapshot = await httpGet<GatewaySettingsSnapshot>('/api/admin/gateway-enhancements')
    for (const field of stabilityFields) {
      Object.assign(stability, { [field]: snapshot[field] })
    }
    initialStabilitySnapshot.value = stabilitySnapshot(snapshot)
    stabilityLoaded.value = true
  } catch (e) {
    stabilityLoaded.value = false
    stabilityError.value = e instanceof Error ? e.message : '稳定性设置加载失败，请重试'
  } finally {
    stabilityLoading.value = false
  }
}

async function saveStability(): Promise<void> {
  if (!stabilityLoaded.value) return
  if (stability.keepAliveSeconds == null || !Number.isInteger(stability.keepAliveSeconds)
    || stability.keepAliveSeconds < 5 || stability.keepAliveSeconds > 60) {
    message.warning('保活间隔须为 5–60 秒的整数')
    return
  }
  stabilitySaving.value = true
  stabilityError.value = ''
  try {
    const health = await httpGet<{ configurationError: string | null }>('/api/admin/gateway-enhancements/status')
    if (health.configurationError) throw new Error(health.configurationError)
    // 保留其他页面管理的预算、搜索和 MCP 设置，用最新版本号检测保存期间的并发修改。
    const latest = await httpGet<GatewaySettingsSnapshot>('/api/admin/gateway-enhancements')
    if (stabilitySnapshot(latest) !== initialStabilitySnapshot.value) {
      throw new Error('稳定性设置已在其他页面修改，当前输入已保留。请先记录需要保留的修改，重新加载后再保存')
    }
    await httpPost('/api/admin/gateway-enhancements', { ...latest, ...stability })
    initialStabilitySnapshot.value = stabilitySnapshot(stability)
    message.success('稳定性设置已保存')
  } catch (e) {
    stabilityError.value = e instanceof Error ? e.message : '稳定性设置保存失败，请重试'
  } finally {
    stabilitySaving.value = false
  }
}

const aiTargets = ref<AiAssistantTargetOption[]>([])
const aiTargetsLoading = ref(false)
const aiTargetsLoaded = ref(false)
const aiTargetKindFilter = ref<AiTargetFilterKind>('all')
const aiTargetGroupFilter = ref<string | null>(null)

const aiTargetCounts = computed(() => countAiTargetsByKind(aiTargets.value))
const aiTargetGroupOptions = computed(() =>
  buildAiTargetGroupFilterOptions(aiTargets.value, aiTargetKindFilter.value)
)
const aiTargetOptions = computed(() =>
  buildFilteredAiTargetSelectOptions(
    aiTargets.value,
    aiTargetKindFilter.value,
    aiTargetGroupFilter.value,
    form.defaultAiTargetMappingId
  )
)
const selectedAiTarget = computed(() =>
  findSelectedAiTarget(aiTargets.value, form.defaultAiTargetMappingId)
)
const isCurrentAiTargetStale = computed(() =>
  isStaleAiTargetValue(aiTargets.value, form.defaultAiTargetMappingId, aiTargetsLoaded.value)
)

watch(aiTargetKindFilter, () => {
  // 切换「号池 / 单号」筛选时重置归属下拉，避免停留在不属于当前类型的分组
  aiTargetGroupFilter.value = null
})

function normalizeSelectedAiTargetCase(): void {
  const matched = findSelectedAiTarget(aiTargets.value, form.defaultAiTargetMappingId)
  if (matched && form.defaultAiTargetMappingId !== matched.value) {
    form.defaultAiTargetMappingId = matched.value
  }
  if (savedSnapshot.value) {
    const snapMatched = findSelectedAiTarget(aiTargets.value, savedSnapshot.value.defaultAiTargetMappingId)
    if (snapMatched && savedSnapshot.value.defaultAiTargetMappingId !== snapMatched.value) {
      savedSnapshot.value.defaultAiTargetMappingId = snapMatched.value
    }
  }
}

function clearStaleAiTarget(): void {
  form.defaultAiTargetMappingId = null
}

async function loadAiTargets(): Promise<void> {
  aiTargetsLoading.value = true
  try {
    aiTargets.value = await systemApi.getAiAssistantTargets()
    aiTargetsLoaded.value = true
    normalizeSelectedAiTargetCase()
  } catch {
    // 兼容旧后端回退：若新接口不可用则降级拉取单号目标列表
    try {
      const legacy = await getChatTargets()
      const seen = new Set<string>()
      const fallback: AiAssistantTargetOption[] = []
      for (const target of legacy) {
        if (seen.has(target.mappingId)) continue
        seen.add(target.mappingId)
        const siteName = target.siteName?.trim() || '未命名站点'
        const modelLabel = target.modelDisplayName?.trim() || target.siteModelName?.trim() || '未知模型'
        fallback.push({
          value: target.mappingId,
          kind: 'single',
          groupId: siteName,
          groupName: siteName,
          modelName: modelLabel,
          label: `${siteName} / ${modelLabel}`,
          memberCount: 1
        })
      }
      aiTargets.value = fallback
      aiTargetsLoaded.value = true
      normalizeSelectedAiTargetCase()
    } catch {
      // 目标列表加载失败不阻塞设置页其余功能，仅下拉为空。
    }
  } finally {
    aiTargetsLoading.value = false
  }
}

const clearLogsForm = reactive({
  source: null as string | null,
  startTime: '',
  endTime: ''
})

const sourceOptions = [
  { label: '全部来源', value: '' },
  { label: '代理', value: 'proxy' },
  { label: '对话测试', value: 'chat' },
  { label: 'Claude Code', value: 'claude-code' },
  { label: 'OAuth 账号', value: 'codex' },
  { label: 'Open Code', value: 'open-code' },
  { label: 'ZCode', value: 'zcode' },
  { label: '手动检测', value: 'detection-manual' },
  { label: '定时检测', value: 'detection-task' }
]

const clearLogsScopeText = computed(() => {
  const parts = []
  if (clearLogsForm.source) parts.push(`来源 ${clearLogsForm.source}`)
  if (clearLogsForm.startTime) parts.push(`从 ${clearLogsForm.startTime}`)
  if (clearLogsForm.endTime) parts.push(`到 ${clearLogsForm.endTime}`)
  return parts.length ? parts.join('，') : '全部 UsageLogs'
})

const form = reactive<SystemSettings>({
  proxyRequestTimeoutSeconds: 60,
  proxyStreamIdleTimeoutSeconds: 0,
  proxyRetryCount: 1,
  rateLimitRetryCount: 0,
  detectionRequestTimeoutSeconds: 60,
  detectionRetryCount: 0,
  detectionConcurrency: 1,
  circuitBreakerFailureThreshold: 5,
  circuitBreakerRecoveryMinutes: 2,
  usageLogRetentionDays: 7,
  usageLogAutoCleanupEnabled: true,
  developerFeaturesEnabled: false,
  developerTraceEnabled: true,
  developerFailureDumpEnabled: true,
  developerSimulatorEnabled: true,
  developerProtocolDiagnosticsEnabled: true,
  developerSqlMigrationsEnabled: true,
  developerProxyProfilesEnabled: false,
  concurrencyMode: 0,
  concurrencyQueueTimeoutSeconds: 120,
  routeQuotaOrderingEnabled: false,
  sessionAffinityEnabled: false,
  tieredRouteCooldownEnabled: false,
  strictClientErrorFallbackEnabled: false,
  streamHeadBufferEnabled: false,
  oauthFeaturesEnabled: false,
  oauthInspectionEnabled: false,
  oauthInspectionIntervalSeconds: 1800,
  oauthQuotaMaxCacheHours: 6,
  oauthAutoDisableThresholdPercent: 95,
  oauthInspectionCacheEnabled: false,
  codexWeeklyAnchorEnabled: false,
  responsesUnknownItemPolicy: 'warn',
  defaultAiTargetMappingId: null,
  defaultAiReasoningEffort: '',
  lastUsageLogPrunedAt: null,
  lastUsageLogPrunedCount: 0
})

const sectionLabels: Record<SettingsSectionKey, string> = {
  proxy: '代理设置',
  aiAssistant: 'AI 助手设置',
  detection: '检测设置',
  oauth: 'OAuth 与巡检设置',
  developer: '开发者功能开关',
  logs: '日志保留设置'
}

const sectionDirty = computed<Record<SettingsSectionKey, boolean>>(() => ({
  proxy: isSettingsSectionDirty('proxy', form, savedSnapshot.value),
  aiAssistant: isSettingsSectionDirty('aiAssistant', form, savedSnapshot.value),
  detection: isSettingsSectionDirty('detection', form, savedSnapshot.value),
  oauth: isSettingsSectionDirty('oauth', form, savedSnapshot.value),
  developer: isSettingsSectionDirty('developer', form, savedSnapshot.value),
  logs: isSettingsSectionDirty('logs', form, savedSnapshot.value)
}))

const tabDirty = computed<Record<SettingsTabKey, boolean>>(() => ({
  proxy: sectionDirty.value.proxy || isStabilityDirty.value,
  'ai-assistant': sectionDirty.value.aiAssistant,
  'detection-oauth': sectionDirty.value.detection || sectionDirty.value.oauth,
  features: sectionDirty.value.developer,
  logs: sectionDirty.value.logs,
  security: Boolean(pwdForm.currentPassword || pwdForm.newPassword || pwdForm.confirmPassword)
}))

async function loadSettings(): Promise<void> {
  loading.value = true
  try {
    const s = await systemApi.getSystemSettings()
    const normalized: SystemSettings = {
      ...s,
      codexWeeklyAnchorEnabled: Boolean(s.codexWeeklyAnchorEnabled),
      defaultAiReasoningEffort: s.defaultAiReasoningEffort ?? ''
    }
    Object.assign(form, normalized)
    savedSnapshot.value = { ...normalized }
    normalizeSelectedAiTargetCase()
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    loading.value = false
  }
}

function resetSection(section: SettingsSectionKey): void {
  if (!savedSnapshot.value) return
  const target = form as unknown as Record<string, unknown>
  const snap = savedSnapshot.value as unknown as Record<string, unknown>
  for (const field of SETTINGS_SECTION_FIELDS[section]) {
    target[field] = snap[field]
  }
}

async function handleSaveSection(section: SettingsSectionKey): Promise<void> {
  const payload = buildSettingsSectionPayload(section, form)
  const validationError = validateSystemSettingsNumbers(payload)
  if (validationError) {
    message.warning(validationError)
    return
  }

  savingSection.value = section
  try {
    await systemApi.updateSystemSettings(payload)
    // 仅更新已保存区块的快照字段，不覆盖其他页签正在编辑中的草稿。
    if (savedSnapshot.value) {
      const snap = savedSnapshot.value as unknown as Record<string, unknown>
      const cur = form as unknown as Record<string, unknown>
      for (const field of SETTINGS_SECTION_FIELDS[section]) {
        snap[field] = cur[field]
      }
    }
    // 开发者或 OAuth 功能开关变更后，立即同步侧边栏与菜单权限快照。
    if (section === 'developer' || section === 'oauth') {
      await auth.fetchStatus()
    }
    message.success(`${sectionLabels[section]}已保存`)
  } catch {
    // updateSystemSettings 已通过全局响应拦截器弹出错误提示，此处捕获避免未处理的 Promise rejection。
  } finally {
    savingSection.value = null
  }
}

async function refreshPruneMetadata(): Promise<void> {
  try {
    const latest = await systemApi.getSystemSettings()
    form.lastUsageLogPrunedAt = latest.lastUsageLogPrunedAt
    form.lastUsageLogPrunedCount = latest.lastUsageLogPrunedCount
    if (savedSnapshot.value) {
      savedSnapshot.value.lastUsageLogPrunedAt = latest.lastUsageLogPrunedAt
      savedSnapshot.value.lastUsageLogPrunedCount = latest.lastUsageLogPrunedCount
    }
  } catch {
    // 忽略元数据刷新失败
  }
}

async function handleClearFilteredLogs(): Promise<void> {
  const result = await systemApi.clearUsageLogs(false, {
    source: clearLogsForm.source || undefined,
    startTime: clearLogsForm.startTime ? new Date(clearLogsForm.startTime).toISOString() : undefined,
    endTime: clearLogsForm.endTime ? new Date(clearLogsForm.endTime).toISOString() : undefined
  })
  message.success(`已清空 ${result.deletedCount} 条日志`)
  await refreshPruneMetadata()
}

async function handleClearAllLogs(): Promise<void> {
  const result = await systemApi.clearUsageLogs(true)
  message.success(`已清空 ${result.deletedCount} 条日志`)
  await refreshPruneMetadata()
}

onMounted(() => {
  void loadSettings()
  void loadAiTargets()
  void loadStability()
})
</script>

<template>
  <div class="page-container settings-page">
    <PageHeader title="系统设置" subtitle="按模块分门别类配置，每个页签与设置块均支持独立保存、互不干扰" />

    <NSpin :show="loading">
      <NCard class="settings-tabs-card" :content-style="{ padding: '0' }">
        <NTabs v-model:value="activeTab" type="line" class="settings-tabs" pane-class="settings-tab-pane">
          <!-- 1. 代理与稳定性 -->
          <NTabPane name="proxy">
            <template #tab>
              <span class="settings-tab-label">
                代理与稳定性
                <span v-if="tabDirty.proxy" class="tab-dirty-dot" title="存在未保存修改" />
              </span>
            </template>

            <div class="settings-stack">
              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">代理转发与熔断策略</h5>
                    <p class="settings-card-desc">控制超时、重试、并发排队、熔断恢复以及路由调度增强策略。</p>
                  </div>
                  <NTag v-if="sectionDirty.proxy" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <NForm label-placement="top">
                  <div class="settings-grid">
                    <NFormItem>
                      <template #label><span class="form-label-tip">代理超时时间（秒）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>单次代理转发请求等待上游响应的最长时间。值过小容易让慢响应被截断。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.proxyRequestTimeoutSeconds" :min="1" :step="5" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">流式空闲超时（秒）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>流式转发时相邻两次收到上游数据的最大间隔，超过即判定上游挂起并终止。0 表示不启用（默认）。推理模型首 token 前可能长时间静默，请谨慎调小。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.proxyStreamIdleTimeoutSeconds" :min="0" :step="30" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">代理重试次数<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>当前路由失败后允许重新尝试的次数。值越大越有机会切到其他路由。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.proxyRetryCount" :min="0" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">429 重试次数<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>上游返回 429（速率限制）时的连续重试次数，默认 0（一次 429 即失败并切换路由）。设为 3 表示连续 3 次 429 才算该路由失败，期间任一次成功即算成功。重试不消耗「代理重试次数」预算。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.rateLimitRetryCount" :min="0" :max="10" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">熔断失败阈值<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>同一路由连续失败多少次后进入熔断。数值越小越敏感。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.circuitBreakerFailureThreshold" :min="1" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">熔断恢复时间（分钟）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>路由熔断后等待多久才允许再次尝试恢复。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.circuitBreakerRecoveryMinutes" :min="1" />
                    </NFormItem>
                  </div>

                  <div class="settings-grid compact-row">
                    <NFormItem>
                      <template #label><span class="form-label-tip">并发打满策略<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>“跳过”直接尝试下一顺位路由；“排队等待”先等待并发槽位释放。</NTooltip></span></template>
                      <NSelect
                        :value="form.concurrencyMode"
                        :options="[
                          { label: '跳过 → 尝试下一顺位模型', value: 0 },
                          { label: '排队等待 → 直到释放或超时', value: 1 }
                        ]"
                        @update:value="(value: number) => (form.concurrencyMode = value)"
                      />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">排队等待超时（秒）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>仅在“排队等待”模式下生效。超时后顺延到下一顺位。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.concurrencyQueueTimeoutSeconds" :min="1" :step="30" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">Responses 未知条目策略<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>Codex 等客户端升级可能引入网关白名单没有的新条目类型：「放行+告警」（默认）自动改走 Responses 原生站点透传，升级零中断并留遥测转储；「一律拒绝」为旧行为。显式引用、载荷缺失等安全校验不受影响，始终拦截。</NTooltip></span></template>
                      <NSelect
                        :value="form.responsesUnknownItemPolicy"
                        :options="[
                          { label: '放行 + 告警（推荐）', value: 'warn' },
                          { label: '一律拒绝', value: 'reject' }
                        ]"
                        @update:value="(value: string) => (form.responsesUnknownItemPolicy = value)"
                      />
                    </NFormItem>
                  </div>

                  <div class="compact-row">
                    <NFormItem>
                      <template #label><span class="form-label-tip">路由候选策略<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>对齐 magpie 的路由增强，全部默认关闭；开启前行为与旧版完全一致。</NTooltip></span></template>
                      <div class="settings-switch-column">
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.routeQuotaOrderingEnabled" />配额感知排序（额度窗口最快重置的候选优先）</label>
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.sessionAffinityEnabled" />会话亲和（同一会话粘住上次成功候选，保住上游 prompt cache）</label>
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.tieredRouteCooldownEnabled" />分级冷却（配额 429 休到重置点、限流按 Retry-After）</label>
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.strictClientErrorFallbackEnabled" />客户端错误严格回退（400 词表命中才回退下一候选）</label>
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.streamHeadBufferEnabled" />流式首包蓄流（扣住热身块，上游秒断时可无感回退）</label>
                      </div>
                    </NFormItem>
                  </div>
                </NForm>

                <div class="section-actions">
                  <NButton type="primary" :loading="savingSection === 'proxy'" @click="handleSaveSection('proxy')">
                    保存代理设置
                  </NButton>
                  <NButton v-if="sectionDirty.proxy" secondary :disabled="savingSection === 'proxy'" @click="resetSection('proxy')">
                    还原未保存改动
                  </NButton>
                </div>
              </NCard>

              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">流式稳定性增强</h5>
                    <p class="settings-card-desc">SSE 心跳保活、异常死循环重复输出截断与流式首包缓冲延长。</p>
                  </div>
                  <NTag v-if="isStabilityDirty" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <NAlert v-if="stabilityError" type="error" class="stability-alert">{{ stabilityError }}；保存失败时会保留当前输入，请确认后重试。</NAlert>
                <NSpin :show="stabilityLoading">
                  <NForm label-placement="top" :disabled="!stabilityLoaded || stabilitySaving">
                    <div class="settings-grid">
                      <NFormItem>
                        <template #label><span class="form-label-tip">流式保活<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>在已开始输出的 SSE 完整事件边界发送保活注释，减少空闲连接断开。首字输出前不发送，也不延长客户端自身超时；不适用于 WebSocket。</NTooltip></span></template>
                        <label class="settings-switch-inline"><NSwitch v-model:value="stability.keepAliveEnabled" />启用流式保活</label>
                      </NFormItem>
                      <NFormItem label="保活间隔（秒）">
                        <NInputNumber v-model:value="stability.keepAliveSeconds" :min="5" :max="60" :precision="0" :disabled="!stability.keepAliveEnabled || !stabilityLoaded || stabilitySaving" />
                      </NFormItem>
                    </div>
                    <div class="settings-switch-column compact-row">
                      <label class="settings-switch-inline"><NSwitch v-model:value="stability.loopDetectionEnabled" /><span class="form-label-tip">检测并终止重复输出<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>流式回答出现大量重复文本时终止请求，避免持续消耗额度；刻意重复的超长内容也可能被截断。</NTooltip></span></label>
                      <label class="settings-switch-inline"><NSwitch v-model:value="stability.extendedHeadBufferEnabled" /><span class="form-label-tip">延长流式热身事件缓冲<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>延长 Responses、Chat 和 Claude 流式正文之前的准备事件缓冲，保留故障回退机会；正文、推理或工具内容开始后立即放行。</NTooltip></span></label>
                    </div>
                  </NForm>
                </NSpin>

                <div class="section-actions">
                  <NButton type="primary" :loading="stabilitySaving" :disabled="!stabilityLoaded || stabilityLoading" @click="saveStability">
                    保存稳定性设置
                  </NButton>
                  <NButton v-if="!stabilityLoaded" :loading="stabilityLoading" @click="loadStability">重新加载</NButton>
                  <NPopconfirm v-else-if="stabilityError" @positive-click="loadStability">
                    <template #trigger><NButton :disabled="stabilitySaving || stabilityLoading">重新加载稳定性设置</NButton></template>
                    重新加载会用服务器上的最新设置替换当前未保存的输入，确认继续？
                  </NPopconfirm>
                </div>
              </NCard>
            </div>
          </NTabPane>

          <!-- 2. AI 助手 -->
          <NTabPane name="ai-assistant">
            <template #tab>
              <span class="settings-tab-label">
                AI 助手
                <span v-if="tabDirty['ai-assistant']" class="tab-dirty-dot" title="存在未保存修改" />
              </span>
            </template>

            <div class="settings-stack">
              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">默认 AI 助手模型与思考等级</h5>
                    <p class="settings-card-desc">供「查最新版请求头」「AI 查价格」「协议自愈诊断」等全站 AI 能力共用，支持号池自动切流。</p>
                  </div>
                  <NTag v-if="sectionDirty.aiAssistant" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <NForm label-placement="top">
                  <div class="ai-assistant-panel">
                    <div class="ai-target-filter-row">
                      <NRadioGroup v-model:value="aiTargetKindFilter" size="small">
                        <NRadioButton value="all">全部 ({{ aiTargetCounts.all }})</NRadioButton>
                        <NRadioButton value="pool">号池模型 ({{ aiTargetCounts.pool }})</NRadioButton>
                        <NRadioButton value="single">单号模型 ({{ aiTargetCounts.single }})</NRadioButton>
                      </NRadioGroup>
                      <NSelect
                        v-model:value="aiTargetGroupFilter"
                        class="ai-target-group-select"
                        size="small"
                        :options="aiTargetGroupOptions"
                        :disabled="aiTargetGroupOptions.length === 0"
                        filterable
                        clearable
                        :placeholder="aiTargetKindFilter === 'pool' ? '按号池筛选（全部号池）' : aiTargetKindFilter === 'single' ? '按单号/站点筛选（全部）' : '按具体号池 / 单号筛选'"
                      />
                    </div>

                    <NFormItem class="ai-target-field">
                      <template #label>
                        <span class="form-label-tip">默认 AI 站点/模型<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>「请求头模板库」的 AI 查最新版、「模型价格」的 AI 查价格、「协议诊断」等功能通过该目标发起查询。支持选择「号池模型」（单号异常自动切流）或「单号模型」，可按类型与归属筛选并输入关键字搜索。</NTooltip></span>
                      </template>
                      <div class="ai-target-select-wrap">
                        <NSelect
                          v-model:value="form.defaultAiTargetMappingId"
                          :options="aiTargetOptions"
                          :loading="aiTargetsLoading"
                          filterable
                          clearable
                          :consistent-menu-width="false"
                          placeholder="-- 选择用于 AI 助手的号池模型或单号模型 --"
                        />
                        <div v-if="selectedAiTarget" class="ai-target-status-row">
                          <NTag
                            size="small"
                            :type="selectedAiTarget.kind === 'pool' ? 'success' : 'info'"
                            :bordered="false"
                          >
                            {{ selectedAiTarget.kind === 'pool' ? `号池 · ${selectedAiTarget.memberCount} 可用账号自动切流` : '单号直连' }}
                          </NTag>
                          <span class="ai-target-status-text">
                            {{ selectedAiTarget.groupName }} / {{ selectedAiTarget.modelName }}
                          </span>
                        </div>
                        <div v-else-if="isCurrentAiTargetStale" class="ai-target-stale-row">
                          <span>当前已保存的目标（{{ form.defaultAiTargetMappingId }}）已失效或对应模型已删除，请重新选择后保存。</span>
                          <NButton size="tiny" secondary type="warning" @click="clearStaleAiTarget">清空失效值</NButton>
                        </div>
                      </div>
                    </NFormItem>

                    <NFormItem class="ai-effort-field">
                      <template #label>
                        <span class="form-label-tip">默认思考等级<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>控制 AI 助手（查最新版、查价格、默认 AI 诊断）调用时使用的思考强度。选「跟随模型 / 上游默认」时不额外指定；选定具体等级（如 low / medium / high / none）会按 OpenAI / Responses / Anthropic / Gemini 四协议自动注入，高档位会自动放宽输出上限以防空正文。</NTooltip></span>
                      </template>
                      <NSelect
                        v-model:value="form.defaultAiReasoningEffort"
                        :options="AI_REASONING_EFFORT_OPTIONS"
                        clearable
                        placeholder="跟随模型 / 上游默认（不指定）"
                      />
                    </NFormItem>
                  </div>
                </NForm>

                <div class="section-actions">
                  <NButton type="primary" :loading="savingSection === 'aiAssistant'" @click="handleSaveSection('aiAssistant')">
                    保存 AI 助手设置
                  </NButton>
                  <NButton v-if="sectionDirty.aiAssistant" secondary :disabled="savingSection === 'aiAssistant'" @click="resetSection('aiAssistant')">
                    还原未保存改动
                  </NButton>
                </div>
              </NCard>
            </div>
          </NTabPane>

          <!-- 3. 检测与 OAuth -->
          <NTabPane name="detection-oauth">
            <template #tab>
              <span class="settings-tab-label">
                检测与 OAuth
                <span v-if="tabDirty['detection-oauth']" class="tab-dirty-dot" title="存在未保存修改" />
              </span>
            </template>

            <div class="settings-stack">
              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">模型检测设置</h5>
                    <p class="settings-card-desc">控制手动探测与定时 Cron 模型健康检查的超时、重试与并行度。</p>
                  </div>
                  <NTag v-if="sectionDirty.detection" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <NForm label-placement="top">
                  <div class="settings-grid">
                    <NFormItem>
                      <template #label><span class="form-label-tip">检测超时时间（秒）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>单次检测请求在上游站点等待响应的最长时间。数值过小可能把慢站点误判为失败。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.detectionRequestTimeoutSeconds" :min="1" :step="5" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">检测重试次数<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>单个检测映射失败后重新尝试的次数。值越大越容易排除偶发网络抖动。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.detectionRetryCount" :min="0" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">检测并发数<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>同一时刻并行执行的检测数量。值越大整轮检测越快完成。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.detectionConcurrency" :min="1" />
                    </NFormItem>
                  </div>
                </NForm>

                <div class="section-actions">
                  <NButton type="primary" :loading="savingSection === 'detection'" @click="handleSaveSection('detection')">
                    保存检测设置
                  </NButton>
                  <NButton v-if="sectionDirty.detection" secondary :disabled="savingSection === 'detection'" @click="resetSection('detection')">
                    还原未保存改动
                  </NButton>
                </div>
              </NCard>

              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title form-label-tip">OAuth 功能与账号额度巡检<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>仅在 OAuth 账号功能总开关和自动巡检开启时生效。启用账号按常规周期检查；额度自动禁用账号独立按随机 40–60 分钟真实复查，手动、功能开关、上游禁用和冷却中的账号不参与此恢复复查。</NTooltip></h5>
                    <p class="settings-card-desc">统一管理 OAuth 账号功能总开关、定时巡检周期、额度缓存与自动禁用阈值。</p>
                  </div>
                  <NTag v-if="sectionDirty.oauth" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <NForm label-placement="top">
                  <div class="oauth-master-row">
                    <label class="switch-line">
                      <NSwitch v-model:value="form.oauthFeaturesEnabled" />
                      <span class="form-label-tip">启用 OAuth 账号功能<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>总开关，控制 OAuth 账号、凭证导入、额度与巡检功能。</NTooltip></span>
                    </label>
                  </div>

                  <div class="oauth-inspection-row">
                    <NFormItem>
                      <div class="oauth-switch-pair">
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.oauthInspectionEnabled" :disabled="!form.oauthFeaturesEnabled" />启用自动巡检</label>
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.oauthInspectionCacheEnabled" :disabled="!form.oauthFeaturesEnabled" /><span class="form-label-tip">启用巡检缓存<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后，常规巡检中未被使用的账号可命中近期缓存额度，减少上游请求；关闭（默认）后常规巡检真实刷新。额度自动禁用账号的随机恢复复查始终绕过缓存，失败后也重新随机等待 40–60 分钟。</NTooltip></span></label>
                        <label class="settings-switch-inline"><NSwitch v-model:value="form.codexWeeklyAnchorEnabled" :disabled="!form.oauthFeaturesEnabled" /><span class="form-label-tip">Codex 周刷新时间自动固定<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后，当 Codex 账号周额度到期刷新或官方突然提前刷新、处于 0% 未激活顺延状态时，后台自动发起一次极简会话以固定下一次周刷新时间。可在 OAuth 账号编辑中按单号独立覆盖（跟随全局 / 单独开启 / 单独关闭）；手动禁用的账号不会触发。</NTooltip></span></label>
                      </div>
                    </NFormItem>
                    <NFormItem class="oauth-field">
                      <template #label><span class="form-label-tip">巡检周期（秒）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>常规账号巡检的间隔，下限 30 秒。额度自动禁用账号使用独立的随机 40–60 分钟恢复复查，不受本周期和缓存时长控制。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.oauthInspectionIntervalSeconds" :min="30" :step="30" :disabled="!form.oauthFeaturesEnabled" />
                    </NFormItem>
                    <NFormItem class="oauth-field">
                      <template #label><span class="form-label-tip">额度缓存最大小时数<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>未被使用的账号可以命中缓存，但超过该小时数后会强制真实刷新一次额度。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.oauthQuotaMaxCacheHours" :min="1" :disabled="!form.oauthFeaturesEnabled" />
                    </NFormItem>
                    <NFormItem class="oauth-field">
                      <template #label><span class="form-label-tip">自动禁用阈值（%）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>当账号额度达到该使用百分比时自动禁用，建议 95。</NTooltip></span></template>
                      <NInputNumber v-model:value="form.oauthAutoDisableThresholdPercent" :min="1" :max="100" :disabled="!form.oauthFeaturesEnabled" />
                    </NFormItem>
                  </div>
                </NForm>

                <div class="section-actions">
                  <NButton type="primary" :loading="savingSection === 'oauth'" @click="handleSaveSection('oauth')">
                    保存 OAuth 与巡检设置
                  </NButton>
                  <NButton v-if="sectionDirty.oauth" secondary :disabled="savingSection === 'oauth'" @click="resetSection('oauth')">
                    还原未保存改动
                  </NButton>
                </div>
              </NCard>
            </div>
          </NTabPane>

          <!-- 4. 功能与显示 -->
          <NTabPane name="features">
            <template #tab>
              <span class="settings-tab-label">
                功能与显示
                <span v-if="tabDirty.features" class="tab-dirty-dot" title="存在未保存修改" />
              </span>
            </template>

            <div class="settings-stack">
              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">显示设置</h5>
                    <p class="settings-card-desc">界面货币显示偏好，切换后立即生效，无需手动保存。</p>
                  </div>
                  <NTag size="small" type="success" :bordered="false">即时生效</NTag>
                </div>

                <NForm label-placement="top">
                  <div class="settings-grid">
                    <NFormItem>
                      <template #label><span class="form-label-tip">金额货币<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>统计页与使用日志中消耗金额的展示货币。计价基准恒为美元，人民币按模型价格表中的汇率换算显示。选择后立即生效，无需点保存。</NTooltip></span></template>
                      <NSelect :value="currency" :options="currencyOptions" @update:value="setCurrencyDisplay" />
                    </NFormItem>
                  </div>
                </NForm>
              </NCard>

              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">开发者功能开关</h5>
                    <p class="settings-card-desc">按需开启调试追踪、抓包、协议诊断、SQL 迁移与出口代理池，关闭可降低常驻开销。</p>
                  </div>
                  <NTag v-if="sectionDirty.developer" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <div class="switch-stack">
                  <label class="switch-line"><NSwitch v-model:value="form.developerFeaturesEnabled" /><span class="form-label-tip">启用开发者功能<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后提供调用调试等开发者功能，并保留最近 100 条调用轨迹。</NTooltip></span></label>
                  <div v-if="form.developerFeaturesEnabled" class="developer-tab-switch-row">
                    <label class="settings-switch-inline"><NSwitch v-model:value="form.developerTraceEnabled" /><span class="form-label-tip">调用追踪<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后每个代理请求都会采集请求/响应报文用于调试（有内存与分配开销）；排查问题时再开。</NTooltip></span></label>
                    <label class="settings-switch-inline"><NSwitch v-model:value="form.developerFailureDumpEnabled" /><span class="form-label-tip">诊断抓包<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后失败请求自动落盘完整报文 dump；关闭可省去失败时的 dump 构建开销。</NTooltip></span></label>
                    <label class="settings-switch-inline"><NSwitch v-model:value="form.developerSimulatorEnabled" /><span class="form-label-tip">请求模拟器<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>按需功能，无后台开销；关闭仅隐藏入口。</NTooltip></span></label>
                    <label class="settings-switch-inline"><NSwitch v-model:value="form.developerProtocolDiagnosticsEnabled" /><span class="form-label-tip">协议诊断与 AI 自愈<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>按需功能；关闭隐藏入口并禁用相关 API。</NTooltip></span></label>
                    <label class="settings-switch-inline"><NSwitch v-model:value="form.developerSqlMigrationsEnabled" /><span class="form-label-tip">SQL 迁移<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>按需功能；关闭隐藏入口并禁用脚本执行，减少常开的管理面。</NTooltip></span></label>
                    <label class="settings-switch-inline"><NSwitch v-model:value="form.developerProxyProfilesEnabled" /><span class="form-label-tip">网络代理池<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>默认关闭。开启后显示出口代理池管理，并可在站点/映射中绑定出口代理；关闭时全链路直连（已有代理数据保留，重新开启即恢复）。</NTooltip></span></label>
                  </div>
                </div>

                <div class="section-actions">
                  <NButton type="primary" :loading="savingSection === 'developer'" @click="handleSaveSection('developer')">
                    保存开发者功能开关
                  </NButton>
                  <NButton v-if="sectionDirty.developer" secondary :disabled="savingSection === 'developer'" @click="resetSection('developer')">
                    还原未保存改动
                  </NButton>
                </div>
              </NCard>
            </div>
          </NTabPane>

          <!-- 5. 日志与维护 -->
          <NTabPane name="logs">
            <template #tab>
              <span class="settings-tab-label">
                日志与维护
                <span v-if="tabDirty.logs" class="tab-dirty-dot" title="存在未保存修改" />
              </span>
            </template>

            <div class="settings-stack">
              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">日志保留策略</h5>
                    <p class="settings-card-desc">配置 UsageLogs 留存周期与后台自动清理任务。</p>
                  </div>
                  <NTag v-if="sectionDirty.logs" size="small" type="warning" :bordered="false">未保存</NTag>
                </div>

                <NForm label-placement="top">
                  <div class="settings-grid">
                    <NFormItem label="UsageLogs 保留天数">
                      <NInputNumber v-model:value="form.usageLogRetentionDays" :min="1" />
                    </NFormItem>
                    <NFormItem label="自动清理">
                      <label class="settings-switch-inline"><NSwitch v-model:value="form.usageLogAutoCleanupEnabled" />启用自动清理</label>
                    </NFormItem>
                    <NFormItem>
                      <div class="settings-muted-text">最近一次自动清理数量：{{ form.lastUsageLogPrunedCount }}</div>
                    </NFormItem>
                  </div>
                </NForm>

                <div class="section-actions">
                  <NButton type="primary" :loading="savingSection === 'logs'" @click="handleSaveSection('logs')">
                    保存日志设置
                  </NButton>
                  <NButton v-if="sectionDirty.logs" secondary :disabled="savingSection === 'logs'" @click="resetSection('logs')">
                    还原未保存改动
                  </NButton>
                </div>
              </NCard>

              <NCard class="settings-card settings-body-card danger-card">
                <h5 class="settings-card-title danger-title">危险操作 · 手动清空日志</h5>
                <p class="danger-copy">手动清空 UsageLogs，并同步清空 Analytics 统计缓存。留空表示不限制该条件；来源和日期都不填时会清空全部 UsageLogs。</p>
                <div class="clear-logs-grid">
                  <label class="danger-field">
                    <span>来源</span>
                    <NSelect v-model:value="clearLogsForm.source" :options="sourceOptions" clearable placeholder="全部来源" />
                  </label>
                  <label class="danger-field">
                    <span>开始时间</span>
                    <input v-model="clearLogsForm.startTime" class="danger-time-input" type="datetime-local" />
                  </label>
                  <label class="danger-field">
                    <span>结束时间</span>
                    <input v-model="clearLogsForm.endTime" class="danger-time-input" type="datetime-local" />
                  </label>
                </div>
                <NSpace class="danger-actions">
                  <NPopconfirm @positive-click="handleClearFilteredLogs">
                    <template #trigger><NButton type="error" secondary>清空 UsageLogs</NButton></template>
                    确认清空符合条件的 UsageLogs 吗？范围：{{ clearLogsScopeText }}。
                  </NPopconfirm>
                  <NPopconfirm @positive-click="handleClearAllLogs">
                    <template #trigger><NButton type="error">清空全部</NButton></template>
                    确认直接清空全部 UsageLogs 吗？这会同步清空 Analytics 统计缓存。
                  </NPopconfirm>
                </NSpace>
              </NCard>
            </div>
          </NTabPane>

          <!-- 6. 安全与密码 -->
          <NTabPane name="security">
            <template #tab>
              <span class="settings-tab-label">
                安全与密码
                <span v-if="tabDirty.security" class="tab-dirty-dot" title="存在未提交输入" />
              </span>
            </template>

            <div class="settings-stack">
              <NCard class="settings-card settings-body-card">
                <div class="settings-card-header-row">
                  <div>
                    <h5 class="settings-card-title">修改管理密码</h5>
                    <p class="settings-card-desc">更新后台登录管理员密码，新密码长度不少于 6 位。</p>
                  </div>
                </div>

                <NForm label-placement="top" @keyup.enter="handleChangePassword">
                  <div class="settings-grid">
                    <NFormItem label="当前密码">
                      <NInput v-model:value="pwdForm.currentPassword" type="password" show-password-on="click" placeholder="请输入当前密码" style="width: 220px" />
                    </NFormItem>
                    <NFormItem label="新密码">
                      <NInput v-model:value="pwdForm.newPassword" type="password" show-password-on="click" placeholder="至少 6 位" style="width: 220px" />
                    </NFormItem>
                    <NFormItem label="确认新密码">
                      <NInput v-model:value="pwdForm.confirmPassword" type="password" show-password-on="click" placeholder="再次输入新密码" style="width: 220px" />
                    </NFormItem>
                  </div>
                </NForm>

                <div class="section-actions">
                  <NButton type="primary" :loading="pwdChanging" @click="handleChangePassword">
                    修改管理密码
                  </NButton>
                </div>
              </NCard>
            </div>
          </NTabPane>
        </NTabs>
      </NCard>
    </NSpin>
  </div>
</template>

<style scoped>
.settings-page {
  min-width: 0;
}

.settings-tabs-card {
  min-width: 0;
  overflow: hidden;
}

.settings-tabs :deep(.n-tabs-nav) {
  padding: 6px 20px 0;
}

.settings-tabs :deep(.settings-tab-pane) {
  padding: 20px;
}

.settings-tab-label {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.tab-dirty-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: #f59e0b;
  display: inline-block;
  flex-shrink: 0;
}

.settings-stack {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.settings-card {
  min-width: 0;
}

.settings-body-card :deep(.n-card__content) {
  padding: 20px;
}

.settings-card-header-row {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 16px;
}

.settings-card-title {
  margin: 0;
  color: var(--text-primary);
  font-size: 16px;
  font-weight: 700;
  line-height: 1.3;
}

.settings-card-desc {
  margin: 4px 0 0;
  color: var(--text-color-secondary);
  font-size: 12.5px;
  line-height: 1.5;
}

.section-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  margin-top: 18px;
  padding-top: 14px;
  border-top: 1px solid var(--border-color-soft);
}

.settings-grid {
  display: flex;
  flex-wrap: wrap;
  gap: 16px 28px;
  align-items: end;
}

.settings-grid :deep(.n-form-item) {
  margin-bottom: 0;
}

.settings-grid :deep(.n-input-number) {
  width: 168px;
  max-width: 100%;
}

.settings-grid :deep(.n-select) {
  width: 220px;
  max-width: 100%;
}

/* AI 助手目标筛选与宽选择器 */
.ai-assistant-panel {
  display: flex;
  flex-direction: column;
  gap: 14px;
  max-width: 640px;
}

.ai-target-filter-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}

.ai-target-group-select {
  width: 260px;
  max-width: 100%;
}

.ai-target-field,
.ai-effort-field {
  margin-bottom: 0;
}

.ai-target-select-wrap {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.ai-target-field :deep(.n-select) {
  width: 100%;
  max-width: 600px;
}

.ai-effort-field :deep(.n-select) {
  width: 100%;
  max-width: 320px;
}

.ai-target-status-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  font-size: 12.5px;
  color: var(--text-color-secondary);
}

.ai-target-status-text {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  word-break: break-all;
}

.ai-target-stale-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--status-warning-bg);
  color: var(--status-warning-text);
  font-size: 12.5px;
}

/* OAuth 总开关与巡检组 */
.oauth-master-row {
  margin-bottom: 14px;
  padding-bottom: 12px;
  border-bottom: 1px solid var(--border-color-soft);
}

.oauth-inspection-row {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  gap: 16px 28px;
}

.oauth-inspection-row .oauth-field {
  width: 168px;
}

.oauth-inspection-row :deep(.n-input-number) {
  width: 100%;
}

.oauth-inspection-row :deep(.n-form-item-label) {
  white-space: nowrap;
}

.oauth-switch-pair {
  display: flex;
  flex-wrap: wrap;
  gap: 24px;
  align-items: center;
  min-height: 34px;
}

.compact-row {
  margin-top: 14px;
}

.form-label-tip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
}

.settings-switch-inline,
.switch-line {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  min-height: 34px;
  color: var(--text-primary);
}

.settings-muted-text {
  min-height: 34px;
  display: flex;
  align-items: center;
  color: var(--text-color-secondary);
  font-size: 13px;
}

.tip-icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 16px;
  height: 16px;
  border: 1.5px solid #6c757d;
  border-radius: 50%;
  color: #6c757d;
  font-size: 11px;
  font-weight: 700;
  line-height: 1;
  cursor: help;
  flex-shrink: 0;
}

.switch-stack {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.developer-tab-switch-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 24px;
}

.danger-title {
  color: #dc3545;
  margin-bottom: 8px;
}

.danger-card {
  border-color: rgba(220, 38, 38, 0.45);
}

.danger-copy {
  margin: 0 0 14px;
  color: var(--text-color-secondary);
}

.clear-logs-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(200px, 240px));
  gap: 16px;
  margin-bottom: 14px;
}

.danger-field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
  color: var(--text-color-secondary);
  font-size: 13px;
}

.danger-time-input {
  height: 34px;
  width: 100%;
  min-width: 0;
  padding: 0 10px;
  border: 1px solid var(--border-color-global);
  border-radius: 4px;
  background: var(--bg-card);
  color: var(--text-primary);
}

.danger-actions {
  flex-wrap: wrap;
}

[data-theme='dark'] .tip-icon {
  color: rgba(255, 255, 255, 0.55);
  border-color: rgba(255, 255, 255, 0.55);
}

.settings-switch-column {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.stability-alert {
  margin-bottom: 16px;
}

@media (max-width: 640px) {
  .settings-tabs :deep(.n-tabs-nav) {
    padding: 4px 12px 0;
  }

  .settings-tabs :deep(.settings-tab-pane) {
    padding: 14px;
  }

  .settings-grid :deep(.n-form-item) {
    width: 100%;
  }

  .clear-logs-grid {
    grid-template-columns: 1fr;
  }

  .oauth-inspection-row .oauth-field {
    width: 100%;
  }
}
</style>
