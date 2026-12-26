<script setup lang="ts">
import { usePine } from '@/composables/usePine'

import { computed, onMounted, onScopeDispose, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NCard, NForm, NFormItem, NInput, NInputNumber, NSwitch, NButton, NSpace,
  NPopconfirm, NTooltip, NSpin, NSelect, NAlert, NTag, NTabs, NTabPane, useMessage
} from 'naive-ui'
import type { SelectOption } from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import * as systemApi from '@/api/system'
import type { SystemSettings, TlsMode, TlsSettings, TlsStatus } from '@/api/system'
import { getChatTargets, type ChatModelTarget } from '@/api/chat'
import { validateSystemSettingsNumbers } from './systemSettingsState'
import { useAuthStore } from '@/stores/auth'
import { useCurrency } from '@/composables/useCurrency'
import { httpGet, httpPost } from '@/api/http'

const pine = usePine()

type SettingsTab = 'general' | 'proxy' | 'detection' | 'developer' | 'security' | 'logs'

const VALID_TABS: SettingsTab[] = ['general', 'proxy', 'detection', 'developer', 'security', 'logs']

const route = useRoute()
const router = useRouter()
const message = useMessage()
const auth = useAuthStore()
const { currency, setCurrencyDisplay } = useCurrency()

function resolveTabFromRoute(): SettingsTab {
  const fromQuery = typeof route.query.tab === 'string' ? route.query.tab.trim().toLowerCase() : ''
  const fromHash = route.hash.replace(/^#/, '').trim().toLowerCase()
  const candidate = fromQuery || fromHash
  return (VALID_TABS.includes(candidate as SettingsTab) ? candidate : 'general') as SettingsTab
}

const activeTab = ref<SettingsTab>(resolveTabFromRoute())

function handleTabChange(value: string): void {
  const nextTab: SettingsTab = VALID_TABS.includes(value as SettingsTab) ? (value as SettingsTab) : 'general'
  activeTab.value = nextTab
  const nextHash = `#${nextTab}`
  if (route.hash !== nextHash) {
    void router.replace({ hash: nextHash })
  }
}

watch(() => [route.hash, route.query.tab], () => {
  activeTab.value = resolveTabFromRoute()
})

const currencyOptions: SelectOption[] = [
  { label: '美元（$）', value: 'USD' },
  { label: '人民币（¥）', value: 'CNY' }
]
const loading = ref(false)
const saving = ref(false)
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
let initialStabilitySnapshot = ''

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
    initialStabilitySnapshot = stabilitySnapshot(snapshot)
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
    if (stabilitySnapshot(latest) !== initialStabilitySnapshot) {
      throw new Error('稳定性设置已在其他页面修改，当前输入已保留。请先记录需要保留的修改，重新加载后再保存')
    }
    await httpPost('/api/admin/gateway-enhancements', { ...latest, ...stability })
    initialStabilitySnapshot = stabilitySnapshot(stability)
    message.success('稳定性设置已保存')
  } catch (e) {
    stabilityError.value = e instanceof Error ? e.message : '稳定性设置保存失败，请重试'
  } finally {
    stabilitySaving.value = false
  }
}

// Guid.Empty 形式：清除「默认 AI 站点/模型」时提交该值（后端 null 语义是保持现值，不能用于清除）。
const EMPTY_GUID = '00000000-0000-0000-0000-000000000000'

const aiTargets = ref<ChatModelTarget[]>([])
const aiTargetsLoading = ref(false)

const aiTargetOptions = computed<SelectOption[]>(() => {
  const seen = new Set<string>()
  const options: SelectOption[] = []
  for (const target of aiTargets.value) {
    if (seen.has(target.mappingId)) continue
    seen.add(target.mappingId)
    const siteName = target.siteName?.trim() || '未命名站点'
    const modelLabel = target.modelDisplayName?.trim() || target.siteModelName?.trim() || '未知模型'
    options.push({ label: `${siteName} / ${modelLabel}`, value: target.mappingId })
  }
  return options
})

async function loadAiTargets(): Promise<void> {
  aiTargetsLoading.value = true
  try {
    aiTargets.value = await getChatTargets()
  } catch {
    // 目标列表加载失败不阻塞设置页其余功能，仅下拉为空。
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
  responsesUnknownItemPolicy: 'warn',
  defaultAiTargetMappingId: null,
  lastUsageLogPrunedAt: null,
  lastUsageLogPrunedCount: 0
})

async function loadSettings(): Promise<void> {
  loading.value = true
  try {
    const s = await systemApi.getSystemSettings()
    Object.assign(form, s)
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    loading.value = false
  }
}

async function handleSave(): Promise<void> {
  const validationError = validateSystemSettingsNumbers(form)
  if (validationError) {
    message.warning(validationError)
    return
  }

  saving.value = true
  try {
    // 清除选择时提交 Guid.Empty（后端把 Guid.Empty 解释为清除；null 表示保持现值）。
    await systemApi.updateSystemSettings({
      ...form,
      defaultAiTargetMappingId: form.defaultAiTargetMappingId || EMPTY_GUID
    })
    // 立即刷新登录态里的功能开关快照（含调试工具分页可用性），
    // 否则导航回调试工具时仍按旧状态渲染，出现"Tab 可见但 API 404"的不一致。
    await auth.fetchStatus()
    message.success('设置已保存')
  } finally {
    saving.value = false
  }
}

async function handleClearFilteredLogs(): Promise<void> {
  const result = await systemApi.clearUsageLogs(false, {
    source: clearLogsForm.source || undefined,
    startTime: clearLogsForm.startTime ? new Date(clearLogsForm.startTime).toISOString() : undefined,
    endTime: clearLogsForm.endTime ? new Date(clearLogsForm.endTime).toISOString() : undefined
  })
  message.success(`已清空 ${result.deletedCount} 条日志`)
  await loadSettings()
}

async function handleClearAllLogs(): Promise<void> {
  const result = await systemApi.clearUsageLogs(true)
  message.success(`已清空 ${result.deletedCount} 条日志`)
  await loadSettings()
}

const tlsLoading = ref(false)
const tlsSaving = ref(false)
const tlsReloading = ref(false)
const tlsStatus = ref<TlsStatus | null>(null)
const tlsForm = reactive<TlsSettings>({
  mode: 'http',
  domains: '',
  strictDomain: false,
  certFile: '',
  keyFile: ''
})
const tlsModeOptions: SelectOption[] = [
  { label: '仅 HTTP（默认，固定端口明文）', value: 'http' },
  { label: '仅 HTTPS（强制 HTTPS，同端口切换，不与 HTTP 并存）', value: 'https' }
]
const tlsEnabledMode = computed(() => tlsForm.mode === 'https')

function parsePrimaryDomainInput(raw: string): string {
  const parts = raw.split(/[,;\s]+/).map(s => s.trim().toLowerCase()).filter(Boolean)
  for (let p of parts) {
    p = p.replace(/^https?:\/\//, '').split('/')[0] ?? ''
    if (p.includes(':') && !p.startsWith('[')) {
      p = p.split(':')[0] ?? ''
    }
    p = p.replace(/^\[|\]$/g, '').replace(/^\.+|\.+$/g, '')
    if (p && !p.startsWith('*.')) return p
  }
  return ''
}

function buildEntryOrigin(scheme: TlsMode, host: string, port: number): string {
  const cleanHost = host.trim().toLowerCase().replace(/^\[|\]$/g, '')
  if (!cleanHost) return ''
  const formattedHost = cleanHost.includes(':') ? `[${cleanHost}]` : cleanHost
  if (!port || (scheme === 'http' && port === 80) || (scheme === 'https' && port === 443)) {
    return `${scheme}://${formattedHost}`
  }
  return `${scheme}://${formattedHost}:${port}`
}

const tlsFixedPort = computed<number>(() => {
  if (tlsStatus.value?.listenPort && tlsStatus.value.listenPort > 0) {
    return tlsStatus.value.listenPort
  }
  const p = Number(window.location.port)
  if (p > 0) return p
  return window.location.protocol === 'https:' ? 443 : 80
})

const tlsPreviewEntryUrl = computed<string>(() => {
  const primary = parsePrimaryDomainInput(tlsForm.domains)
  const targetHost = primary || window.location.hostname
  return buildEntryOrigin(tlsForm.mode, targetHost, tlsFixedPort.value)
})

const tlsEntryWillChange = computed<boolean>(() => {
  if (!tlsPreviewEntryUrl.value) return false
  return tlsPreviewEntryUrl.value !== window.location.origin
})

function formatTlsTime(iso?: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

function applyTlsStatus(status: TlsStatus): void {
  tlsStatus.value = status
  tlsForm.mode = status.settings.mode === 'https' ? 'https' : 'http'
  tlsForm.domains = status.settings.domains || ''
  tlsForm.strictDomain = !!status.settings.strictDomain
  tlsForm.certFile = status.settings.certFile || ''
  tlsForm.keyFile = status.settings.keyFile || ''
}

async function loadTlsStatus(): Promise<void> {
  tlsLoading.value = true
  try {
    applyTlsStatus(await systemApi.getTlsStatus())
  } catch {
    // 非阻塞：旧版本或未启用 TLS 模块时静默跳过。
  } finally {
    tlsLoading.value = false
  }
}

async function handleSaveTls(): Promise<void> {
  if (tlsForm.mode === 'https') {
    if (!tlsForm.certFile.trim() || !tlsForm.keyFile.trim()) {
      message.warning('启用 HTTPS 时必须填写证书文件路径和私钥文件路径')
      return
    }
  }
  if (tlsForm.strictDomain && !tlsForm.domains.trim()) {
    message.warning('开启「仅允许绑定域名访问」前，请先填写至少一个绑定域名')
    return
  }
  tlsSaving.value = true
  try {
    const updated = await systemApi.updateTlsSettings({
      mode: tlsForm.mode,
      domains: tlsForm.domains.trim(),
      strictDomain: tlsForm.strictDomain,
      certFile: tlsForm.certFile.trim(),
      keyFile: tlsForm.keyFile.trim()
    })
    applyTlsStatus(updated)
    const nextOrigin = updated.entryUrl || tlsPreviewEntryUrl.value
    if (nextOrigin && nextOrigin !== window.location.origin) {
      message.success(`配置已生效，即将自动跳转至新入口地址：${nextOrigin}`)
      window.setTimeout(() => {
        window.location.replace(`${nextOrigin}${window.location.pathname}${window.location.hash}`)
      }, 900)
      return
    }
    message.success('协议与域名配置已生效')
  } catch (e) {
    message.error((e as Error).message || 'HTTPS 配置保存失败（已自动回滚原配置）')
  } finally {
    tlsSaving.value = false
  }
}

async function handleReloadTlsCert(): Promise<void> {
  tlsReloading.value = true
  try {
    const updated = await systemApi.reloadTlsCert()
    applyTlsStatus(updated)
    message.success('证书已热重载生效')
  } catch (e) {
    message.error((e as Error).message || '证书重载失败')
  } finally {
    tlsReloading.value = false
  }
}

onMounted(() => {
  void loadSettings()
  void loadAiTargets()
  void loadStability()
  void loadTlsStatus()
})

const settingsMedia = window.matchMedia('(min-width: 1150px)')
const wideSettings = ref(settingsMedia.matches)
function syncSettingsLayout() { wideSettings.value = settingsMedia.matches }
settingsMedia.addEventListener('change', syncSettingsLayout)
onScopeDispose(() => settingsMedia.removeEventListener('change', syncSettingsLayout))
</script>

<template>
  <div class="page-container settings-page">
    <PageHeader title="系统设置" subtitle="按类别管理显示偏好、代理转发、检测与 OAuth、开发者开关、HTTPS 安全与日志维护" />
    <NSpin :show="loading">
      <NTabs v-model:value="activeTab" :placement="pine && wideSettings ? 'left' : 'top'" type="line" animated class="settings-tabs" @update:value="handleTabChange">
        <!-- 1. 常规与 AI -->
        <NTabPane name="general" tab="常规与 AI">
          <div class="settings-stack">
            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">显示设置</h5>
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
              <h5 class="settings-card-title">AI 助手</h5>
              <NForm label-placement="top">
                <div class="settings-grid">
                  <NFormItem class="ai-target-field">
                    <template #label><span class="form-label-tip">默认 AI 站点/模型<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>「请求头模板库」的 AI 查最新版、「模型价格」的 AI 查价格等功能通过该站点/模型发起查询。选项来自对话测试可用的站点模型，可输入关键字搜索。未配置时相关功能会提示先到这里选择。</NTooltip></span></template>
                    <NSelect
                      v-model:value="form.defaultAiTargetMappingId"
                      :options="aiTargetOptions"
                      :loading="aiTargetsLoading"
                      filterable
                      clearable
                      placeholder="-- 选择用于 AI 助手的站点 / 模型 --"
                    />
                  </NFormItem>
                </div>
              </NForm>
              <div class="tab-save-bar">
                <NButton type="primary" :loading="saving" @click="handleSave">保存系统设置</NButton>
              </div>
            </NCard>
          </div>
        </NTabPane>

        <!-- 2. 代理与稳定性 -->
        <NTabPane name="proxy" tab="代理与稳定性">
          <div class="settings-stack">
            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">代理转发与路由策略</h5>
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
              <div class="tab-save-bar">
                <NButton type="primary" :loading="saving" @click="handleSave">保存代理设置</NButton>
              </div>
            </NCard>

            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">稳定性增强</h5>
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
              <NSpace class="stability-actions">
                <NButton type="primary" secondary :loading="stabilitySaving" :disabled="!stabilityLoaded || stabilityLoading" @click="saveStability">保存稳定性设置</NButton>
                <NButton v-if="!stabilityLoaded" :loading="stabilityLoading" @click="loadStability">重新加载</NButton>
                <NPopconfirm v-else-if="stabilityError" @positive-click="loadStability">
                  <template #trigger><NButton :disabled="stabilitySaving || stabilityLoading">重新加载稳定性设置</NButton></template>
                  重新加载会用服务器上的最新设置替换当前未保存的输入，确认继续？
                </NPopconfirm>
              </NSpace>
            </NCard>
          </div>
        </NTabPane>

        <!-- 3. 检测与 OAuth -->
        <NTabPane name="detection" tab="检测与 OAuth">
          <div class="settings-stack">
            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">模型检测设置</h5>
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
            </NCard>

            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title form-label-tip">OAuth 功能与账号额度巡检<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>仅在 OAuth 账号功能总开关和自动巡检开启时生效。启用账号按常规周期检查；额度自动禁用账号独立按随机 40–60 分钟真实复查，手动、功能开关、上游禁用和冷却中的账号不参与此恢复复查。</NTooltip></h5>
              <div class="switch-stack compact-bottom">
                <label class="switch-line"><NSwitch v-model:value="form.oauthFeaturesEnabled" /><span class="form-label-tip">启用 OAuth 账号功能<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>总开关，控制 OAuth 账号、凭证导入、额度与巡检功能。</NTooltip></span></label>
              </div>
              <NForm label-placement="top">
                <div class="oauth-inspection-row">
                  <NFormItem>
                    <div class="oauth-switch-pair">
                      <label class="settings-switch-inline"><NSwitch v-model:value="form.oauthInspectionEnabled" :disabled="!form.oauthFeaturesEnabled" />启用自动巡检</label>
                      <label class="settings-switch-inline"><NSwitch v-model:value="form.oauthInspectionCacheEnabled" :disabled="!form.oauthFeaturesEnabled" /><span class="form-label-tip">启用巡检缓存<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后，常规巡检中未被使用的账号可命中近期缓存额度，减少上游请求；关闭（默认）后常规巡检真实刷新。额度自动禁用账号的随机恢复复查始终绕过缓存，失败后也重新随机等待 40–60 分钟。</NTooltip></span></label>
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
              <div class="tab-save-bar">
                <NButton type="primary" :loading="saving" @click="handleSave">保存检测与 OAuth 设置</NButton>
              </div>
            </NCard>
          </div>
        </NTabPane>

        <!-- 4. 开发者功能 -->
        <NTabPane name="developer" tab="开发者功能">
          <div class="settings-stack">
            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">开发者功能与子开关</h5>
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
              <div class="tab-save-bar">
                <NButton type="primary" :loading="saving" @click="handleSave">保存开发者设置</NButton>
              </div>
            </NCard>
          </div>
        </NTabPane>

        <!-- 5. 安全与 HTTPS -->
        <NTabPane name="security" tab="安全与 HTTPS">
          <div class="settings-stack">
            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">域名与 HTTPS 证书（单端口内置 TLS，无需 Nginx）</h5>
              <NSpin :show="tlsLoading">
                <div v-if="tlsStatus" class="tls-status-bar">
                  <NTag :type="tlsStatus.httpsListening ? 'success' : 'default'" size="small">
                    {{ tlsStatus.httpsListening ? `当前协议：HTTPS（固定端口 :${tlsFixedPort}）` : `当前协议：HTTP（固定端口 :${tlsFixedPort}）` }}
                  </NTag>
                  <NTag v-if="tlsStatus.entryUrl" type="info" size="small">
                    当前入口：{{ tlsStatus.entryUrl }}
                  </NTag>
                  <template v-if="tlsStatus.cert.loaded">
                    <NTag :type="tlsStatus.cert.daysRemaining <= 14 ? 'warning' : 'success'" size="small">
                      证书剩余 {{ tlsStatus.cert.daysRemaining }} 天（至 {{ formatTlsTime(tlsStatus.cert.notAfter) }}）
                    </NTag>
                    <span class="settings-muted-text">
                      域名：{{ tlsStatus.cert.dnsNames?.length ? tlsStatus.cert.dnsNames.join(', ') : (tlsStatus.cert.subject || '-') }}
                      · 最近加载：{{ formatTlsTime(tlsStatus.cert.loadedAt) }}
                    </span>
                  </template>
                </div>
                <NAlert v-if="tlsStatus?.cert.lastError" type="warning" class="stability-alert">
                  上次证书加载异常：{{ tlsStatus.cert.lastError }}（若此前已加载有效证书，服务会自动继续使用旧证书不中断）
                </NAlert>
                <NAlert v-if="tlsEntryWillChange" type="info" class="stability-alert">
                  <strong>保存后面板与 API 入口地址将同步变更为：<code>{{ tlsPreviewEntryUrl }}</code></strong>
                  <div style="margin-top: 4px">
                    由于服务端口（<code>:{{ tlsFixedPort }}</code>）在启动时固定，HTTP 与 HTTPS 二选一不并存。保存生效后原入口将立即停用，页面会自动跳转至新地址（需在新地址重新登录一次）；如切换至新域名或 HTTPS，请提前确认域名 DNS 已解析到本机。
                  </div>
                </NAlert>
                <NForm label-placement="top" :disabled="tlsSaving || tlsReloading">
                  <div class="settings-grid">
                    <NFormItem>
                      <template #label><span class="form-label-tip">访问协议模式（二选一）<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>监听端口在启动时固定（当前 :{{ tlsFixedPort }}），HTTP 与 HTTPS 互斥不可并存。切换为 HTTPS 后原 HTTP 入口停用并自动下发 HSTS；证书校验失败时会自动回滚，不会弄断当前访问。</NTooltip></span></template>
                      <NSelect v-model:value="tlsForm.mode" :options="tlsModeOptions" style="width: 340px" />
                    </NFormItem>
                    <NFormItem>
                      <template #label><span class="form-label-tip">绑定域名<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>支持多个域名（逗号或换行分隔），例如 ai.example.com, *.example.com。首个非通配域名会作为面板与 API 入口域名；填好后可开启右侧「仅允许绑定域名访问」屏蔽直接扫 IP 请求。</NTooltip></span></template>
                      <NInput v-model:value="tlsForm.domains" placeholder="例如：ai.example.com（多个用逗号分隔，留空沿用当前主机）" style="width: 360px" />
                    </NFormItem>
                    <NFormItem label="域名访问限制">
                      <label class="settings-switch-inline">
                        <NSwitch v-model:value="tlsForm.strictDomain" :disabled="!tlsForm.domains.trim()" />
                        <span class="form-label-tip">仅允许绑定域名访问<NTooltip trigger="hover"><template #trigger><span class="tip-icon">?</span></template>开启后，非绑定域名或直接扫公网 IP 的请求会直接返回 421 Misdirected Request（本机 127.0.0.1 /health 健康检查豁免）。</NTooltip></span>
                      </label>
                    </NFormItem>
                  </div>
                  <div v-if="tlsEnabledMode" class="settings-grid compact-row">
                    <NFormItem label="证书文件路径（PEM / fullchain.pem）">
                      <NInput v-model:value="tlsForm.certFile" placeholder="/etc/letsencrypt/live/example.com/fullchain.pem" style="width: 380px" />
                    </NFormItem>
                    <NFormItem label="私钥文件路径（PEM / privkey.pem）">
                      <NInput v-model:value="tlsForm.keyFile" placeholder="/etc/letsencrypt/live/example.com/privkey.pem" style="width: 380px" />
                    </NFormItem>
                  </div>
                </NForm>
                <p class="tls-hint-text">
                  证书热重载：服务每 60 秒自动轮询证书与私钥文件内容（支持 certbot / acme.sh 软链接更新）并在内存中零停机切换；若需续期后秒级生效，可在续期 deploy-hook 中执行 <code>pkill -HUP aitool-server</code>，或点击下方「立即重载证书」。若误配导致无法访问，可删除数据库同目录下的 <code>server-tls.json</code> 后重启恢复 HTTP。
                </p>
                <NSpace class="stability-actions">
                  <NPopconfirm v-if="tlsEntryWillChange" @positive-click="handleSaveTls">
                    <template #trigger>
                      <NButton type="primary" secondary :loading="tlsSaving" :disabled="tlsReloading">保存并切换入口地址</NButton>
                    </template>
                    确认切换至 {{ tlsPreviewEntryUrl }} 吗？原入口将立即停用，页面会自动跳转到新地址。
                  </NPopconfirm>
                  <NButton v-else type="primary" secondary :loading="tlsSaving" :disabled="tlsReloading" @click="handleSaveTls">保存并立即生效</NButton>
                  <NButton v-if="tlsEnabledMode" :loading="tlsReloading" :disabled="tlsSaving" @click="handleReloadTlsCert">立即重载证书</NButton>
                </NSpace>
              </NSpin>
            </NCard>

            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">安全与密码</h5>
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
                  <NFormItem label=" ">
                    <NButton type="primary" secondary :loading="pwdChanging" @click="handleChangePassword">修改管理密码</NButton>
                  </NFormItem>
                </div>
              </NForm>
            </NCard>
          </div>
        </NTabPane>

        <!-- 6. 日志与维护 -->
        <NTabPane name="logs" tab="日志与维护">
          <div class="settings-stack">
            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">日志保留策略</h5>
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
              <div class="tab-save-bar">
                <NButton type="primary" :loading="saving" @click="handleSave">保存日志设置</NButton>
              </div>
            </NCard>

            <NCard class="settings-card settings-body-card danger-card">
              <h5 class="settings-card-title danger-title">危险操作：清理使用日志</h5>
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
      </NTabs>
    </NSpin>
  </div>
</template>

<style scoped>
.settings-page {
  min-width: 0;
}

.settings-tabs :deep(.n-tabs-nav) {
  margin-bottom: 16px;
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

.settings-card-title {
  margin: 0 0 16px;
  color: var(--text-primary);
  font-size: 16px;
  font-weight: 700;
  line-height: 1.2;
}

.settings-grid {
  display: flex;
  flex-wrap: wrap;
  gap: 16px 32px;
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

.ai-target-field :deep(.n-select) {
  width: 360px;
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
  margin-top: 12px;
}

.compact-bottom {
  margin-bottom: 12px;
}

.tab-save-bar {
  margin-top: 18px;
  display: flex;
  align-items: center;
  gap: 12px;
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
  border: 1.5px solid var(--text-color-secondary);
  border-radius: 50%;
  color: var(--text-color-secondary);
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
  gap: 4px 24px;
}

.danger-title {
  color: var(--status-danger-text);
}

.danger-card {
  border-color: rgba(220, 38, 38, 0.45);
}

.danger-copy {
  margin: 0 0 12px;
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

@media (max-width: 640px) {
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

.settings-switch-column {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.stability-alert {
  margin-bottom: 16px;
}

.stability-actions {
  margin-top: 16px;
}

.tls-status-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-bottom: 14px;
}

.tls-hint-text {
  margin: 12px 0 0;
  color: var(--text-color-secondary);
  font-size: 12.5px;
  line-height: 1.6;
}

.tls-hint-text code {
  padding: 1px 5px;
  border-radius: 4px;
  background: var(--bg-soft, rgba(128, 128, 128, 0.12));
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
}
</style>
