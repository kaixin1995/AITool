<script setup lang="ts">
import { usePine } from '@/composables/usePine'

import { computed, onMounted, onScopeDispose, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NCard, NForm, NFormItem, NInput, NInputNumber, NSwitch, NButton, NSpace,
  NPopconfirm, NTooltip, NSpin, NSelect, NAlert, NTag, NTabs, NTabPane, NCheckbox, useMessage
} from 'naive-ui'
import type { SelectOption } from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import * as systemApi from '@/api/system'
import type { SystemSettings, TlsMode, TlsSettings, TlsStatus } from '@/api/system'
import * as zerogateApi from '@/api/zerogate'
import type { ZeroGateConnectionTestResult, ZeroGateStatus } from '@/api/zerogate'
import * as clientSyncApi from '@/api/clientSync'
import type { ClientSyncAuditLog, ClientSyncClient } from '@/api/clientSync'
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

// ---- ZeroGate OIDC 与高危审批配置 ----
const zgLoading = ref(false)
const zgSaving = ref(false)
const zgTesting = ref(false)
const zgSyncingOffline = ref(false)
const zgStatus = ref<ZeroGateStatus | null>(null)
const zgTestResult = ref<ZeroGateConnectionTestResult | null>(null)
const zgTestError = ref('')
const zgForm = reactive({
  issuerUrl: '',
  clientId: '',
  clientSecret: '',
  clearClientSecret: false,
  oidcEnabled: false,
  oidcAutoRedirect: false,
  allowLocalLogin: true,
  oidcScopes: 'openid profile email groups',
  allowedGroupsText: '',
  redirectUri: '',
  approvalEnabled: false,
  approvalChannel: 'auto',
  approvalTtlSeconds: 180,
  approvalActions: {} as Record<string, boolean>
})

const zgChannelOptions: SelectOption[] = [
  { label: '自动（遵循 ZeroGate 默认通道）', value: 'auto' },
  { label: '飞书卡片（feishu）', value: 'feishu' },
  { label: 'Telegram（telegram）', value: 'telegram' },
  { label: 'Gotify（gotify）', value: 'gotify' },
  { label: '仅 ZeroGate 手机端 / PWA（pwa）', value: 'pwa' },
  { label: '全通道同时推送（all）', value: 'all' }
]

const zgSuggestedRedirectUri = computed(() => {
  if (zgStatus.value?.suggestedRedirectUri) {
    return zgStatus.value.suggestedRedirectUri
  }
  return `${window.location.origin}/api/auth/oidc/callback`
})

function applyZeroGateStatus(status: ZeroGateStatus): void {
  zgStatus.value = status
  const s = status.settings
  zgForm.issuerUrl = s.issuerUrl || ''
  zgForm.clientId = s.clientId || ''
  zgForm.clientSecret = ''
  zgForm.clearClientSecret = false
  zgForm.oidcEnabled = !!s.oidcEnabled
  zgForm.oidcAutoRedirect = !!s.oidcAutoRedirect
  zgForm.allowLocalLogin = s.allowLocalLogin !== false
  zgForm.oidcScopes = s.oidcScopes || 'openid profile email groups'
  zgForm.allowedGroupsText = (s.allowedGroups || []).join(', ')
  zgForm.redirectUri = s.redirectUri || ''
  zgForm.approvalEnabled = !!s.approvalEnabled
  zgForm.approvalChannel = s.approvalChannel || 'auto'
  zgForm.approvalTtlSeconds = s.approvalTtlSeconds || 180
  const nextActions: Record<string, boolean> = {}
  for (const act of status.actionCatalog || []) {
    nextActions[act.key] = s.approvalActions?.[act.key] ?? act.defaultEnabled
  }
  zgForm.approvalActions = nextActions
}

async function loadZeroGateStatus(): Promise<void> {
  zgLoading.value = true
  try {
    applyZeroGateStatus(await zerogateApi.getZeroGateStatus())
  } catch {
    // 非阻塞：旧后端或未启用模块时静默跳过。
  } finally {
    zgLoading.value = false
  }
}

function parseGroupInput(raw: string): string[] {
  return raw
    .split(/[,;\n\r]+/)
    .map(s => s.trim())
    .filter(Boolean)
}

async function handleCopyRedirectUri(): Promise<void> {
  const value = zgForm.redirectUri.trim() || zgSuggestedRedirectUri.value
  try {
    await navigator.clipboard.writeText(value)
    message.success('已复制 OIDC 回调地址')
  } catch {
    message.warning(`请手动复制：${value}`)
  }
}

async function handleTestZeroGate(): Promise<void> {
  if (!zgForm.issuerUrl.trim()) {
    message.warning('请先填写 ZeroGate 地址 (Issuer URL)')
    return
  }
  zgTesting.value = true
  zgTestError.value = ''
  zgTestResult.value = null
  try {
    const res = await zerogateApi.testZeroGateConnection({
      issuerUrl: zgForm.issuerUrl.trim(),
      clientId: zgForm.clientId.trim() || undefined,
      clientSecret: zgForm.clientSecret.trim() || undefined
    })
    zgTestResult.value = res
    if (res.credentialsChecked && !res.credentialsValid) {
      message.warning(res.message)
    } else {
      message.success(res.message)
    }
  } catch (e) {
    zgTestError.value = (e as Error).message || '测试连接失败'
  } finally {
    zgTesting.value = false
  }
}

async function handleSyncZeroGateOfflineTrust(): Promise<void> {
  zgSyncingOffline.value = true
  try {
    const st = await zerogateApi.syncZeroGateOfflineTrust()
    if (zgStatus.value) {
      zgStatus.value = { ...zgStatus.value, offlineTrust: st }
    }
    await auth.fetchStatus().catch(() => {})
    if (!st.enabled) {
      message.warning('ZeroGate 侧该应用未开启离线信任包（offlineTrustDays = 0）')
    } else if (st.ready) {
      message.success(`已同步离线信任包（${st.deviceCount} 台硬件指纹设备可用）`)
    } else {
      message.warning('已同步离线信任包，但暂无符合分组策略的硬件指纹设备')
    }
  } catch (e) {
    message.error((e as Error).message || '同步离线信任包失败')
  } finally {
    zgSyncingOffline.value = false
  }
}

function formatOfflineTime(iso?: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString()
}

function applyDefaultApprovalActions(): void {
  const catalog = zgStatus.value?.actionCatalog || []
  const next: Record<string, boolean> = {}
  for (const act of catalog) {
    next[act.key] = act.defaultEnabled
  }
  zgForm.approvalActions = next
}

async function handleSaveZeroGate(): Promise<void> {
  const needCreds = zgForm.oidcEnabled || zgForm.approvalEnabled
  const hasSecretAfterSave = !zgForm.clearClientSecret && (!!zgForm.clientSecret.trim() || !!zgStatus.value?.settings.hasClientSecret)
  if (needCreds) {
    if (!zgForm.issuerUrl.trim()) {
      message.warning('启用 ZeroGate 功能时必须填写 ZeroGate 地址')
      return
    }
    if (!zgForm.clientId.trim()) {
      message.warning('启用 ZeroGate 功能时必须填写 Client ID')
      return
    }
    if (!hasSecretAfterSave) {
      message.warning('启用 ZeroGate 功能时必须填写 Client Secret')
      return
    }
  }
  zgSaving.value = true
  try {
    const updated = await zerogateApi.updateZeroGateSettings({
      issuerUrl: zgForm.issuerUrl.trim(),
      clientId: zgForm.clientId.trim(),
      ...(zgForm.clientSecret.trim() ? { clientSecret: zgForm.clientSecret.trim() } : {}),
      clearClientSecret: zgForm.clearClientSecret,
      oidcEnabled: zgForm.oidcEnabled,
      oidcAutoRedirect: zgForm.oidcAutoRedirect,
      allowLocalLogin: zgForm.allowLocalLogin,
      oidcScopes: zgForm.oidcScopes.trim() || 'openid profile email groups',
      allowedGroups: parseGroupInput(zgForm.allowedGroupsText),
      redirectUri: zgForm.redirectUri.trim(),
      approvalEnabled: zgForm.approvalEnabled,
      approvalChannel: zgForm.approvalChannel,
      approvalTtlSeconds: zgForm.approvalTtlSeconds || 180,
      approvalActions: { ...zgForm.approvalActions }
    })
    applyZeroGateStatus(updated)
    await auth.fetchStatus().catch(() => {})
    message.success('ZeroGate 配置已保存')
  } catch (e) {
    message.error((e as Error).message || 'ZeroGate 配置保存失败')
  } finally {
    zgSaving.value = false
  }
}

// ---- 桌面端安全同步令牌（AIToolManager 联动） ----
const syncLoading = ref(false)
const syncBusy = ref(false)
const syncClients = ref<ClientSyncClient[]>([])
const syncAudits = ref<ClientSyncAuditLog[]>([])
const syncAllScopes = ref<string[]>([
  'codex:read',
  'codex:lease',
  'codex:report',
  'codex:usage',
  'google:read',
  'google:lease',
  'google:report',
  'google:usage'
])
const syncIssuedToken = ref<{ clientName: string; token: string } | null>(null)
const syncForm = reactive({
  name: 'AIToolManager',
  scopes: ['codex:read', 'codex:lease', 'codex:report', 'codex:usage', 'google:read', 'google:lease', 'google:report', 'google:usage'] as string[],
  allowedCidrsText: ''
})

const syncScopeLabels: Record<string, string> = {
  'codex:read': 'Codex 账号与额度只读',
  'codex:lease': 'Codex 凭据租约下发',
  'codex:report': 'Codex 本地轮换回推',
  'codex:usage': 'Codex 调用日志回传',
  'google:read': 'Antigravity 账号与额度只读',
  'google:lease': 'Antigravity 凭据与指纹租约',
  'google:report': 'Antigravity 老号指纹绑定',
  'google:usage': 'Antigravity 调用日志回传'
}

async function loadClientSync(): Promise<void> {
  syncLoading.value = true
  try {
    const [listRes, audits] = await Promise.all([
      clientSyncApi.listClientSyncClients(),
      clientSyncApi.listClientSyncAudits(30)
    ])
    syncClients.value = listRes.items || []
    if (listRes.allScopes?.length) syncAllScopes.value = listRes.allScopes
    syncAudits.value = audits || []
  } catch {
    // 非阻塞加载
  } finally {
    syncLoading.value = false
  }
}

function toggleSyncFormScope(scope: string, checked: boolean): void {
  const set = new Set(syncForm.scopes)
  if (checked) set.add(scope)
  else set.delete(scope)
  syncForm.scopes = Array.from(set)
}

async function handleCreateSyncClient(): Promise<void> {
  if (!syncForm.name.trim()) {
    message.warning('请输入客户端名称')
    return
  }
  if (!syncForm.scopes.length) {
    message.warning('请至少勾选一个权限范围')
    return
  }
  syncBusy.value = true
  try {
    const issued = await clientSyncApi.createClientSyncClient({
      name: syncForm.name.trim(),
      scopes: [...syncForm.scopes],
      allowedCidrs: parseGroupInput(syncForm.allowedCidrsText)
    })
    syncIssuedToken.value = { clientName: issued.client.name, token: issued.token }
    syncForm.allowedCidrsText = ''
    await loadClientSync()
    message.success('已签发同步令牌，请立即复制保存（此后不再明文展示）')
  } catch (e) {
    message.error((e as Error).message || '签发同步令牌失败')
  } finally {
    syncBusy.value = false
  }
}

function hasMissingSyncScopes(item: ClientSyncClient): boolean {
  const owned = new Set(item.scopes)
  return syncAllScopes.value.some((sc) => !owned.has(sc))
}

async function handleGrantAllSyncScopes(item: ClientSyncClient): Promise<void> {
  syncBusy.value = true
  try {
    await clientSyncApi.updateClientSyncClient(item.id, {
      name: item.name,
      scopes: [...syncAllScopes.value],
      allowedCidrs: item.allowedCidrs,
      isEnabled: item.isEnabled,
      expiresAt: item.expiresAt
    })
    await loadClientSync()
    message.success(`已为「${item.name}」补齐全部同步权限（无需更换令牌）`)
  } catch (e) {
    message.error((e as Error).message || '补齐权限失败')
  } finally {
    syncBusy.value = false
  }
}

async function handleToggleSyncClient(item: ClientSyncClient): Promise<void> {
  syncBusy.value = true
  try {
    await clientSyncApi.updateClientSyncClient(item.id, {
      name: item.name,
      scopes: item.scopes,
      allowedCidrs: item.allowedCidrs,
      isEnabled: !item.isEnabled,
      expiresAt: item.expiresAt
    })
    await loadClientSync()
    message.success(item.isEnabled ? '已停用该同步令牌' : '已重新启用该同步令牌')
  } catch (e) {
    message.error((e as Error).message || '操作失败')
  } finally {
    syncBusy.value = false
  }
}

async function handleRotateSyncClient(item: ClientSyncClient): Promise<void> {
  syncBusy.value = true
  try {
    const issued = await clientSyncApi.rotateClientSyncClient(item.id)
    syncIssuedToken.value = { clientName: issued.client.name, token: issued.token }
    await loadClientSync()
    message.success('同步令牌已轮换，旧令牌已立即失效')
  } catch (e) {
    message.error((e as Error).message || '轮换令牌失败')
  } finally {
    syncBusy.value = false
  }
}

async function handleDeleteSyncClient(item: ClientSyncClient): Promise<void> {
  syncBusy.value = true
  try {
    await clientSyncApi.deleteClientSyncClient(item.id)
    await loadClientSync()
    message.success('已删除同步客户端')
  } catch (e) {
    message.error((e as Error).message || '删除失败')
  } finally {
    syncBusy.value = false
  }
}

async function handleCopyIssuedSyncToken(): Promise<void> {
  if (!syncIssuedToken.value?.token) return
  try {
    await navigator.clipboard.writeText(syncIssuedToken.value.token)
    message.success('已复制同步令牌')
  } catch {
    message.warning('复制失败，请手动选中复制')
  }
}

onMounted(() => {
  void loadSettings()
  void loadAiTargets()
  void loadStability()
  void loadTlsStatus()
  void loadZeroGateStatus()
  void loadClientSync()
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
              <h5 class="settings-card-title">ZeroGate 零信任集成（OIDC 单点登录 &amp; 高危操作审批）</h5>
              <NSpin :show="zgLoading">
                <div v-if="zgStatus" class="tls-status-bar">
                  <NTag :type="zgStatus.oidcActive ? 'success' : 'default'" size="small">
                    OIDC 单点登录：{{ zgStatus.oidcActive ? '已生效' : '未启用' }}
                  </NTag>
                  <NTag :type="zgStatus.approvalActive ? 'success' : 'default'" size="small">
                    高危审批中心：{{ zgStatus.approvalActive ? '已生效' : '未启用' }}
                  </NTag>
                  <NTag :type="zgStatus.settings.hasClientSecret ? 'info' : 'warning'" size="small">
                    Client Secret：{{ zgStatus.settings.hasClientSecret ? 'Vault 已加密保存' : '未配置' }}
                  </NTag>
                  <NTag :type="zgStatus.offlineTrust?.ready ? 'success' : 'default'" size="small">
                    离线兜底：{{ zgStatus.offlineTrust?.ready ? `已就绪（${zgStatus.offlineTrust.deviceCount} 台设备）` : '未就绪' }}
                  </NTag>
                </div>

                <NAlert type="info" class="stability-alert" :show-icon="true">
                  在 ZeroGate 后台「接入应用」新建独立应用时，请将以下回调地址填入 <strong>Redirect URIs</strong>：
                  <div class="zg-redirect-copy-row">
                    <code>{{ zgForm.redirectUri.trim() || zgSuggestedRedirectUri }}</code>
                    <NButton size="tiny" secondary type="primary" @click="handleCopyRedirectUri">复制回调地址</NButton>
                  </div>
                </NAlert>

                <NAlert
                  v-if="zgTestResult"
                  :type="zgTestResult.credentialsChecked && !zgTestResult.credentialsValid ? 'warning' : 'success'"
                  class="stability-alert"
                  :show-icon="true"
                >
                  {{ zgTestResult.message }}（Issuer: {{ zgTestResult.issuer }}）
                </NAlert>
                <NAlert v-if="zgTestError" type="error" class="stability-alert" :show-icon="true">
                  {{ zgTestError }}
                </NAlert>

                <NForm label-placement="top" :disabled="zgSaving || zgTesting">
                  <div class="settings-grid">
                    <NFormItem label="ZeroGate 地址（Issuer URL）">
                      <NInput v-model:value="zgForm.issuerUrl" placeholder="https://auth.example.com" style="width: 280px" />
                    </NFormItem>
                    <NFormItem label="Client ID">
                      <NInput v-model:value="zgForm.clientId" placeholder="从 ZeroGate 接入应用复制" style="width: 260px" />
                    </NFormItem>
                    <NFormItem>
                      <template #label>
                        <span class="form-label-tip">
                          Client Secret
                          <NTooltip trigger="hover">
                            <template #trigger><span class="tip-icon">?</span></template>
                            仅在后端使用主密钥库（Vault）加密保存，绝不下发前端。已保存后留空即可保持不变；需要更换时直接填写新密钥并保存。
                          </NTooltip>
                        </span>
                      </template>
                      <NInput
                        v-model:value="zgForm.clientSecret"
                        type="password"
                        show-password-on="click"
                        :disabled="zgForm.clearClientSecret"
                        :placeholder="zgStatus?.settings.hasClientSecret ? '已加密保存（留空保持不变）' : '输入 ZeroGate Client Secret'"
                        style="width: 280px"
                      />
                    </NFormItem>
                    <NFormItem v-if="zgStatus?.settings.hasClientSecret" label=" ">
                      <NCheckbox v-model:checked="zgForm.clearClientSecret">清除已保存密钥</NCheckbox>
                    </NFormItem>
                  </div>

                  <div class="zg-section-block">
                    <div class="zg-section-heading">1. OIDC 1.0 单点登录（PKCE S256 + RS256 JWKS）</div>
                    <div class="zg-switch-row">
                      <label class="settings-switch-inline">
                        <NSwitch v-model:value="zgForm.oidcEnabled" />
                        <span>启用 ZeroGate 单点登录</span>
                      </label>
                      <label class="settings-switch-inline">
                        <NSwitch v-model:value="zgForm.allowLocalLogin" :disabled="!zgForm.oidcEnabled" />
                        <span class="form-label-tip">
                          保留本地密码应急登录
                          <NTooltip trigger="hover">
                            <template #trigger><span class="tip-icon">?</span></template>
                            强烈建议保持开启作为破窗兜底；若关闭，登录页将仅允许 ZeroGate SSO，万一 ZeroGate 维护可删除数据库目录下 zerogate.json 重启恢复本地登录。
                          </NTooltip>
                        </span>
                      </label>
                      <label class="settings-switch-inline">
                        <NSwitch v-model:value="zgForm.oidcAutoRedirect" :disabled="!zgForm.oidcEnabled" />
                        <span class="form-label-tip">
                          访问登录页自动跳转 ZeroGate
                          <NTooltip trigger="hover">
                            <template #trigger><span class="tip-icon">?</span></template>
                            开启后未登录打开 /login 会自动跳转到 ZeroGate；若 ZeroGate 失联需进入手机离线应急登录或本地密码通道，可访问 /login?local=1 或 /login?offline=1。
                          </NTooltip>
                        </span>
                      </label>
                    </div>
                    <div v-if="zgForm.oidcEnabled" class="settings-grid compact-row">
                      <NFormItem label="允许访问的分组（可选，逗号分隔）">
                        <NInput v-model:value="zgForm.allowedGroupsText" placeholder="留空则沿用 ZeroGate 应用侧分组策略，如 admin, ops" style="width: 340px" />
                      </NFormItem>
                      <NFormItem label="OIDC Scopes">
                        <NInput v-model:value="zgForm.oidcScopes" placeholder="openid profile email groups" style="width: 240px" />
                      </NFormItem>
                      <NFormItem label="自定义 Redirect URI（留空自动推导）">
                        <NInput v-model:value="zgForm.redirectUri" :placeholder="zgSuggestedRedirectUri" style="width: 360px" />
                      </NFormItem>
                    </div>
                  </div>

                  <div class="zg-section-block">
                    <div class="zg-section-heading">2. 统一高危审批中心（全出站长轮询 + RS256 一次性票据）</div>
                    <div class="zg-switch-row">
                      <label class="settings-switch-inline">
                        <NSwitch v-model:value="zgForm.approvalEnabled" />
                        <span>启用高危操作手机审批拦截</span>
                      </label>
                    </div>
                    <template v-if="zgForm.approvalEnabled">
                      <div class="settings-grid compact-row">
                        <NFormItem label="审批推送通道">
                          <NSelect v-model:value="zgForm.approvalChannel" :options="zgChannelOptions" style="width: 260px" />
                        </NFormItem>
                        <NFormItem label="审批等待超时（秒）">
                          <NInputNumber v-model:value="zgForm.approvalTtlSeconds" :min="30" :max="600" />
                        </NFormItem>
                        <NFormItem label=" ">
                          <NButton size="small" secondary @click="applyDefaultApprovalActions">恢复推荐勾选</NButton>
                        </NFormItem>
                      </div>

                      <div class="zg-actions-grid">
                        <label
                          v-for="act in (zgStatus?.actionCatalog || [])"
                          :key="act.key"
                          class="zg-action-item"
                          :class="{ active: zgForm.approvalActions[act.key] }"
                        >
                          <div class="zg-action-item-top">
                            <NCheckbox v-model:checked="zgForm.approvalActions[act.key]">
                              <span class="zg-action-item-title">{{ act.title }}</span>
                            </NCheckbox>
                            <NTag :type="act.riskLevel === 'critical' ? 'error' : 'warning'" size="tiny" :bordered="false">
                              {{ act.riskLevel === 'critical' ? '极高危' : '高危' }}
                            </NTag>
                          </div>
                          <div class="zg-action-item-desc">{{ act.description }}</div>
                        </label>
                      </div>
                    </template>
                  </div>

                  <div class="zg-section-block">
                    <div class="zg-section-heading">3. 手机离线应急兜底（30 天失联信任包与审计回传）</div>
                    <div class="zg-offline-summary">
                      <div class="zg-offline-meta-grid">
                        <span>状态：<strong>{{ zgStatus?.offlineTrust?.ready ? '已就绪（可失联兜底）' : (zgStatus?.offlineTrust?.enabled ? '已启用但无可用设备' : '未同步或 ZeroGate 未启用') }}</strong></span>
                        <span>可信硬件指纹设备：<strong>{{ zgStatus?.offlineTrust?.deviceCount ?? 0 }}</strong> 台</span>
                        <span>信任包有效期至：<strong>{{ formatOfflineTime(zgStatus?.offlineTrust?.expiresAt) }}</strong></span>
                        <span>最近同步：<strong>{{ formatOfflineTime(zgStatus?.offlineTrust?.lastSyncedAt) }}</strong></span>
                        <span>待补传离线审计：<strong>{{ zgStatus?.offlineTrust?.pendingAuditCount ?? 0 }}</strong> 条</span>
                      </div>
                      <NAlert
                        v-if="zgStatus?.offlineTrust?.lastSyncError"
                        type="warning"
                        :show-icon="true"
                        style="margin-top: 8px"
                      >
                        最近同步提示：{{ zgStatus.offlineTrust.lastSyncError }}
                      </NAlert>
                      <div class="zg-offline-desc">
                        在线期间每 15 分钟自动从 ZeroGate 拉取并 RS256 验签落盘 <code>trustJwt</code>。仅当 ZeroGate <code>/readyz</code> 不可达或密封锁定时开放手机 P-256 硬件指纹应急登录（会话最长 30 分钟）与离线高危审批，恢复在线后自动回传审计链。
                      </div>
                    </div>
                  </div>
                </NForm>

                <p class="tls-hint-text">
                  安全提示：代理接口（<code>/v1/*</code>、<code>/mcp/*</code>）始终独立使用本地访问密钥，不受 ZeroGate OIDC 或审批影响。若误关闭本地登录导致无法进入后台，可删除数据库同目录下的 <code>zerogate.json</code> 后重启服务恢复本地密码登录。
                </p>

                <NSpace class="stability-actions">
                  <NButton type="primary" :loading="zgSaving" :disabled="zgTesting || zgSyncingOffline" @click="handleSaveZeroGate">保存 ZeroGate 配置</NButton>
                  <NButton secondary :loading="zgTesting" :disabled="zgSaving || zgSyncingOffline" @click="handleTestZeroGate">测试连接与凭证</NButton>
                  <NButton
                    v-if="zgStatus?.oidcActive || zgStatus?.approvalActive"
                    secondary
                    type="info"
                    :loading="zgSyncingOffline"
                    :disabled="zgSaving || zgTesting"
                    @click="handleSyncZeroGateOfflineTrust"
                  >
                    立即同步离线信任包
                  </NButton>
                </NSpace>
              </NSpin>
            </NCard>

            <NCard class="settings-card settings-body-card">
              <h5 class="settings-card-title">桌面客户端安全同步（AIToolManager 凭据租约与日志回传）</h5>
              <NSpin :show="syncLoading">
                <NAlert type="info" class="stability-alert" :show-icon="true">
                  专供桌面端工具（如 AIToolManager）经 <code>/sync/v1/*</code> 安全拉取 Codex / Google 凭据与回传本机直连日志。
                  每次请求强制校验 <strong>Bearer 哈希 + HMAC-SHA256 请求体签名 + ±5 分钟时间窗 + 一次性 Nonce 防重放</strong>，支持 IP/CIDR 白名单、最小权限 Scope、防爆破锁定及全量审计。
                </NAlert>

                <NAlert v-if="syncIssuedToken" type="success" class="stability-alert" :show-icon="true">
                  <strong>已为「{{ syncIssuedToken.clientName }}」生成同步令牌（仅展示这一次，请立即复制）：</strong>
                  <div class="zg-redirect-copy-row">
                    <code>{{ syncIssuedToken.token }}</code>
                    <NButton size="tiny" type="primary" secondary @click="handleCopyIssuedSyncToken">复制令牌</NButton>
                    <NButton size="tiny" quaternary @click="syncIssuedToken = null">我已妥善保存</NButton>
                  </div>
                </NAlert>

                <NForm label-placement="top" :disabled="syncBusy">
                  <div class="settings-grid">
                    <NFormItem label="客户端名称">
                      <NInput v-model:value="syncForm.name" placeholder="例如：办公室台式机-AIToolManager" style="width: 260px" />
                    </NFormItem>
                    <NFormItem label="允许来源 IP / CIDR 白名单（可选，逗号分隔）">
                      <NInput v-model:value="syncForm.allowedCidrsText" placeholder="留空不限；例：192.168.1.0/24, 203.0.113.10" style="width: 320px" />
                    </NFormItem>
                    <NFormItem label=" ">
                      <NButton type="primary" :loading="syncBusy" @click="handleCreateSyncClient">签发新同步令牌</NButton>
                    </NFormItem>
                  </div>
                  <div class="zg-switch-row compact-bottom">
                    <NCheckbox
                      v-for="sc in syncAllScopes"
                      :key="sc"
                      :checked="syncForm.scopes.includes(sc)"
                      @update:checked="(val: boolean) => toggleSyncFormScope(sc, val)"
                    >
                      {{ syncScopeLabels[sc] || sc }}
                    </NCheckbox>
                  </div>
                </NForm>

                <div v-if="syncClients.length" class="sync-client-list">
                  <div v-for="item in syncClients" :key="item.id" class="sync-client-row">
                    <div class="sync-client-main">
                      <div class="sync-client-head">
                        <strong>{{ item.name }}</strong>
                        <NTag size="tiny" :type="item.isEnabled ? 'success' : 'default'">
                          {{ item.isEnabled ? '启用' : '已停用' }}
                        </NTag>
                        <code class="sync-prefix">{{ item.keyPrefix }}…</code>
                      </div>
                      <div class="sync-client-meta">
                        <span>权限：{{ item.scopes.join(', ') }}</span>
                        <span v-if="item.allowedCidrs.length"> · 白名单：{{ item.allowedCidrs.join(', ') }}</span>
                        <span v-if="item.lastUsedAt"> · 最近使用：{{ formatTlsTime(item.lastUsedAt) }} ({{ item.lastUsedIp || '-' }})</span>
                      </div>
                    </div>
                    <NSpace size="small">
                      <NButton
                        v-if="hasMissingSyncScopes(item)"
                        size="tiny"
                        type="primary"
                        secondary
                        :disabled="syncBusy"
                        @click="handleGrantAllSyncScopes(item)"
                      >
                        补齐权限
                      </NButton>
                      <NButton size="tiny" secondary :disabled="syncBusy" @click="handleToggleSyncClient(item)">
                        {{ item.isEnabled ? '停用' : '启用' }}
                      </NButton>
                      <NPopconfirm @positive-click="handleRotateSyncClient(item)">
                        <template #trigger>
                          <NButton size="tiny" type="warning" secondary :disabled="syncBusy">轮换密钥</NButton>
                        </template>
                        轮换后旧令牌立即作废，确认继续吗？
                      </NPopconfirm>
                      <NPopconfirm @positive-click="handleDeleteSyncClient(item)">
                        <template #trigger>
                          <NButton size="tiny" type="error" secondary :disabled="syncBusy">删除</NButton>
                        </template>
                        确认永久删除「{{ item.name }}」的同步令牌吗？
                      </NPopconfirm>
                    </NSpace>
                  </div>
                </div>
                <p v-else class="tls-hint-text">尚未签发桌面同步令牌。点击上方「签发新同步令牌」后，将令牌填入 AIToolManager「系统设置」即可。</p>

                <div v-if="syncAudits.length" class="zg-section-block">
                  <div class="zg-section-heading">最近同步安全审计（近 30 条）</div>
                  <div class="sync-audit-list">
                    <div v-for="a in syncAudits.slice(0, 12)" :key="a.id" class="sync-audit-row">
                      <NTag size="tiny" :type="a.success ? 'success' : 'error'">{{ a.action }}</NTag>
                      <span class="sync-audit-meta">{{ a.clientName }} · {{ a.remoteIp || '-' }}</span>
                      <span class="sync-audit-detail">{{ a.detail }}</span>
                      <span class="sync-audit-time">{{ formatTlsTime(a.createdAt) }}</span>
                    </div>
                  </div>
                </div>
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

.zg-redirect-copy-row {
  margin-top: 6px;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 10px;
}

.zg-redirect-copy-row code {
  padding: 2px 7px;
  border-radius: 4px;
  background: var(--bg-soft, rgba(128, 128, 128, 0.14));
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  word-break: break-all;
}

.zg-section-block {
  margin-top: 18px;
  padding-top: 16px;
  border-top: 1px solid var(--border-color-global);
}

.zg-section-heading {
  font-size: 14px;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 10px;
}

.zg-switch-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px 26px;
}

.zg-actions-grid {
  margin-top: 14px;
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(270px, 1fr));
  gap: 10px;
}

.zg-action-item {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 10px 12px;
  border-radius: 10px;
  border: 1px solid var(--border-color-global);
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.06));
  cursor: pointer;
  transition: border-color 0.15s ease, background-color 0.15s ease;
}

.zg-action-item.active {
  border-color: var(--primary-color, #2563eb);
  background: rgba(37, 99, 235, 0.06);
}

[data-theme='dark'] .zg-action-item {
  background: rgba(255, 255, 255, 0.03);
}

[data-theme='dark'] .zg-action-item.active {
  border-color: rgba(96, 165, 250, 0.65);
  background: rgba(59, 130, 246, 0.12);
}

.zg-action-item-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.zg-action-item-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
}

.zg-action-item-desc {
  font-size: 12px;
  line-height: 1.5;
  color: var(--text-color-secondary);
  padding-left: 24px;
}

.sync-client-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 8px;
}

.sync-client-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid var(--border-color-global);
}

.sync-client-head {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.sync-prefix {
  font-size: 12px;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--bg-soft, rgba(128, 128, 128, 0.14));
}

.sync-client-meta {
  font-size: 12px;
  color: var(--text-color-secondary);
  margin-top: 4px;
}

.sync-audit-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.sync-audit-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  font-size: 12px;
  color: var(--text-color-secondary);
}

.sync-audit-detail {
  flex: 1;
  min-width: 160px;
  color: var(--text-primary);
  word-break: break-all;
}

.sync-audit-time {
  margin-left: auto;
  font-size: 11.5px;
}

.zg-offline-summary {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-soft, rgba(128, 128, 128, 0.08));
  border: 1px solid var(--border-color-global);
}

.zg-offline-meta-grid {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 18px;
  font-size: 12.5px;
  color: var(--text-primary);
}

.zg-offline-desc {
  margin-top: 8px;
  font-size: 12px;
  line-height: 1.55;
  color: var(--text-color-secondary);
}
</style>
