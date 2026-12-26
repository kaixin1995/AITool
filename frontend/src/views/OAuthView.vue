<script setup lang="ts">
import { usePine } from '@/composables/usePine'
import PineSummary from '@/components/PineSummary.vue'

import { computed, h, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NAlert, NCard, NButton, NButtonGroup, NDropdown, NSpace, NTag, NEmpty, NSpin, NModal, NInput, NPopconfirm, NPopover, NProgress, NCheckbox, NTabs, NTabPane, NSelect, NDataTable, useMessage } from 'naive-ui'
import type { SelectRenderLabel } from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import * as api from '@/api/oauth'
import { ApiError } from '@/api/http'
import AccountNetworkSelector from '@/components/AccountNetworkSelector.vue'
import { getAccountNetworkCapabilities, getAccountProxyOptions, getAccountNetworkSummaries, saveAccountNetworkPolicy, batchSaveAccountNetworkPolicies, networkSelectionValid, networkSummaryLabel, type AccountIdentity, type AccountNetworkSelection, type AccountNetworkSummary, type AccountProxyOption } from '@/api/accountNetwork'
import { syncAllAccountPools } from '@/api/accountPools'
import { getModelPricing } from '@/api/models'
import { listSites } from '@/api/sites'
import { getUsageLogSummary, listUsageLogs } from '@/api/usageLogs'
import { getAnalyticsDashboard } from '@/api/analytics'
import { useCurrency } from '@/composables/useCurrency'
import { previousQuotaPeriod, projectQuotaPeriod } from './quotaPeriodDisplay'
import {
  buildAntigravityModelsFromAnalytics,
  buildAntigravityModelsFromLogs,
  compactResetLabel,
  filterAntigravityGoogleModels,
  filterAntigravityGoogleWindows,
  formatCompactCount,
  remainingQuotaPercent,
  resolveAntigravitySiteIds,
  toAntigravityRangeStats,
  type AntigravityCardStats,
  type AntigravityModelUsage,
  type AntigravityRangeStats,
  type AntigravityStatsRange
} from './oauthAntigravityDisplay'
import {
  buildWorkBuddyQuotaSummary,
  isWorkBuddyProvider,
  type WorkBuddyQuotaSummary
} from './oauthWorkBuddyDisplay'
import {
  importSelectedDeviceModels,
  batchApplyDeviceModels,
  supportsOAuthModelFetch,
  supportsOAuthModelImport,
  usesPublicModelCatalog,
  fetchDeviceOAuthModels,
  deleteDeviceOAuthAccount,
  updateDeviceOAuthAccount,
  fetchDeviceOAuthAccounts,
  fetchDeviceOAuthVendors,
  pollDeviceOAuthSignIn,
  refreshDeviceOAuthQuota,
  startDeviceOAuthSignIn,
  toggleDeviceOAuthAccount,
  type DeviceOAuthVendor
} from '@/api/deviceOauth'
import type {
  OAuthAccount,
  CodexQuotaPeriod,
  OAuthCredentialImportFailure,
  OAuthInspectionAccountResult,
  OAuthInspectionLog,
  OAuthInspectionRunResult,
  OAuthInspectionStatus,
  OAuthModelSelection,
  OAuthRemoteModelItem,
  OAuthResetCreditsInfo,
  GoogleAccountKind,
  GoogleAccountSummary
} from '@/api/oauth'
import {
  inspectionActionLabel,
  isInspectionDisabledError
} from './accountInspectionState'

const pine = usePine()

// 统一账号视图：Codex、Google（Antigravity）、Kimi (Moonshot AI) 与 xAI (Grok) 账号合入同一列表，用 provider 区分厂商。
type ProviderKind = 'codex' | 'antigravity' | 'kimi' | 'xai' | (string & {})
type ProviderFilter = 'all' | ProviderKind
type AccountStatusFilter = 'enabled' | 'disabled' | 'all'
type UnifiedAccount = OAuthAccount & {
  provider: ProviderKind
  accountKind?: string | null
  projectId?: string | null
  creditAmount?: number | null
  requiresReauth?: boolean
  modelImportSupported?: boolean
}

const quotaPeriods = ref<Record<string, CodexQuotaPeriod[]>>({})
const quotaPeriodErrors = ref<Record<string, boolean>>({})
const quotaPeriodAccount = ref<UnifiedAccount | null>(null)
const quotaPeriodModal = ref(false)
const { formatTotalCost, setUsdToCny } = useCurrency()
function currentPeriod(account: UnifiedAccount, windowId: string): CodexQuotaPeriod | undefined {
  return quotaPeriods.value[account.id]?.find(p => p.windowId === windowId && p.isCurrent)
}
const selectedQuotaPeriods = computed(() => quotaPeriodAccount.value ? quotaPeriods.value[quotaPeriodAccount.value.id] ?? [] : [])
const quotaWindowCards = computed(() => {
  const selected = quotaPeriodAccount.value
  const account = selected ? accounts.value.find(a => a.id === selected.id && a.provider === selected.provider) ?? selected : null
  return (account?.windows ?? [])
  .filter(w => /^(five-hour|weekly|monthly|window-[12])$/.test(w.id))
  .map(window => {
    const period = selectedQuotaPeriods.value.find(p => p.windowId === window.id && p.isCurrent)
    // 周期百分比和预测取自同一次额度观测，避免账户列表与周期接口更新先后不同导致显示不一致。
    const usedPercent = period ? period.usedPercent : window.usedPercent
    return { window, period, usedPercent, previous: period ? previousQuotaPeriod(selectedQuotaPeriods.value, period) : undefined, projection: period ? projectQuotaPeriod(period) : null }
  })
})
function successRate(period: CodexQuotaPeriod | undefined): string {
  return period?.successCount == null || !period.requestCount ? '—' : `${(period.successCount / period.requestCount * 100).toFixed(2)}%`
}
function openQuotaPeriods(account: UnifiedAccount): void {
  quotaPeriodAccount.value = account
  quotaPeriodModal.value = true
  void getModelPricing().then(catalog => setUsdToCny(catalog?.usdToCny)).catch(() => undefined)
}
function formatPeriodTokens(value: number): string {
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(2)}M`
  if (value >= 1_000) return `${(value / 1_000).toFixed(1)}K`
  return String(value)
}

function providerLabelOf(key: string): string {
  return PROVIDER_LABELS[key as keyof typeof PROVIDER_LABELS] ?? deviceVendorLabel(key)
}

const PROVIDER_LABELS: Record<ProviderKind, string> = {
  codex: 'Codex',
  antigravity: 'Antigravity',
  kimi: 'Kimi',
  xai: 'Grok'
}

const PROVIDER_FILTER_OPTIONS: Array<{ key: ProviderFilter; label: string }> = [
  { key: 'all', label: '全部' },
  { key: 'codex', label: PROVIDER_LABELS.codex },
  { key: 'antigravity', label: PROVIDER_LABELS.antigravity },
  { key: 'kimi', label: PROVIDER_LABELS.kimi },
  { key: 'xai', label: PROVIDER_LABELS.xai }
]

// 通用（设备码/授权链接）厂商：登录入口动态并入「+ OAuth 登录」，账号并入统一卡片。
const deviceVendors = ref<DeviceOAuthVendor[]>([])
const vendorsLoading = ref(false)
const vendorsLoaded = ref(false)
const vendorsError = ref('')
const canUseVendorCatalog = computed(() => vendorsLoaded.value && !vendorsLoading.value && !vendorsError.value && deviceVendors.value.length > 0)
let vendorsRequest: Promise<void> | null = null
const deviceVendorOf = (key?: string): DeviceOAuthVendor | undefined =>
  deviceVendors.value.find(v => v.vendorKey === key)
const deviceVendorLabel = (key: string): string => deviceVendorOf(key)?.label ?? key

const PROVIDER_LOGIN_OPTIONS = [
  { key: 'codex', label: 'Codex' },
  { key: 'antigravity', label: 'Antigravity' },
  { key: 'kimi', label: 'Kimi' },
  { key: 'xai', label: 'Grok (xAI)' }
] as const

const PROVIDER_IMPORT_OPTIONS = PROVIDER_LOGIN_OPTIONS

// Google 账号摘要映射为统一卡片结构（planType 复用订阅等级槽位）。
// 历史 GeminiCli 接入已下线，存量账号一并按 Antigravity 展示与操作。
function toUnifiedGoogleAccount(acc: GoogleAccountSummary): UnifiedAccount {
  return {
    ...acc,
    provider: 'antigravity',
    accountKind: acc.accountKind,
    accountId: null,
    planType: acc.subscriptionTier,
    resetCreditsAvailableCount: null,
    autoDisableThreshold: null,
    fiveHourUsedPercent: null,
    weeklyUsedPercent: null
  }
}

// Kimi 账号摘要映射为统一卡片结构。
function toUnifiedKimiAccount(acc: api.KimiAccountSummary): UnifiedAccount {
  return {
    ...acc,
    provider: 'kimi',
    accountId: acc.userId ?? null,
    accountKind: 'Kimi Code',
    planType: acc.planType ?? 'Kimi Code',
    resetCreditsAvailableCount: null,
    autoDisableThreshold: null,
    fiveHourUsedPercent: null,
    weeklyUsedPercent: null
  }
}

// xAI (Grok) 账号摘要映射为统一卡片结构。
function toUnifiedXaiAccount(acc: api.XaiAccountSummary): UnifiedAccount {
  return {
    ...acc,
    provider: 'xai',
    accountId: acc.userId ?? null,
    accountKind: 'SuperGrok',
    planType: acc.planType ?? 'SuperGrok',
    resetCreditsAvailableCount: null,
    autoDisableThreshold: null,
    fiveHourUsedPercent: null,
    weeklyUsedPercent: null
  }
}

function providerLabel(acc: UnifiedAccount): string {
  return PROVIDER_LABELS[acc.provider as keyof typeof PROVIDER_LABELS] ?? deviceVendorLabel(acc.provider)
}

function providerTagType(acc: UnifiedAccount): 'info' | 'success' | 'warning' | 'error' {
  if (acc.provider === 'codex') return 'info'
  if (acc.provider === 'antigravity') return 'warning'
  if (acc.provider === 'xai') return 'error'
  return 'success'
}

// 导出凭证支持的账号数量（Codex 与 Kimi）。
const exportableAccountCount = computed(() => accounts.value.filter(acc => acc.provider === 'codex' || acc.provider === 'kimi').length)
const codexAccountCount = exportableAccountCount
type AccountViewMode = 'card' | 'table'
const accountViewMode = ref<AccountViewMode>(
  (localStorage.getItem('oauth:viewMode') as AccountViewMode) || 'card'
)
watch(accountViewMode, mode => localStorage.setItem('oauth:viewMode', mode))

// 默认只看已启用账号：进页面先聚焦可用账号，禁用/全部由用户显式切换。
const accountStatusFilter = ref<AccountStatusFilter>('enabled')
const accountStatusFilterOptions: Array<{ label: string; value: AccountStatusFilter }> = [
  { label: '已启用', value: 'enabled' },
  { label: '已禁用', value: 'disabled' },
  { label: '全部', value: 'all' }
]
const providerFilter = ref<ProviderFilter>('all')
function setProviderFilter(value: ProviderFilter): void {
  if (!canUseVendorCatalog.value) return
  // 空厂商不在下拉里，程序化设置同样拒绝，避免残留一个看不见的失效选项。
  if (value !== 'all' && !providerFilterOptions.value.some(option => option.key === value)) return
  providerFilter.value = value
}
const statusFilteredAccounts = computed(() => {
  if (accountStatusFilter.value === 'all') return accounts.value
  const enabled = accountStatusFilter.value === 'enabled'
  return accounts.value.filter(acc => acc.isEnabled === enabled)
})
const providerFilterOptions = computed(() => {
  // 静态五家 + 通用厂商动态追加：登录下拉加了谁，筛选就能按谁过滤（含账号计数）。
  const staticOptions = PROVIDER_FILTER_OPTIONS.map(option => ({
    ...option,
    count: option.key === 'all'
      ? statusFilteredAccounts.value.length
      : statusFilteredAccounts.value.filter(acc => acc.provider === option.key).length
  }))
  const deviceOptions = deviceVendors.value.map(v => ({
    key: v.vendorKey as ProviderFilter,
    label: v.label,
    count: statusFilteredAccounts.value.filter(acc => acc.provider === v.vendorKey).length
  }))
  // 当前状态筛选下一个账号都没有的厂商不进下拉，避免在长列表里翻找空厂商。
  return [...staticOptions, ...deviceOptions].filter(option => option.key === 'all' || option.count > 0)
})
// 表格视图行（复用卡片同源数据与操作；窗口合并为一列文本便于扫读）。
interface AccountTableWindow {
  label: string
  shortLabel: string
  usedPercent: number | null
}

interface AccountTableRow {
  id: string
  name: string
  providerLabel: string
  providerTag: 'info' | 'success' | 'warning' | 'error'
  statusLabel: string
  statusTag: 'success' | 'warning' | 'default' | 'error'
  plan: string
  email: string
  windows: AccountTableWindow[]
  tokenExpiry: string
  createdAt: string
  isEnabled: boolean
  canFetchModels: boolean
  raw: UnifiedAccount
}


function canOperateAccount(provider: string): boolean {
  return Object.prototype.hasOwnProperty.call(PROVIDER_LABELS, provider) || (canUseVendorCatalog.value && !!deviceVendorOf(provider))
}

function canFetchModelsProvider(provider: string): boolean {
  return canOperateAccount(provider) && supportsOAuthModelFetch(provider, deviceVendors.value)
}

// 窗口短名：去掉「窗口/额度」及特定提示后缀，只留「5 小时/每周/MCP 月度」等核心词；保留业务数值括号（如资源包积分）。
function windowShortLabel(label: string): string {
  return label
    .replace('（不参与调度）', '')
    .replace('(不参与调度)', '')
    .replace('窗口', '')
    .replace('额度', '')
    .replace('区间', '')
    .trim() || label
}

// 表格额度列：积分资源包逐行列出太浪费，折叠成一条「资源包 ×N（共 X 积分）」汇总（卡片视图不受影响，仍是滚动收纳）。
const PACKAGE_CREDIT_RE = /剩余\s*([\d.]+)\s*积分/
function collapsePackageWindows(windows: AccountTableRow['windows']): AccountTableRow['windows'] {
  const progress = windows.filter(w => w.usedPercent != null)
  const packages = windows.filter(w => w.usedPercent == null && w.label.startsWith('资源包'))
  const others = windows.filter(w => w.usedPercent == null && !w.label.startsWith('资源包'))
  let credits = 0
  let parsed = 0
  for (const w of packages) {
    const matched = w.label.match(PACKAGE_CREDIT_RE)
    if (matched) {
      credits += Number.parseFloat(matched[1])
      parsed++
    }
  }
  const summaryLabel = packages.length === 0
    ? null
    : parsed === packages.length
      ? `资源包 ×${packages.length}（共 ${Number(credits.toFixed(2))} 积分）`
      : `资源包 ×${packages.length}`
  return [
    ...progress,
    ...others,
    ...(summaryLabel ? [{ label: summaryLabel, shortLabel: '资源包', usedPercent: null }] : [])
  ]
}

const accountTableRows = computed<AccountTableRow[]>(() => filteredAccounts.value.map(acc => ({
  id: acc.id,
  name: acc.displayName,
  providerLabel: providerLabel(acc),
  providerTag: providerTagType(acc),
  statusLabel: accountStatusLabel(acc),
  statusTag: accountStatusType(acc),
  plan: [acc.planType, acc.creditAmount != null ? '积分 ' + acc.creditAmount : null].filter(Boolean).join(' · '),
  email: acc.email ?? '',
  windows: (acc.provider === 'antigravity' ? antigravityGoogleWindows(acc) : (acc.windows ?? [])).map(w => ({
    label: w.label,
    shortLabel: windowShortLabel(w.label),
    usedPercent: w.usedPercent
  })),
  tokenExpiry: acc.tokenExpiresAt ? formatTokenExpiryShort(acc.tokenExpiresAt) : '',
  createdAt: acc.createdAt ? formatBeijingTime(acc.createdAt) : '',
  isEnabled: acc.isEnabled,
  canFetchModels: canFetchModelsProvider(acc.provider),
  raw: acc
})))

const STATIC_PROVIDER_ORDER: Record<string, number> = {
  codex: 0,
  antigravity: 1,
  kimi: 2,
  xai: 3
}

function compareAccountsByProviderAndName(a: UnifiedAccount, b: UnifiedAccount): number {
  const oa = STATIC_PROVIDER_ORDER[a.provider] ?? 100
  const ob = STATIC_PROVIDER_ORDER[b.provider] ?? 100
  if (oa !== ob) return oa - ob
  const pa = providerLabel(a)
  const pb = providerLabel(b)
  return pa.localeCompare(pb, 'zh-CN', { numeric: true, sensitivity: 'base' })
    || a.provider.localeCompare(b.provider)
    || a.displayName.localeCompare(b.displayName, 'zh-CN', { numeric: true, sensitivity: 'base' })
    || a.id.localeCompare(b.id)
}

const deleteConfirmAccount = ref<UnifiedAccount | null>(null)
const deleteConfirmVisible = computed({
  get: () => deleteConfirmAccount.value !== null,
  set: (v: boolean) => { if (!v) deleteConfirmAccount.value = null }
})
const deleteConfirmLoading = ref(false)

async function confirmDeleteAccount(): Promise<void> {
  const target = deleteConfirmAccount.value
  if (!target || deleteConfirmLoading.value) return
  deleteConfirmLoading.value = true
  try {
    await handleDelete(target)
    deleteConfirmAccount.value = null
  } finally {
    deleteConfirmLoading.value = false
  }
}

function buildRowMoreOptions(row: AccountTableRow) {
  const operable = canOperateAccount(row.raw.provider)
  const needsReauth = row.raw.provider === 'codex' && row.raw.requiresReauth
  const opts: Array<{ key: string; label?: string; type?: 'divider'; disabled?: boolean; props?: Record<string, unknown> }> = []
  if (needsReauth) {
    opts.push({ key: 'edit', label: '编辑账号', disabled: !canUseVendorCatalog.value || !operable })
  }
  if (row.canFetchModels) {
    opts.push({ key: 'models', label: '拉取模型' })
  }
  opts.push({ key: 'toggle', label: row.isEnabled ? '禁用账号' : '启用账号', disabled: !operable })
  opts.push({ key: 'divider-danger', type: 'divider' })
  opts.push({
    key: 'delete',
    label: '删除账号',
    disabled: !operable,
    props: { style: { color: 'var(--status-danger-text, #d03050)' } }
  })
  return opts
}

function handleRowMoreSelect(row: AccountTableRow, key: string | number): void {
  if (key === 'edit') openEdit(row.raw)
  else if (key === 'models') void openFetchModels(row.raw)
  else if (key === 'toggle') void handleToggle(row.raw)
  else if (key === 'delete') deleteConfirmAccount.value = row.raw
}

const baseAccountTableColumns = [
  {
    title: '名称',
    key: 'name',
    width: 215,
    render(row: AccountTableRow) {
      const nodes = [h('div', { class: 'oauth-table-name', title: row.name, style: row.raw.requiresReauth ? { color: '#e5484d' } : undefined }, row.name)]
      const subText = [row.plan, row.email].filter(Boolean).join(' · ')
      if (subText) {
        nodes.push(h('div', { class: 'oauth-table-sub', title: subText }, subText))
      }
      return h('div', { class: 'oauth-table-name-cell' }, { default: () => nodes })
    }
  },
  {
    title: '厂商',
    key: 'providerLabel',
    width: 158,
    render(row: AccountTableRow) {
      return h(NTag, { class: 'oauth-table-provider-tag', size: 'small', bordered: false, type: row.providerTag, title: row.providerLabel }, { default: () => row.providerLabel })
    }
  },
  {
    title: '状态',
    key: 'statusLabel',
    width: 84,
    render(row: AccountTableRow) {
      return h(NTag, { size: 'small', bordered: false, type: row.statusTag }, { default: () => row.statusLabel })
    }
  },
  {
    // 额度窗口：唯一弹性列，承接宽屏剩余空间；有百分比的显示进度条，无百分比的直接显示文本。
    title: '额度窗口',
    key: 'windows',
    minWidth: 320,
    render(row: AccountTableRow) {
      if (row.windows.length === 0) return h('span', { class: 'oauth-table-sub' }, '—')
      return h('div', { class: 'oauth-table-windows' }, {
        default: () => collapsePackageWindows(row.windows).map(w => {
          if (w.usedPercent == null) {
            return h('div', { class: 'oauth-table-window-row' }, {
              default: () => [h('span', { class: 'oauth-table-window-label-only', title: w.label }, w.label)]
            })
          }
          // 填充口径与卡片一致：显示「剩余 %」（used 100% → 空条，剩余 100% → 满绿条）。
          const remaining = Math.min(100, Math.max(0, 100 - w.usedPercent))
          const pctText = Math.round(remaining) + '%'
          return h('div', { class: 'oauth-table-window-row' }, {
            default: () => [
              h('span', { class: 'oauth-table-window-name', title: w.label }, w.shortLabel),
              h(NProgress, {
                class: 'oauth-table-window-bar',
                type: 'line',
                percentage: remaining,
                status: quotaColor(remaining),
                showIndicator: false,
                height: 8,
                borderRadius: 999
              }),
              h('span', { class: 'oauth-table-window-pct' }, pctText),
            ]
          })
        })
      })
    }
  },
  {
    title: '账户网络',
    key: 'network',
    width: 155,
    ellipsis: { tooltip: true },
    render(row: AccountTableRow) { return networkLabel(row.raw) }
  },
  {
    title: '创建时间',
    key: 'createdAt',
    width: 168,
    ellipsis: { tooltip: true },
    render(row: AccountTableRow) {
      return h('span', { class: 'oauth-table-nowrap oauth-table-token', title: row.createdAt || '—' }, row.createdAt || '—')
    }
  },
  {
    title: 'Token 到期',
    key: 'tokenExpiry',
    width: 126,
    render(row: AccountTableRow) {
      return h('span', { class: 'oauth-table-nowrap oauth-table-token' }, row.tokenExpiry || '—')
    }
  },
  {
    title: '操作',
    key: 'actions',
    width: 174,
    fixed: 'right' as const,
    render(row: AccountTableRow) {
      const operable = canOperateAccount(row.raw.provider)
      const needsReauth = row.raw.provider === 'codex' && row.raw.requiresReauth
      const buttons = [
        h(NButton, { size: 'tiny', secondary: true, disabled: !operable, onClick: () => handleRefreshQuota(row.raw) }, { default: () => '刷新' }),
        needsReauth
          ? h(NButton, { size: 'tiny', secondary: true, type: 'primary', disabled: !operable, onClick: () => openCodexReauthorization(row.raw) }, { default: () => '重登' })
          : h(NButton, { size: 'tiny', secondary: true, disabled: !canUseVendorCatalog.value || !canOperateAccount(row.raw.provider), onClick: () => openEdit(row.raw) }, { default: () => '编辑' }),
        h(NDropdown, {
          trigger: 'click',
          placement: 'bottom-end',
          options: buildRowMoreOptions(row),
          onSelect: (key: string | number) => handleRowMoreSelect(row, key)
        }, {
          default: () => h(NButton, { size: 'tiny', quaternary: true }, { default: () => '更多 ▾' })
        })
      ]
      return h('div', { class: 'oauth-table-actions' }, { default: () => buttons })
    }
  }
]

// 网络代理池关闭时（capabilities 未就绪）整体隐藏代理相关列，与卡片视图一致。
const accountTableColumns = computed(() => networkReady.value
  ? baseAccountTableColumns
  : baseAccountTableColumns.filter(column => column.key !== 'network'))

const providerFilterSelectOptions = computed(() => providerFilterOptions.value.map(option => ({
  label: `${option.label}（${option.count}）`,
  value: option.key
})))

const accountKeyword = ref('')
const filteredAccounts = computed(() => {
  const rows = providerFilter.value === 'all' ? statusFilteredAccounts.value
    : statusFilteredAccounts.value.filter(acc => acc.provider === providerFilter.value)
  const term = accountKeyword.value.trim().toLowerCase()
  if (!pine.value || !term) return rows
  return rows.filter(acc => [acc.displayName, acc.email, acc.planType].some(v => v?.toLowerCase().includes(term)))
})

const renderProviderFilterLabel: SelectRenderLabel = (option, selected) => {
  const label = 'label' in option && typeof option.label === 'string' ? option.label : ''
  return selected
    ? [h('span', { class: 'oauth-provider-filter-a11y' }, '账号厂商筛选'), label]
    : label
}

const loginDropdownOptions = computed(() => [
  ...PROVIDER_LOGIN_OPTIONS.map(option => ({ key: option.key, label: `${option.label} 登录` })),
  ...deviceVendors.value.map(v => ({ key: v.vendorKey, label: `${v.label} 登录`, disabled: !canUseVendorCatalog.value }))
])
const importDropdownOptions = PROVIDER_IMPORT_OPTIONS.map(option => ({ key: option.key, label: `${option.label} 凭证` }))

function handleSelectLoginProvider(key: string | number): void {
  openOAuthModal(key as ProviderKind)
}

function handleSelectImportProvider(key: string | number): void {
  openImportCredential(key as ProviderKind)
}

const importPlaceholder = computed(() => {
  if (importProvider.value === 'codex') {
    return '{"access_token":"...","refresh_token":"...","id_token":"..."}'
  }
  if (importProvider.value === 'kimi') {
    return '{"type":"kimi","access_token":"...","refresh_token":"...","device_id":"..."}'
  }
  if (importProvider.value === 'xai') {
    // Grok CLI 的 ~/.grok/auth.json 即此形态（也可粘贴平铺 access_token/refresh_token）。
    return '{"https://auth.x.ai::<client-id>":{"key":"...","refresh_token":"..."}}'
  }
  return '{"refresh_token":"...","project_id":"..."}'
})

const message = useMessage()
const route = useRoute()
const router = useRouter()
function getOAuthTabFromHash(): 'accounts' | 'inspection' {
  const hash = route.hash.replace(/^#/, '').toLowerCase()
  if (hash === 'inspection' || route.query.tab === 'inspection') {
    return 'inspection'
  }
  return 'accounts'
}

const activeTab = ref(getOAuthTabFromHash())
const loading = ref(false)
const accounts = ref<UnifiedAccount[]>([])
// 状态切换/账号变动后选中厂商变空时自动回落到「全部」，不让失效筛选卡住列表。
// 放在 accounts 声明之后：watch 注册即求值 computed 链，提前声明会踩 TDZ。
watch(providerFilterOptions, options => {
  if (providerFilter.value !== 'all' && !options.some(option => option.key === providerFilter.value)) {
    providerFilter.value = 'all'
  }
})
const networkReady = ref(false)
const networkLoadState = ref<'loading' | 'ready' | 'disabled' | 'legacy' | 'error'>('loading')
const legacyNetworkConfirmed = ref(false)
const networkOptions = ref<AccountProxyOption[]>([])
const networkSummaries = ref<Record<string, AccountNetworkSummary>>({})
const networkError = ref('')
const oauthNetworkSelection = ref<AccountNetworkSelection>({ mode: 0 })
const importNetworkSelection = ref<AccountNetworkSelection>()
const editNetworkSelection = ref<AccountNetworkSelection>()
const editNetworkOriginal = ref<AccountNetworkSummary>()
const editPartialError = ref('')
const editNetworkConflict = ref(false)
const networkBatchModal = ref(false)
const networkBatchAccounts = ref<string[]>([])
const networkBatchSelection = ref<AccountNetworkSelection>({ mode: 0 })
const networkBatchLoading = ref(false)
const networkBatchErrors = ref<string[]>([])
function networkIdentity(acc: UnifiedAccount): AccountIdentity {
  const providerKey = acc.provider === 'antigravity' ? 'google' : ['codex', 'kimi', 'xai'].includes(acc.provider) ? acc.provider : 'device-oauth'
  return { providerKey, accountId: acc.id }
}
function networkKey(acc: UnifiedAccount): string {
  const identity = networkIdentity(acc)
  return `${identity.providerKey}:${identity.accountId}`
}
function networkSummary(acc: UnifiedAccount): AccountNetworkSummary | undefined { return networkSummaries.value[networkKey(acc)] }
function networkLabel(acc: UnifiedAccount): string { return networkSummaryLabel(networkSummary(acc)) }
const networkBatchOptions = computed(() => accounts.value.map(acc => ({ label: `${providerLabel(acc)} · ${acc.displayName}`, value: networkKey(acc) })))
async function loadNetwork(): Promise<void> {
  networkLoadState.value = 'loading'
  networkError.value = ''
  try {
    const capability = await getAccountNetworkCapabilities()
    networkReady.value = capability.ready === true
    if (!networkReady.value) { networkLoadState.value = 'disabled'; return }
    const [options, summaries] = await Promise.all([getAccountProxyOptions(), getAccountNetworkSummaries()])
    networkOptions.value = options
    networkSummaries.value = Object.fromEntries(summaries.map(s => [`${s.providerKey}:${s.accountId}`, s]))
    networkLoadState.value = 'ready'
  } catch (error) {
    networkReady.value = false
    networkLoadState.value = error instanceof ApiError && error.status === 404 ? 'legacy' : 'error'
    networkError.value = networkLoadState.value === 'legacy' ? '服务端不支持网络选择，请确认后使用旧网络路径。' : '网络策略加载失败，请重试。'
  }
}
async function handleNetworkBatch(): Promise<void> {
  if (!networkSelectionValid(networkBatchSelection.value) || !networkBatchAccounts.value.length) return
  networkBatchLoading.value = true
  networkBatchErrors.value = []
  try {
    const identities = accounts.value.filter(acc => networkBatchAccounts.value.includes(networkKey(acc))).map(networkIdentity)
    const result = await batchSaveAccountNetworkPolicies(identities, networkBatchSelection.value)
    networkBatchErrors.value = result.results.filter(r => !r.success).map(r => `${r.providerKey}/${r.accountId}：${r.error ?? r.errorCode}`)
    if (result.failed) message.warning(`网络策略成功 ${result.succeeded} 个，失败 ${result.failed} 个；已成功的更改不会回滚`)
    else { message.success(`已更新 ${result.succeeded} 个账户的网络策略`); networkBatchModal.value = false }
    await loadNetwork()
  } catch (e) { networkBatchErrors.value = [(e as Error).message] } finally { networkBatchLoading.value = false }
}
const inspection = ref<OAuthInspectionStatus | null>(null)
const inspectionLastRun = ref<OAuthInspectionRunResult | null>(null)
const inspectionLogs = ref<OAuthInspectionLog[]>([])
const inspectionRunning = ref(false)
const inspectionDisabled = ref(false)
const inspectionStatusError = ref('')
const inspectionLastRunError = ref('')
const inspectionLogsError = ref('')
// 功能未开启时的提示态
const featureDisabled = ref(false)

// OAuth 弹窗
const oauthModal = ref(false)
const reauthorizeAccount = ref<UnifiedAccount | null>(null)
const oauthUrl = ref('')
const oauthCallbackInput = ref('')
const oauthDisplayName = ref('')
const oauthLoading = ref(false)
const oauthStartLoading = ref(false)
const oauthProvider = ref<string>('codex')

// 凭证导入弹窗
const importModal = ref(false)
const importJsonText = ref('')
const importFiles = ref<File[]>([])
const importLoading = ref(false)
const importFailures = ref<OAuthCredentialImportFailure[]>([])
const importProvider = ref<string>('codex')

const exportMode = ref(false)
// 导出凭证的勾选交互绑定在卡片上：进入导出模式自动切回卡片视图。
watch(exportMode, active => { if (active) accountViewMode.value = 'card' })
const selectedExportAccountIds = ref<string[]>([])
const exportLoading = ref(false)

// 编辑账号（重命名 + 修改凭证）弹窗
const editModal = ref(false)
const editAccount = ref<UnifiedAccount | null>(null)
const editDisplayName = ref('')
const editRefreshToken = ref('')
const editLoading = ref(false)
const editTokenRefreshing = ref(false)

// 重置额度信用弹窗
const resetCreditModal = ref(false)
const resetCreditAccount = ref<UnifiedAccount | null>(null)
const resetCreditInfo = ref<OAuthResetCreditsInfo | null>(null)
const resetCreditLoading = ref(false)
const resetCreditSubmitting = ref(false)

// 拉取/导入模型弹窗
const modelModal = ref(false)
const modelAccount = ref<UnifiedAccount | null>(null)
const modelCatalogIsPublic = computed(() => usesPublicModelCatalog(modelAccount.value?.provider ?? '', deviceVendors.value))
type EditableOAuthModel = OAuthRemoteModelItem & { alias: string }

const modelList = ref<EditableOAuthModel[]>([])
const checkedModels = ref<string[]>([])
const modelSearch = ref('')
const modelLoading = ref(false)

const filteredModelList = computed(() => {
  const keyword = modelSearch.value.trim().toLowerCase()
  if (!keyword) return modelList.value
  return modelList.value.filter((model) => (
    `${model.remoteModelName} ${model.displayName} ${model.alias}`
      .toLowerCase()
      .includes(keyword)
  ))
})
const visibleCheckedModelCount = computed(() => (
  filteredModelList.value.filter(model => (
    checkedModels.value.includes(model.remoteModelName)
  )).length
))
const allVisibleModelsChecked = computed(() => (
  filteredModelList.value.length > 0
  && visibleCheckedModelCount.value === filteredModelList.value.length
))
const someVisibleModelsChecked = computed(() => (
  visibleCheckedModelCount.value > 0
  && !allVisibleModelsChecked.value
))
const canImportModels = computed(() => supportsOAuthModelImport(modelAccount.value, deviceVendors.value))
const canSubmitModelSync = computed(() => (
  canImportModels.value && !modelLoading.value && modelList.value.length > 0
  && (modelAccount.value?.provider !== 'codex' || checkedModels.value.length > 0)
))
const isCodexImportOnly = computed(() => modelAccount.value?.provider === 'codex')
const modelSyncHint = computed(() => {
  if (!canImportModels.value) return '该账号无关联聊天站点，远端模型目录仅供查看，不能导入或用于聊天转发。'
  return isCodexImportOnly.value
    ? 'Codex 只导入勾选项：未勾选的新模型不会导入，已启用的既有映射也不会被停用（本弹窗不会停用任何映射）；如需停用，请到「模型库 → 该模型 → 站点映射」关闭对应映射。'
    : '只有勾选项会导入或启用，本次清单内未勾选的既有映射会禁用；清单外映射保持不变。'
})

// —— 批量应用到同组 ——
// 旧批量接口保留逐项结果；其他账号的权限无法推断，会被跳过。
const applyToGroup = ref(false)
const modelGroupAccounts = computed<UnifiedAccount[]>(() => {
  const acc = modelAccount.value
  if (!acc) return []
  return accounts.value.filter(x => (
    x.provider === acc.provider
    && (acc.provider !== 'codex' || (x.planType ?? '') === (acc.planType ?? ''))
  ))
})
const modelGroupCount = computed(() => modelGroupAccounts.value.length)
const modelGroupMode = computed(() => applyToGroup.value && modelGroupCount.value > 1 && canImportModels.value)

let pollTimer: ReturnType<typeof setInterval> | null = null
const pollingIntervalMs = 10_000
let accountsRequestId = 0
let pageLoadId = 0
let inspectionRequestId = 0

// 使巡检前已经发出的旧查询失效，避免响应晚到时覆盖巡检后的新数据。
function invalidatePendingRefreshes(): void {
  accountsRequestId++
  inspectionRequestId++
}

function loadDeviceVendors(): Promise<void> {
  if (vendorsRequest) return vendorsRequest
  vendorsLoading.value = true
  vendorsError.value = ''
  vendorsRequest = (async () => {
    try {
      deviceVendors.value = await Promise.resolve().then(() => fetchDeviceOAuthVendors())
      vendorsLoaded.value = true
    } catch (e) {
      vendorsLoaded.value = false
      vendorsError.value = `厂商清单加载失败：${(e as Error)?.message || '请稍后重试'}`
    } finally {
      vendorsLoading.value = false
      vendorsRequest = null
    }
  })()
  return vendorsRequest
}

async function loadAccounts(showError: boolean, onAccountsSettled?: () => void): Promise<void> {
  const accountsTask = loadAccountsRequest(showError).finally(() => onAccountsSettled?.())
  const vendorsTask = vendorsRequest ?? (vendorsLoaded.value || vendorsError.value ? Promise.resolve() : loadDeviceVendors())
  await Promise.allSettled([accountsTask, vendorsTask])
}

async function loadAccountsRequest(showError: boolean): Promise<void> {
  const requestId = ++accountsRequestId
  // Codex、Google、Kimi 与 xAI 账号合并展示；接口在功能开关关闭时返回 404。
  const [codexResult, googleResult, kimiResult, xaiResult, deviceResult] = await Promise.allSettled([
    api.listOAuthAccounts(),
    api.listGoogleAccounts(),
    api.listKimiAccounts(),
    api.listXaiAccounts(),
    fetchDeviceOAuthAccounts()
  ])
  if (requestId !== accountsRequestId) return

  if (codexResult.status === 'rejected'
    && (codexResult.reason as { status?: number }).status === 404) {
    featureDisabled.value = true
    return
  }
  if (codexResult.status === 'rejected') {
    if (showError) message.error((codexResult.reason as Error).message)
    return
  }

  const codexAccounts: UnifiedAccount[] = codexResult.value.map(acc => ({ ...acc, provider: 'codex' as const }))
  const googleAccounts: UnifiedAccount[] = googleResult.status === 'fulfilled'
    ? googleResult.value.map(toUnifiedGoogleAccount)
    : []
  if (googleResult.status === 'rejected' && showError) {
    message.error(`Google 账号加载失败：${(googleResult.reason as Error).message}`)
  }
  const kimiAccounts: UnifiedAccount[] = kimiResult.status === 'fulfilled'
    ? kimiResult.value.map(toUnifiedKimiAccount)
    : []
  if (kimiResult.status === 'rejected' && showError) {
    message.error(`Kimi 账号加载失败：${(kimiResult.reason as Error).message}`)
  }
  const xaiAccounts: UnifiedAccount[] = xaiResult.status === 'fulfilled'
    ? xaiResult.value.map(toUnifiedXaiAccount)
    : []
  if (xaiResult.status === 'rejected' && showError) {
    message.error(`Grok 账号加载失败：${(xaiResult.reason as Error).message}`)
  }

  // 通用厂商账号：并入统一卡片（厂商标签用各自 label；额度窗口复用卡片进度条）。
  const deviceAccounts: UnifiedAccount[] = deviceResult.status === 'fulfilled'
    ? deviceResult.value.map(acc => ({
        id: acc.id,
        displayName: acc.displayName,
        email: acc.email,
        accountId: null,
        planType: acc.planType,
        isEnabled: acc.isEnabled,
        isQuotaCooling: false,
        quotaCoolingUntil: null,
        lastQuotaCheckedAt: acc.lastQuotaCheckedAt,
        tokenExpiresAt: acc.tokenExpiresAt,
        createdAt: acc.createdAt,
        windows: acc.windows.map(w => ({
          id: w.id,
          label: w.label,
          usedPercent: w.usedPercent,
          resetLabel: w.resetLabel,
          resetAtUtc: w.resetAtUtc,
          limitWindowSeconds: w.limitWindowSeconds
        })),
        provider: acc.vendorKey,
        modelImportSupported: acc.modelImportSupported,
        accountKind: acc.vendorLabel,
        requiresReauth: acc.requiresReauth
      } as unknown as UnifiedAccount))
    : []

  accounts.value = [...codexAccounts, ...googleAccounts, ...kimiAccounts, ...xaiAccounts, ...deviceAccounts].sort(compareAccountsByProviderAndName)
  void Promise.allSettled(codexAccounts.map(async account => {
    try {
      const periods = await api.getCodexQuotaPeriods(account.id)
      if (requestId !== accountsRequestId) return
      quotaPeriods.value = { ...quotaPeriods.value, [account.id]: periods }
      quotaPeriodErrors.value = { ...quotaPeriodErrors.value, [account.id]: false }
    } catch {
      if (requestId === accountsRequestId) {
        quotaPeriods.value = { ...quotaPeriods.value, [account.id]: [] }
        quotaPeriodErrors.value = { ...quotaPeriodErrors.value, [account.id]: true }
      }
    }
  }))
  featureDisabled.value = false
  void loadNetwork()
}

async function loadInspection(force = false): Promise<void> {
  if (inspectionDisabled.value && !force) return
  // 巡检运行期间不读取中间状态，完成后由 handleRunInspection 统一刷新。
  if (inspectionRunning.value) return

  const requestId = ++inspectionRequestId
  inspectionStatusError.value = ''
  inspectionLastRunError.value = ''
  inspectionLogsError.value = ''
  const [statusResult, lastRunResult, logsResult] = await Promise.allSettled([
    api.getOAuthInspectionStatus(),
    api.getOAuthInspectionLastRun(),
    api.getOAuthInspectionLogs()
  ])

  if (requestId !== inspectionRequestId) return

  if (statusResult.status === 'fulfilled') {
    inspection.value = statusResult.value
    inspectionDisabled.value = false
  } else if (isInspectionDisabledError(statusResult.reason)) {
    inspection.value = null
    inspectionDisabled.value = true
  } else {
    inspectionStatusError.value = '巡检状态加载失败，请稍后重试。'
  }

  if (inspectionDisabled.value) return

  if (lastRunResult.status === 'fulfilled') {
    inspectionLastRun.value = lastRunResult.value
  } else {
    inspectionLastRunError.value = '上次巡检结果加载失败，当前保留上次成功数据。'
  }

  if (logsResult.status === 'fulfilled') {
    inspectionLogs.value = logsResult.value
  } else {
    inspectionLogsError.value = '巡检日志加载失败，当前保留上次成功数据。'
  }
}

async function load(): Promise<void> {
  loading.value = true
  featureDisabled.value = false
  const loadId = ++pageLoadId
  const tasks: Promise<void>[] = [loadAccounts(true, () => {
    if (pageLoadId === loadId) loading.value = false
  })]
  if (activeTab.value === 'inspection') {
    tasks.push(loadInspection(true))
  }
  await Promise.all(tasks)
}

let silentRefreshInFlight: Promise<void> | null = null

async function refreshSilently(force = false): Promise<void> {
  const inFlight = silentRefreshInFlight
  if (inFlight) {
    await inFlight
    // 巡检完成后的强制刷新必须在旧请求结束后重新发起一次。
    if (!force || (silentRefreshInFlight && silentRefreshInFlight !== inFlight)) return
  }

  const tasks: Promise<void>[] = [loadAccounts(false)]
  if (activeTab.value === 'inspection') {
    tasks.push(loadInspection())
  }
  const refresh: Promise<void> = Promise.all(tasks).then(() => undefined)
  silentRefreshInFlight = refresh
  try {
    await refresh
  } finally {
    if (silentRefreshInFlight === refresh) silentRefreshInFlight = null
  }
}

// —— Antigravity 卡片：仅展示 Google/Gemini 模型配额与关联站点流量统计 ——
const antigravityCardStats = ref<Record<string, AntigravityCardStats>>({})
const antigravitySiteIds = ref<Record<string, string | null>>({})
let antigravityStatsRequestId = 0

function antigravityGoogleWindows(acc: UnifiedAccount) {
  return filterAntigravityGoogleWindows(acc.windows)
}

function antigravityGoogleModels(acc: UnifiedAccount): string[] {
  return filterAntigravityGoogleModels(acc.selectedModels)
}

// —— WorkBuddy 卡片：三段积分进度条（积分 / 额外积分 / 积分合计） ——
const workBuddySummaries = computed<Record<string, WorkBuddyQuotaSummary>>(() => {
  const map: Record<string, WorkBuddyQuotaSummary> = {}
  for (const acc of accounts.value) {
    if (isWorkBuddyProvider(acc.provider)) {
      map[acc.id] = buildWorkBuddyQuotaSummary(acc.windows)
    }
  }
  return map
})

function workBuddyBarColor(remainingPercent: number): string {
  if (remainingPercent <= 0) return '#ef4444'
  if (remainingPercent <= 15) return '#f59e0b'
  return '#5b5ce6'
}

async function resolveAntigravitySitesSafe(
  targets: Array<{ id: string; displayName: string; email?: string | null }>
): Promise<Record<string, string | null>> {
  if (targets.length === 0) return {}
  try {
    const [allRes, visibleRes] = await Promise.allSettled([listSites(true), listSites(false)])
    const allSites = allRes.status === 'fulfilled' && Array.isArray(allRes.value) ? allRes.value : []
    const visibleSites = visibleRes.status === 'fulfilled' && Array.isArray(visibleRes.value) ? visibleRes.value : []
    if (allSites.length === 0) return {}
    return resolveAntigravitySiteIds(targets, allSites, visibleSites)
  } catch {
    return {}
  }
}

async function fetchAntigravityRangeSummarySafe(
  siteId: string,
  rangeType: AntigravityStatsRange
): Promise<AntigravityRangeStats | null> {
  try {
    const summary = await getUsageLogSummary({ siteId, rangeType })
    return toAntigravityRangeStats(summary)
  } catch {
    return null
  }
}

async function loadAntigravityStats(targets: UnifiedAccount[]): Promise<void> {
  if (targets.length === 0) return
  const requestId = ++antigravityStatsRequestId

  const nextState: Record<string, AntigravityCardStats> = { ...antigravityCardStats.value }
  for (const acc of targets) {
    const prev = nextState[acc.id]
    nextState[acc.id] = {
      siteId: prev?.siteId ?? antigravitySiteIds.value[acc.id] ?? null,
      day: prev?.day ?? null,
      week: prev?.week ?? null,
      loading: true,
      loaded: prev?.loaded ?? false,
      error: ''
    }
  }
  antigravityCardStats.value = nextState

  const resolvedMap = await resolveAntigravitySitesSafe(targets)
  if (requestId !== antigravityStatsRequestId) return
  antigravitySiteIds.value = { ...antigravitySiteIds.value, ...resolvedMap }

  // 限制并发，避免页面初次加载时同时发出过多统计请求
  const concurrency = 4
  for (let i = 0; i < targets.length; i += concurrency) {
    if (requestId !== antigravityStatsRequestId) return
    const batch = targets.slice(i, i + concurrency)
    await Promise.all(batch.map(async (acc) => {
      const siteId = resolvedMap[acc.id] ?? null
      if (!siteId) {
        if (requestId !== antigravityStatsRequestId) return
        antigravityCardStats.value = {
          ...antigravityCardStats.value,
          [acc.id]: { siteId: null, day: null, week: null, loading: false, loaded: true, error: '' }
        }
        return
      }
      const [day, week] = await Promise.all([
        fetchAntigravityRangeSummarySafe(siteId, 'day'),
        fetchAntigravityRangeSummarySafe(siteId, 'week')
      ])
      if (requestId !== antigravityStatsRequestId) return
      antigravityCardStats.value = {
        ...antigravityCardStats.value,
        [acc.id]: { siteId, day, week, loading: false, loaded: true, error: '' }
      }
    }))
  }
}

const antigravityAccountsSignature = computed(() =>
  accounts.value
    .filter(acc => acc.provider === 'antigravity')
    .map(acc => `${acc.id}:${acc.displayName}:${acc.email ?? ''}:${acc.lastQuotaCheckedAt ?? ''}:${(acc.selectedModels ?? []).length}`)
    .join('|')
)

watch(antigravityAccountsSignature, (sig) => {
  if (!sig) {
    antigravityCardStats.value = {}
    antigravitySiteIds.value = {}
    return
  }
  const targets = accounts.value.filter(acc => acc.provider === 'antigravity')
  void loadAntigravityStats(targets)
}, { flush: 'post' })

const antigravityStatsModal = ref(false)
const antigravityStatsAccount = ref<UnifiedAccount | null>(null)
const antigravityStatsRange = ref<AntigravityStatsRange>('day')
const antigravityStatsLoading = ref(false)
const antigravityStatsModelsLoading = ref(false)
const antigravityModalRefreshing = ref(false)
const antigravityModalSiteId = ref<string | null>(null)
const antigravityModalRanges = ref<Record<AntigravityStatsRange, AntigravityRangeStats | null>>({
  day: null,
  week: null,
  month: null,
  all: null
})
const antigravityModalModels = ref<AntigravityModelUsage[]>([])
const antigravityModalOmittedNonGoogle = ref(0)
const antigravityModalFromFallbackLogs = ref(false)
const antigravityModalLogsPartial = ref(false)
let antigravityModalRequestId = 0

function delayMs(ms: number): Promise<void> {
  return new Promise(resolve => setTimeout(resolve, ms))
}

async function fetchAnalyticsWithShortRetry(
  siteId: string,
  range: AntigravityStatsRange,
  requestId: number
) {
  const first = await getAnalyticsDashboard({ siteId, rangeType: range, protocolType: 'all' })
  if (requestId !== antigravityModalRequestId) return null
  if (first && 'modelDistribution' in first) return first
  if (first && 'status' in first && first.status === 'pending') {
    await delayMs(Math.min(first.retryAfterMs ?? 350, 500))
    if (requestId !== antigravityModalRequestId) return null
    const second = await getAnalyticsDashboard({ siteId, rangeType: range, protocolType: 'all' })
    if (requestId !== antigravityModalRequestId) return null
    if (second && 'modelDistribution' in second) return second
  }
  return null
}

async function loadAntigravityModalModels(siteId: string | null, range: AntigravityStatsRange, requestId: number): Promise<void> {
  if (!siteId) {
    antigravityModalModels.value = []
    antigravityModalOmittedNonGoogle.value = 0
    antigravityModalFromFallbackLogs.value = false
    antigravityModalLogsPartial.value = false
    antigravityStatsModelsLoading.value = false
    return
  }
  antigravityStatsModelsLoading.value = true
  try {
    try {
      const dashboard = await fetchAnalyticsWithShortRetry(siteId, range, requestId)
      if (requestId !== antigravityModalRequestId) return
      if (dashboard) {
        const parsed = buildAntigravityModelsFromAnalytics(dashboard, true)
        antigravityModalModels.value = parsed.models
        antigravityModalOmittedNonGoogle.value = parsed.omittedNonGoogleCount
        antigravityModalFromFallbackLogs.value = false
        antigravityModalLogsPartial.value = false
        return
      }
    } catch {
      // 看板接口繁忙或不可用时回退到日志明细聚合
    }

    if (requestId !== antigravityModalRequestId) return
    const logs = await listUsageLogs({ siteId, rangeType: range, page: 1, pageSize: 100 })
    if (requestId !== antigravityModalRequestId) return
    const items = logs?.items ?? []
    const parsed = buildAntigravityModelsFromLogs(items, true)
    antigravityModalModels.value = parsed.models
    antigravityModalOmittedNonGoogle.value = parsed.omittedNonGoogleCount
    antigravityModalFromFallbackLogs.value = true
    antigravityModalLogsPartial.value = (logs?.totalCount ?? items.length) > items.length
  } catch {
    if (requestId !== antigravityModalRequestId) return
    antigravityModalModels.value = []
    antigravityModalOmittedNonGoogle.value = 0
    antigravityModalFromFallbackLogs.value = false
    antigravityModalLogsPartial.value = false
  } finally {
    if (requestId === antigravityModalRequestId) {
      antigravityStatsModelsLoading.value = false
    }
  }
}

async function openAntigravityStats(account: UnifiedAccount): Promise<void> {
  const requestId = ++antigravityModalRequestId
  antigravityStatsAccount.value = account
  antigravityStatsRange.value = 'day'
  antigravityStatsModal.value = true

  const cached = antigravityCardStats.value[account.id]
  antigravityModalRanges.value = {
    day: cached?.day ?? null,
    week: cached?.week ?? null,
    month: null,
    all: null
  }
  antigravityModalModels.value = []
  antigravityModalOmittedNonGoogle.value = 0
  antigravityModalFromFallbackLogs.value = false
  antigravityModalLogsPartial.value = false

  antigravityStatsLoading.value = true
  let siteId = cached?.siteId ?? antigravitySiteIds.value[account.id] ?? null
  if (!siteId) {
    const resolved = await resolveAntigravitySitesSafe([account])
    if (requestId !== antigravityModalRequestId) return
    siteId = resolved[account.id] ?? null
    antigravitySiteIds.value = { ...antigravitySiteIds.value, [account.id]: siteId }
  }
  antigravityModalSiteId.value = siteId

  if (!siteId) {
    antigravityStatsLoading.value = false
    antigravityStatsModelsLoading.value = false
    return
  }

  const modelsPromise = loadAntigravityModalModels(siteId, antigravityStatsRange.value, requestId)
  const [day, week, month, all] = await Promise.all([
    fetchAntigravityRangeSummarySafe(siteId, 'day'),
    fetchAntigravityRangeSummarySafe(siteId, 'week'),
    fetchAntigravityRangeSummarySafe(siteId, 'month'),
    fetchAntigravityRangeSummarySafe(siteId, 'all')
  ])
  if (requestId !== antigravityModalRequestId) return
  antigravityModalRanges.value = { day, week, month, all }
  antigravityCardStats.value = {
    ...antigravityCardStats.value,
    [account.id]: { siteId, day, week, loading: false, loaded: true, error: '' }
  }
  antigravityStatsLoading.value = false
  await modelsPromise
}

function selectAntigravityStatsRange(range: AntigravityStatsRange): void {
  if (antigravityStatsRange.value === range && !antigravityStatsModelsLoading.value) return
  antigravityStatsRange.value = range
  const requestId = ++antigravityModalRequestId
  void loadAntigravityModalModels(antigravityModalSiteId.value, range, requestId)
}

async function refreshAntigravityModalAll(): Promise<void> {
  const acc = antigravityStatsAccount.value
  if (!acc || antigravityModalRefreshing.value) return
  antigravityModalRefreshing.value = true
  try {
    await api.refreshGoogleQuota(acc.id)
    await refreshSilently(true)
    const updated = accounts.value.find(item => item.id === acc.id)
    if (updated) antigravityStatsAccount.value = updated
    await openAntigravityStats(updated ?? acc)
    message.success('已刷新谷歌额度与流量统计')
  } catch (e) {
    message.error((e as Error).message || '刷新失败')
  } finally {
    antigravityModalRefreshing.value = false
  }
}

const ANTIGRAVITY_RANGE_LABELS: Array<{ key: AntigravityStatsRange; label: string }> = [
  { key: 'day', label: '今日' },
  { key: 'week', label: '本周' },
  { key: 'month', label: '本月' },
  { key: 'all', label: '累计全部' }
]

function googleKindOf(_provider?: ProviderKind): GoogleAccountKind {
  // GeminiCli 接入已下线，Google 账号仅剩 Antigravity 一种接入方式。
  return 'Antigravity'
}

// Kimi 设备码授权状态
const kimiDeviceCode = ref('')
const kimiServerSessionId = ref('')
const deviceFlowError = ref('')
const kimiUserCode = ref('')
const kimiVerificationUri = ref('')
const kimiVerificationUriComplete = ref('')
const kimiExpiresIn = ref(300)
const kimiCountdown = ref(300)
const kimiDeviceId = ref('')
let kimiPollTimer: ReturnType<typeof setInterval> | null = null
let kimiCountdownTimer: ReturnType<typeof setInterval> | null = null

function clearKimiDeviceFlow(): void {
  if (kimiPollTimer) {
    clearInterval(kimiPollTimer)
    kimiPollTimer = null
  }
  if (kimiCountdownTimer) {
    clearInterval(kimiCountdownTimer)
    kimiCountdownTimer = null
  }
  kimiDeviceCode.value = ''
  kimiServerSessionId.value = ''
  kimiUserCode.value = ''
  kimiVerificationUri.value = ''
  kimiVerificationUriComplete.value = ''
  kimiExpiresIn.value = 300
  kimiCountdown.value = 300
  kimiDeviceId.value = ''
}

// xAI 设备码授权状态（流程与 Kimi 同构：RFC 8628）
const xaiDeviceCode = ref('')
const xaiServerSessionId = ref('')
const xaiUserCode = ref('')
const xaiVerificationUri = ref('')
const xaiVerificationUriComplete = ref('')
const xaiExpiresIn = ref(600)
const xaiCountdown = ref(600)
let xaiPollTimer: ReturnType<typeof setInterval> | null = null
let xaiCountdownTimer: ReturnType<typeof setInterval> | null = null

function clearXaiDeviceFlow(): void {
  if (xaiPollTimer) {
    clearInterval(xaiPollTimer)
    xaiPollTimer = null
  }
  if (xaiCountdownTimer) {
    clearInterval(xaiCountdownTimer)
    xaiCountdownTimer = null
  }
  xaiDeviceCode.value = ''
  xaiServerSessionId.value = ''
  xaiUserCode.value = ''
  xaiVerificationUri.value = ''
  xaiVerificationUriComplete.value = ''
  xaiExpiresIn.value = 600
  xaiCountdown.value = 600
}

// 通用厂商登录会话（OAuth 弹窗内复用「授权链接 + 粘贴回调/轮询」区域）。
const deviceSessionId = ref('')
const deviceInstructions = ref('')
let devicePollTimer: ReturnType<typeof setInterval> | null = null

function clearDeviceFlow(): void {
  if (devicePollTimer) {
    clearInterval(devicePollTimer)
    devicePollTimer = null
  }
  deviceSessionId.value = ''
  deviceInstructions.value = ''
}

function clearAllDeviceFlows(): void {
  clearKimiDeviceFlow()
  clearXaiDeviceFlow()
  clearDeviceFlow()
}

function handleDeviceFlowPollError(error: unknown, clear: () => void, manual = false): void {
  const failure = error as { status?: number; errorCode?: string; message?: string; response?: { status?: number; data?: { errorCode?: string } } }
  const status = failure.status ?? failure.response?.status ?? 0
  const code = failure.errorCode ?? failure.response?.data?.errorCode ?? ''
  const terminal = (status >= 400 && status < 500 && status !== 408 && status !== 429)
    || /session|network|proxy|profile|isolation/.test(code)
    || /serverSessionId|会话.*(无效|过期)|登录.*过期/.test(failure.message ?? '')
  if (terminal) {
    clear()
    deviceFlowError.value = (failure.message || '登录会话或网络策略已失效') + '。登录已停止，请重新开始登录。'
    message.error(deviceFlowError.value)
  } else if (manual) message.error(failure.message || '授权检查失败，请稍后重试')
}

function formatSeconds(secs: number): string {
  const m = Math.floor(secs / 60)
  const s = secs % 60
  return `${m}:${s < 10 ? '0' : ''}${s}`
}

function openOAuthModal(provider: string = 'codex'): void {
  if (!canOperateAccount(provider)) return
  reauthorizeAccount.value = null
  oauthProvider.value = provider
  legacyNetworkConfirmed.value = false
  deviceFlowError.value = ''
  oauthNetworkSelection.value = { mode: 0 }
  oauthUrl.value = ''
  oauthCallbackInput.value = ''
  oauthDisplayName.value = ''
  clearAllDeviceFlows()
  oauthModal.value = true
}

function openCodexReauthorization(account: UnifiedAccount): void {
  openOAuthModal('codex')
  reauthorizeAccount.value = account
}

async function handleStartOAuth(): Promise<void> {
  if (!canOperateAccount(oauthProvider.value)) return
  if (!reauthorizeAccount.value && (networkLoadState.value === 'loading' || networkLoadState.value === 'error' || (networkLoadState.value === 'legacy' && !legacyNetworkConfirmed.value))) {
    message.warning(networkLoadState.value === 'loading' ? '网络策略正在加载' : networkError.value || '请先确认网络策略')
    return
  }
  if (!reauthorizeAccount.value && networkReady.value && !networkSelectionValid(oauthNetworkSelection.value)) { message.warning('请选择有效网络出口'); return }
  const networkSelection = !reauthorizeAccount.value && networkReady.value ? oauthNetworkSelection.value : undefined
  oauthStartLoading.value = true
  deviceFlowError.value = ''
  clearAllDeviceFlows()
  try {
    const deviceVendor = deviceVendorOf(oauthProvider.value)
    if (deviceVendor) {
      const result = await startDeviceOAuthSignIn(deviceVendor.vendorKey, networkSelection)
      deviceSessionId.value = result.sessionId
      deviceInstructions.value = result.instructions
      oauthUrl.value = result.authorizeUrl
      oauthCallbackInput.value = ''
      // 3 秒自动轮询（粘贴回调流自动轮询无害：后端返回 pending）。
      devicePollTimer = setInterval(() => void pollDeviceSignIn(false), 3000)
    } else if (oauthProvider.value === 'kimi') {
      const result = await api.startKimiDeviceFlow(undefined, networkSelection)
      kimiDeviceCode.value = result.deviceCode
      kimiServerSessionId.value = result.serverSessionId ?? ''
      kimiUserCode.value = result.userCode
      kimiVerificationUri.value = result.verificationUri
      kimiVerificationUriComplete.value = result.verificationUriComplete
      kimiExpiresIn.value = result.expiresIn
      kimiCountdown.value = result.expiresIn
      kimiDeviceId.value = result.deviceId

      kimiCountdownTimer = setInterval(() => {
        if (kimiCountdown.value > 0) {
          kimiCountdown.value--
        } else {
          clearKimiDeviceFlow()
          message.warning('Kimi 授权码已过期，请重新开始登录')
        }
      }, 1000)

      kimiPollTimer = setInterval(async () => {
        if (!kimiDeviceCode.value || !oauthModal.value) return
        try {
          const pollRes = await api.pollKimiToken(
            kimiDeviceCode.value,
            kimiDeviceId.value || undefined,
            oauthDisplayName.value.trim() || undefined,
            kimiServerSessionId.value || undefined
          )
          if (pollRes.status === 'success') {
            clearKimiDeviceFlow()
            message.success('Kimi OAuth 登录成功')
            oauthModal.value = false
            await load()
          } else if (pollRes.status === 'error') {
            clearKimiDeviceFlow()
            message.error(pollRes.errorDescription || 'Kimi 授权失败')
          }
        } catch (e) {
          handleDeviceFlowPollError(e, clearKimiDeviceFlow)
        }
      }, (result.interval || 5) * 1000)
    } else if (oauthProvider.value === 'xai') {
      const result = await api.startXaiDeviceFlow(networkSelection)
      xaiDeviceCode.value = result.deviceCode
      xaiServerSessionId.value = result.serverSessionId ?? ''
      xaiUserCode.value = result.userCode
      xaiVerificationUri.value = result.verificationUri
      xaiVerificationUriComplete.value = result.verificationUriComplete
      xaiExpiresIn.value = result.expiresIn
      xaiCountdown.value = result.expiresIn

      xaiCountdownTimer = setInterval(() => {
        if (xaiCountdown.value > 0) {
          xaiCountdown.value--
        } else {
          clearXaiDeviceFlow()
          message.warning('Grok 授权码已过期，请重新开始登录')
        }
      }, 1000)

      xaiPollTimer = setInterval(async () => {
        if (!xaiDeviceCode.value || !oauthModal.value) return
        try {
          const pollRes = await api.pollXaiToken(
            xaiDeviceCode.value,
            oauthDisplayName.value.trim() || undefined,
            xaiServerSessionId.value || undefined
          )
          if (pollRes.status === 'success') {
            clearXaiDeviceFlow()
            message.success('Grok OAuth 登录成功')
            oauthModal.value = false
            await load()
          } else if (pollRes.status === 'error') {
            clearXaiDeviceFlow()
            message.error(pollRes.errorDescription || 'Grok 授权失败')
          }
        } catch (e) {
          handleDeviceFlowPollError(e, clearXaiDeviceFlow)
        }
      }, (result.interval || 5) * 1000)
    } else {
      const result = oauthProvider.value === 'codex'
        ? await api.startOAuth(networkSelection, reauthorizeAccount.value?.id)
        : await api.startGoogleOAuth(googleKindOf(oauthProvider.value), networkSelection)
      oauthUrl.value = result.url
      oauthCallbackInput.value = ''
    }
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    oauthStartLoading.value = false
  }
}

async function pollDeviceSignIn(manual: boolean): Promise<void> {
  // 单飞：手动检查与 3 秒自动轮询并发会竞争同一登录会话（Kiro 二段 state 错配风险）。
  if (oauthLoading.value) return
  if (!deviceSessionId.value || !oauthModal.value) return
  oauthLoading.value = true
  try {
    const result = await pollDeviceOAuthSignIn(
      deviceSessionId.value,
      oauthDisplayName.value.trim() || undefined,
      oauthCallbackInput.value.trim() || undefined
    )
    if (result.status === 'pending' && result.nextUrl) {
      // 多段登录（如 Kiro 的 AWS Builder ID）：换第二段授权地址。
      oauthUrl.value = result.nextUrl
      oauthCallbackInput.value = ''
      if (result.message) message.info(result.message)
      else message.info('请继续完成第二段授权')
    } else if (result.status === 'success') {
      clearDeviceFlow()
      message.success('登录成功，账号已创建')
      oauthModal.value = false
      await load()
    } else if (result.status === 'failed') {
      clearDeviceFlow()
      message.error(result.error || '登录失败')
    } else if (manual) {
      message.info(result.message || '尚未完成授权，请继续')
    }
  } catch (e) {
    handleDeviceFlowPollError(e, clearDeviceFlow, manual)
  } finally {
    oauthLoading.value = false
  }
}

async function handleManualCheckDeviceAuth(): Promise<void> {
  const isXai = oauthProvider.value === 'xai'
  const deviceCode = isXai ? xaiDeviceCode.value : kimiDeviceCode.value
  if (!deviceCode) return
  oauthLoading.value = true
  try {
    const pollRes = isXai
      ? await api.pollXaiToken(xaiDeviceCode.value, oauthDisplayName.value.trim() || undefined, xaiServerSessionId.value || undefined)
      : await api.pollKimiToken(
          kimiDeviceCode.value,
          kimiDeviceId.value || undefined,
          oauthDisplayName.value.trim() || undefined,
          kimiServerSessionId.value || undefined
        )
    if (pollRes.status === 'success') {
      clearAllDeviceFlows()
      message.success(isXai ? 'Grok OAuth 登录成功' : 'Kimi OAuth 登录成功')
      oauthModal.value = false
      await load()
    } else if (pollRes.status === 'pending') {
      message.info('尚未检测到授权确认，请在浏览器中确认后重试')
    } else if (pollRes.status === 'slow_down') {
      message.warning('操作过于频繁，请稍候重试')
    } else {
      clearAllDeviceFlows()
      deviceFlowError.value = pollRes.errorDescription || '授权未成功，请重新开始登录'
      message.error(deviceFlowError.value)
    }
  } catch (e) {
    handleDeviceFlowPollError(e, clearAllDeviceFlows, true)
  } finally {
    oauthLoading.value = false
  }
}

async function handleCompleteOAuth(): Promise<void> {
  if (deviceVendorOf(oauthProvider.value)) {
    await pollDeviceSignIn(true)
    return
  }
  if (oauthProvider.value === 'kimi' || oauthProvider.value === 'xai') {
    await handleManualCheckDeviceAuth()
    return
  }
  if (!oauthCallbackInput.value.trim()) { message.warning('请粘贴回调 URL'); return }
  oauthLoading.value = true
  try {
    if (oauthProvider.value === 'codex') {
      await api.completeOAuth(oauthCallbackInput.value.trim(), oauthDisplayName.value.trim() || undefined)
    } else {
      await api.completeGoogleOAuth(
        googleKindOf(oauthProvider.value),
        oauthCallbackInput.value.trim(),
        oauthDisplayName.value.trim() || undefined
      )
    }
    message.success(reauthorizeAccount.value ? '重新登录成功，已更新原账号' : 'OAuth 登录成功')
    oauthModal.value = false
    await load()
  } catch (e) {
    if (reauthorizeAccount.value) {
      oauthUrl.value = ''
      oauthCallbackInput.value = ''
      message.error(`${(e as Error).message}。请重新开始登录。`)
    } else message.error((e as Error).message)
  } finally { oauthLoading.value = false }
}

async function handleToggle(acc: UnifiedAccount): Promise<void> {
  if (!canOperateAccount(acc.provider)) return
  try {
    if (deviceVendorOf(acc.provider)) {
      await toggleDeviceOAuthAccount(acc.id, !acc.isEnabled)
    } else if (acc.provider === 'codex') {
      await api.toggleOAuthAccount(acc.id)
    } else if (acc.provider === 'antigravity') {
      await api.toggleGoogleAccount(acc.id, !acc.isEnabled)
    } else if (acc.provider === 'kimi') {
      await api.toggleKimiAccount(acc.id, !acc.isEnabled)
    } else if (acc.provider === 'xai') {
      await api.toggleXaiAccount(acc.id, !acc.isEnabled)
    }
    acc.isEnabled = !acc.isEnabled
  } catch (e) { message.error((e as Error).message) }
}
async function handleRefreshQuota(acc: UnifiedAccount): Promise<void> {
  if (!canOperateAccount(acc.provider)) return
  try {
    if (deviceVendorOf(acc.provider)) {
      await refreshDeviceOAuthQuota(acc.id)
      message.success('已刷新额度')
    } else if (acc.provider === 'codex') {
      await api.refreshOAuthQuota(acc.id)
      message.success('已刷新额度')
    } else if (acc.provider === 'antigravity') {
      await api.refreshGoogleQuota(acc.id)
      message.success('已刷新额度')
    } else if (acc.provider === 'kimi') {
      await api.refreshKimiQuota(acc.id)
      message.success('已刷新额度')
    } else if (acc.provider === 'xai') {
      await api.refreshXaiQuota(acc.id)
      message.success('已刷新额度')
    }
    await load()
  } catch (e) { message.error((e as Error).message) }
}
async function handleDelete(acc: UnifiedAccount): Promise<void> {
  if (!canOperateAccount(acc.provider)) return
  if (deviceVendorOf(acc.provider)) {
    await deleteDeviceOAuthAccount(acc.id)
  } else if (acc.provider === 'codex') {
    await api.deleteOAuthAccount(acc.id)
  } else if (acc.provider === 'antigravity') {
    await api.deleteGoogleAccount(acc.id)
  } else if (acc.provider === 'kimi') {
    await api.deleteKimiAccount(acc.id)
  } else if (acc.provider === 'xai') {
    await api.deleteXaiAccount(acc.id)
  }
  message.success('已删除账号')
  await load()
  // 号池收口：成员账号删除后同步全部池（清掉指向已删站点的生成规则）。
  try { await syncAllAccountPools() } catch { /* 最佳努力 */ }
}
async function handleRunInspection(force: boolean): Promise<void> {
  if (inspectionRunning.value) return
  inspectionRunning.value = true
  // 真实巡检开始前作废已发出的轮询请求，防止旧账号列表/巡检详情回写。
  invalidatePendingRefreshes()
  let succeeded = false
  try {
    inspectionLastRun.value = await api.runOAuthInspection(force)
    succeeded = true
    message.success(force ? '真实巡检已完成' : '手动巡检已完成')
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    inspectionRunning.value = false
  }
  // 先结束运行态，再读取账号、状态和日志，确保巡检后的最新数据完整回显。
  if (succeeded) await refreshSilently(true)
}

// 编辑（重命名 + 修改凭证）
function openEdit(acc: UnifiedAccount): void {
  if (!canUseVendorCatalog.value || !canOperateAccount(acc.provider)) return
  editAccount.value = acc
  editDisplayName.value = acc.displayName
  editRefreshToken.value = ''
  editPartialError.value = ''
  editNetworkConflict.value = false
  editNetworkOriginal.value = networkSummary(acc)
  editNetworkSelection.value = editNetworkOriginal.value ? { ...editNetworkOriginal.value.networkSelection } : undefined
  editModal.value = true
}
async function rebaseEditNetwork(): Promise<void> {
  if (!editAccount.value) return
  await loadNetwork()
  const latest = networkSummary(editAccount.value)
  if (!latest || networkError.value) { message.error('无法读取最新网络策略，请稍后重试'); return }
  // Explicit user action keeps their pending selection but uses the freshly reviewed revision.
  editNetworkOriginal.value = latest
  editNetworkConflict.value = false
  editPartialError.value = '已载入最新网络策略；请核对待保存选择后再次保存。账户资料尚未提交。'
}
async function handleSaveEdit(): Promise<void> {
  if (!canUseVendorCatalog.value || (editAccount.value && !canOperateAccount(editAccount.value.provider))) return
  if (editNetworkConflict.value) { message.warning('网络策略已变化，请先确认基于最新策略重新编辑'); return }
  if (!editAccount.value || !editDisplayName.value.trim()) { message.warning('名称不能为空'); return }
  if (networkReady.value && editNetworkSelection.value && !networkSelectionValid(editNetworkSelection.value)) { message.warning('请选择有效代理方案'); return }
  editLoading.value = true
  editPartialError.value = ''
  let networkSaved = false
  let credentialsStarted = false
  try {
    // Save a repaired network first so credential refresh cannot reuse a broken old profile.
    const original = editNetworkOriginal.value
    const selected = editNetworkSelection.value
    if (networkReady.value && selected && (!original || selected.mode !== original.networkSelection.mode || (selected.proxyProfileId ?? null) !== (original.networkSelection.proxyProfileId ?? null))) {
      const saved = await saveAccountNetworkPolicy(networkIdentity(editAccount.value), selected, original?.revision)
      networkSummaries.value[networkKey(editAccount.value)] = saved
      editNetworkOriginal.value = saved
      networkSaved = true
    }
    credentialsStarted = true
    if (editAccount.value.provider === 'codex') {
      const result = await api.updateOAuthAccount(
        editAccount.value.id,
        editDisplayName.value.trim(),
        editRefreshToken.value || undefined
      )
      if (result.message) {
        message.warning(result.message)
      }
    } else if (editAccount.value.provider === 'antigravity') {
      await api.updateGoogleAccount(
        editAccount.value.id,
        editDisplayName.value.trim(),
        editRefreshToken.value || undefined
      )
    } else if (editAccount.value.provider === 'kimi') {
      await api.updateKimiAccount(
        editAccount.value.id,
        editDisplayName.value.trim(),
        editRefreshToken.value || undefined
      )
    } else if (editAccount.value.provider === 'xai') {
      await api.updateXaiAccount(
        editAccount.value.id,
        editDisplayName.value.trim(),
        editRefreshToken.value || undefined
      )
    } else if (deviceVendorOf(editAccount.value.provider)) {
      const renamed = editDisplayName.value.trim() !== editAccount.value.displayName
      await updateDeviceOAuthAccount(
        editAccount.value.id,
        renamed ? editDisplayName.value.trim() : undefined,
        editRefreshToken.value || undefined
      )
      // Final success is shown only after the independent network write succeeds.
    }
    message.success('账户更改已保存')
    editRefreshToken.value = ''
    editModal.value = false
    await load()
  } catch (e) {
    const failure = e as { message?: string; status?: number; errorCode?: string }
    if (!credentialsStarted && (failure.status === 409 || failure.errorCode === 'account_network_revision_conflict')) {
      editNetworkConflict.value = true
      // Invalidate the captured revision, but keep all dirty fields until explicit rebase/reopen.
      editNetworkOriginal.value = undefined
      await loadNetwork()
      editPartialError.value = '网络策略已被其他操作修改，未提交账户资料。已刷新策略和代理选项；请核对后明确选择基于最新策略重新编辑。'
    } else if (networkSaved) {
      editPartialError.value = '网络配置已保存，账号资料更新失败：' + (failure.message || '未知错误') + '。网络配置不会回滚；账号资料可能部分保存，请核对后重试。'
    } else {
      editPartialError.value = (credentialsStarted ? '账号资料更新失败：' : '网络策略保存失败，未提交账号资料：') + (failure.message || '未知错误')
    }
    message.error(editPartialError.value)
  } finally { editLoading.value = false }
}

// 手动刷新 access_token（兜底手段：自动刷新未生效时用此恢复）
async function handleManualRefreshToken(): Promise<void> {
  if (!editAccount.value) return
  editTokenRefreshing.value = true
  try {
    if (editAccount.value.provider === 'codex') {
      await api.refreshOAuthToken(editAccount.value.id)
    } else if (editAccount.value.provider === 'kimi') {
      await api.refreshKimiToken(editAccount.value.id)
    } else if (editAccount.value.provider === 'xai') {
      await api.refreshXaiToken(editAccount.value.id)
    }
    message.success('Token 已刷新')
    // 刷新后更新当前编辑的账号对象和列表，让用户看到新的过期时间
    await load()
    if (editAccount.value) {
      const updated = accounts.value.find(a => a.id === editAccount.value!.id)
      if (updated) editAccount.value = updated
    }
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    editTokenRefreshing.value = false
  }
}

// 重置额度信用（仅 Codex）
async function openResetCredit(acc: UnifiedAccount): Promise<void> {
  if (acc.provider !== 'codex') return
  resetCreditAccount.value = acc
  resetCreditInfo.value = null
  resetCreditModal.value = true
  resetCreditLoading.value = true
  try {
    const info = await api.getResetCredits(acc.id)
    resetCreditInfo.value = info
    if (!info.success) {
      message.error(info.error || '重置信用加载失败')
    }
  } catch (e) { message.error((e as Error).message) } finally { resetCreditLoading.value = false }
}
async function handleConsumeResetCredit(): Promise<void> {
  if (!resetCreditAccount.value || resetCreditSubmitting.value) return
  resetCreditSubmitting.value = true
  try {
    await api.consumeResetCredit(resetCreditAccount.value.id)
    message.success('手动重置额度成功')
    resetCreditModal.value = false
    await load()
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    resetCreditSubmitting.value = false
  }
}

// 拉取/导入模型
async function openFetchModels(acc: UnifiedAccount): Promise<void> {
  if (!canFetchModelsProvider(acc.provider)) return
  modelAccount.value = acc
  modelList.value = []
  checkedModels.value = []
  applyToGroup.value = false
  modelModal.value = true
  modelLoading.value = true
  try {
    modelSearch.value = ''
    let models: OAuthRemoteModelItem[] = []
    if (deviceVendorOf(acc.provider)) {
      models = (await fetchDeviceOAuthModels(acc.id)).map(m => ({
        remoteModelName: m.remoteModelName,
        displayName: m.displayName,
        existingMappingId: m.existingMappingId,
        isEnabled: m.isEnabled,
        existingDisplayName: m.existingDisplayName
      }))
    } else if (acc.provider === 'codex') {
      const result = await api.fetchOAuthModels(acc.id)
      models = result.models
      // 远端分层目录刷新结果提示：变更成功提示；失败警告（不影响本次拉取）。
      if (result.catalogChanged) {
        message.success(result.catalogNote || '远端模型目录已刷新')
      } else if (result.catalogRefreshed === false && result.catalogNote) {
        message.warning(result.catalogNote)
      }
    } else if (acc.provider === 'antigravity') {
      models = await api.fetchGoogleModels(acc.id)
    } else if (acc.provider === 'kimi') {
      models = await api.fetchKimiModels(acc.id)
    } else if (acc.provider === 'xai') {
      models = await api.fetchXaiModels(acc.id)
    }
    modelList.value = models.map(model => ({
      ...model,
      alias: model.existingDisplayName && model.existingDisplayName !== model.remoteModelName
        ? model.existingDisplayName
        : ''
    }))
    const previouslyEnabled = models
      .filter(model => (
        model.existingMappingId
          ? model.isEnabled
          : false
      ))
      .map(model => model.remoteModelName)

    if (!canImportModels.value) {
      checkedModels.value = []
    } else if (previouslyEnabled.length > 0 || models.some(model => model.existingMappingId)) {
      checkedModels.value = previouslyEnabled
    } else {
      // 新账号不预选模型，由用户明确选择需要导入的条目。
      checkedModels.value = []
    }
  } catch (e) { message.error((e as Error).message) } finally { modelLoading.value = false }
}

function toggleVisibleModels(checked: boolean): void {
  const visibleNames = filteredModelList.value.map(
    model => model.remoteModelName
  )
  if (checked) {
    checkedModels.value = Array.from(new Set([
      ...checkedModels.value,
      ...visibleNames
    ]))
  } else {
    checkedModels.value = checkedModels.value.filter(
      name => !visibleNames.includes(name)
    )
  }
}
async function handleImportModels(): Promise<void> {
  if (!modelAccount.value || !canSubmitModelSync.value) { message.warning('暂无可同步的模型或账号无关联聊天站点'); return }
  if (modelAccount.value.provider === 'codex' && checkedModels.value.length === 0) {
    message.warning('请选择要导入的模型')
    return
  }
  modelLoading.value = true
  try {
    const checked = new Set(checkedModels.value)
    const keptEnabled = modelList.value.filter(m => m.existingMappingId && m.isEnabled && !checked.has(m.remoteModelName)).map(m => m.remoteModelName)
    const selections: OAuthModelSelection[] = modelList.value.map(model => ({
      remoteModelName: model.remoteModelName,
      displayName: model.alias.trim() || model.remoteModelName,
      selected: checked.has(model.remoteModelName)
    }))
    if (modelGroupMode.value) {
      // 兼容旧批量接口：未验证权限的其他账号会被跳过并提示。
      let summary: { succeeded: number; failed: number }
      if (deviceVendorOf(modelAccount.value.provider)) {
        summary = await batchApplyDeviceModels(
          modelAccount.value.id,
          selections.map(m => ({ remoteModelName: m.remoteModelName, displayName: m.displayName, selected: m.selected }))
        )
      } else if (modelAccount.value.provider === 'codex') {
        summary = await api.batchApplyOAuthModels(modelAccount.value.id, selections)
        if (keptEnabled.length > 0) {
          message.info(`Codex 只导入勾选项：${keptEnabled.length} 个已启用的既有映射保持启用（未勾选不会停用）`)
        }
      } else if (modelAccount.value.provider === 'antigravity') {
        summary = await api.batchApplyGoogleModels(modelAccount.value.id, selections)
      } else if (modelAccount.value.provider === 'kimi') {
        summary = await api.batchApplyKimiModels(modelAccount.value.id, selections)
      } else if (modelAccount.value.provider === 'xai') {
        summary = await api.batchApplyXaiModels(modelAccount.value.id, selections)
      } else {
        throw new Error('该厂商不支持导入模型')
      }
      if (summary.failed > 0) {
        message.warning(`已应用到 ${summary.succeeded} 个账号，${summary.failed} 个未同步：账号模型权限可能不同，请逐账号拉取并同步`)
      } else {
        message.success(`已应用到 ${summary.succeeded} 个账号`)
      }
    } else if (deviceVendorOf(modelAccount.value.provider)) {
      await importSelectedDeviceModels(
        modelAccount.value.id,
        selections.map(m => ({ remoteModelName: m.remoteModelName, displayName: m.displayName, selected: m.selected }))
      )
      message.success(`已同步 ${checkedModels.value.length} 个启用模型`)
    } else if (modelAccount.value.provider === 'codex') {
      await api.importSelectedOAuthModels(modelAccount.value.id, selections)
      if (keptEnabled.length > 0) {
        message.info(`Codex 只导入勾选项：${keptEnabled.length} 个已启用的既有映射保持启用（未勾选不会停用）`)
      }
      message.success(`已导入 ${checkedModels.value.length} 个模型`)
    } else if (modelAccount.value.provider === 'antigravity') {
      await api.importSelectedGoogleModels(modelAccount.value.id, selections)
      message.success(`已同步 ${checkedModels.value.length} 个启用模型`)
    } else if (modelAccount.value.provider === 'kimi') {
      await api.importSelectedKimiModels(modelAccount.value.id, selections)
      message.success(`已同步 ${checkedModels.value.length} 个启用模型`)
    } else if (modelAccount.value.provider === 'xai') {
      await api.importSelectedXaiModels(modelAccount.value.id, selections)
      message.success(`已同步 ${checkedModels.value.length} 个启用模型`)
    } else {
      throw new Error('该厂商不支持导入模型')
    }
    modelModal.value = false
    await load()
    // 号池收口：模型映射变更后同步全部池（无池时是空操作，失败不阻断）。
    try { await syncAllAccountPools() } catch { /* 最佳努力 */ }
  } catch (e) { message.error((e as Error).message) } finally { modelLoading.value = false }
}

function openImportCredential(provider: string = 'codex'): void {
  importProvider.value = provider
  // Import may update an existing account: omission must preserve its policy.
  importNetworkSelection.value = undefined
  importJsonText.value = ''
  importFiles.value = []
  importFailures.value = []
  importModal.value = true
}

function closeImportCredential(): void {
  importJsonText.value = ''
  importFiles.value = []
  importFailures.value = []
  importModal.value = false
}

function handleCredentialFiles(event: Event): void {
  const input = event.target as HTMLInputElement
  importFiles.value = Array.from(input.files ?? [])
}

async function handleImportCredential(): Promise<void> {
  if (importFiles.value.length === 0 && !importJsonText.value.trim()) {
    message.warning('请选择凭证文件或粘贴凭证 JSON')
    return
  }
  if (networkReady.value && importNetworkSelection.value && !networkSelectionValid(importNetworkSelection.value)) { message.warning('请选择有效网络出口'); return }
  const networkSelection = networkReady.value ? importNetworkSelection.value : undefined
  importLoading.value = true
  importFailures.value = []
  try {
    let result: { successes: unknown[]; failures: OAuthCredentialImportFailure[] }
    if (importProvider.value === 'codex') {
      const codexResult = importFiles.value.length > 0
        ? await api.importCredentialFiles(importFiles.value, networkSelection)
        : await api.importCredential(importJsonText.value.trim(), networkSelection)
      result = codexResult
    } else if (importProvider.value === 'kimi') {
      const kimiResult = importFiles.value.length > 0
        ? await api.importKimiCredentialFiles(importFiles.value, networkSelection)
        : await api.importKimiCredential(importJsonText.value.trim(), networkSelection)
      result = kimiResult
    } else if (importProvider.value === 'xai') {
      // xAI 凭证仅支持粘贴 JSON（grok auth.json 或平铺 token），文件走 Kimi/Codex。
      if (!importJsonText.value.trim()) {
        message.warning('请粘贴 Grok 凭证 JSON（auth.json 或平铺 access_token/refresh_token）')
        return
      }
      result = await api.importXaiCredential(importJsonText.value.trim(), networkSelection)
    } else {
      // Google 凭证：仅支持粘贴 JSON（需含 refresh_token），文件导入走 Codex。
      if (!importJsonText.value.trim()) {
        message.warning('请粘贴 gcli2api 凭证 JSON（需包含 refresh_token 字段）')
        return
      }
      result = await api.importGoogleCredential(googleKindOf(importProvider.value), importJsonText.value.trim(), networkSelection)
    }
    importJsonText.value = ''
    importFiles.value = []
    importFailures.value = result.failures

    if (result.failures.length > 0) {
      if (result.successes.length > 0) {
        message.warning(`成功导入 ${result.successes.length} 个，失败 ${result.failures.length} 个`)
        await load()
      } else {
        message.error('凭证导入失败')
      }
      return
    }

    message.success(`成功导入 ${result.successes.length} 个凭证`)
    importModal.value = false
    await load()
  } catch (e) { message.error((e as Error).message) } finally { importLoading.value = false }
}

function beginExportCredentials(): void {
  selectedExportAccountIds.value = []
  exportMode.value = true
}

function cancelExportCredentials(): void {
  selectedExportAccountIds.value = []
  exportMode.value = false
}

function toggleExportAccount(id: string, checked: boolean): void {
  selectedExportAccountIds.value = checked
    ? Array.from(new Set([...selectedExportAccountIds.value, id]))
    : selectedExportAccountIds.value.filter(accountId => accountId !== id)
}

function downloadCredential(
  credential: api.OAuthExportCredential,
  index: number
): void {
  const identity = String(
    credential.email
    || credential.account_id
    || credential.display_name
    || index + 1
  ).replace(/[^a-zA-Z0-9._-]+/g, '_')
  const blob = new Blob(
    [JSON.stringify(credential, null, 2)],
    { type: 'application/json' }
  )
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = `oauth_credential_${identity}.json`
  link.click()
  URL.revokeObjectURL(url)
}

async function handleExportCredentials(): Promise<void> {
  if (selectedExportAccountIds.value.length === 0) {
    message.warning('请选择要导出的账号')
    return
  }
  exportLoading.value = true
  try {
    const selectedAccounts = accounts.value.filter(a => selectedExportAccountIds.value.includes(a.id))
    const codexIds = selectedAccounts.filter(a => a.provider === 'codex').map(a => a.id)
    const kimiIds = selectedAccounts.filter(a => a.provider === 'kimi').map(a => a.id)

    const allCredentials: api.OAuthExportCredential[] = []
    if (codexIds.length > 0) {
      const res = await api.exportCredentials(codexIds)
      if (res.credentials) allCredentials.push(...res.credentials)
    }
    if (kimiIds.length > 0) {
      const res = await api.exportKimiCredentials(kimiIds)
      if (res.credentials) allCredentials.push(...res.credentials)
    }

    allCredentials.forEach(downloadCredential)
    message.success(`已导出 ${allCredentials.length} 个凭证文件`)
    cancelExportCredentials()
  } catch (e) {
    message.error((e as Error).message)
  } finally {
    exportLoading.value = false
  }
}

async function copyText(text: string): Promise<void> {
  if (!text) return
  if (window.isSecureContext && navigator.clipboard) {
    try {
      await navigator.clipboard.writeText(text)
      message.success('已复制到剪贴板')
      return
    } catch {
      // HTTP 或权限受限时使用传统复制方式。
    }
  }
  const textarea = document.createElement('textarea')
  textarea.value = text
  textarea.style.position = 'fixed'
  textarea.style.left = '-9999px'
  document.body.appendChild(textarea)
  textarea.select()
  try {
    document.execCommand('copy')
    message.success('已复制到剪贴板')
  } catch {
    message.error('复制失败，请手动复制')
  } finally {
    document.body.removeChild(textarea)
  }
}

function formatTokenExpiryShort(value: string | null | undefined): string {
  if (!value) return ''
  const d = new Date(value)
  if (Number.isNaN(d.getTime())) return value
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear() % 100}/${pad(d.getMonth() + 1)}/${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

function formatDateTime(value: string | null | undefined): string {
  if (!value) return '从未'
  return new Date(value).toLocaleString('zh-CN')
}

function isTokenExpired(expiresAt: string | null | undefined): boolean {
  if (!expiresAt) return false
  return new Date(expiresAt).getTime() <= Date.now()
}

const tokenExpiryWarningWindowMs = 24 * 60 * 60 * 1000

function isTokenExpiringSoon(expiresAt: string | null | undefined): boolean {
  if (!expiresAt) return false
  const expires = new Date(expiresAt).getTime()
  const now = Date.now()
  // 低于 1 天视为即将过期，卡片上标红提醒
  return expires > now && expires <= now + tokenExpiryWarningWindowMs
}

function formatBeijingTime(value: string | null | undefined): string {
  if (!value) return '—'
  return new Date(value).toLocaleString('zh-CN', {
    timeZone: 'Asia/Shanghai',
    hour12: false
  })
}

function formatQuotaPercent(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(Number(value))) return '-'
  return `${Math.round(Number(value))}%`
}

function formatInspectionPercent(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(Number(value))) return '-'
  return `${Number(value).toFixed(1)}%`
}

function formatInspectionWindows(item: OAuthInspectionAccountResult): string {
  if (item.windows && item.windows.length > 0) {
    return item.windows
      .map(window => `${window.label} ${formatInspectionPercent(window.usedPercent)}`)
      .join(' · ')
  }

  const fallback = [
    item.fiveHourUsedPercent == null ? null : `5 小时 ${formatInspectionPercent(item.fiveHourUsedPercent)}`,
    item.weeklyUsedPercent == null ? null : `周额度 ${formatInspectionPercent(item.weeklyUsedPercent)}`
  ].filter(Boolean)
  return fallback.length > 0 ? fallback.join(' · ') : '-'
}

interface InspectionDisplayRow {
  model: string
  quota: string
}

function inspectionRows(item: OAuthInspectionAccountResult): InspectionDisplayRow[] {
  if (item.providerKey === 'google') {
    // Antigravity 额度按桶展示（Claude/GPT-OSS 系列、Gemini 系列），每个桶一行
    return (item.windows ?? []).map(window => ({
      model: window.label,
      quota: `${formatInspectionPercent(window.usedPercent)}${window.resetLabel ? ` · 于 ${window.resetLabel}` : ''}`
    }))
  }

  const quota = formatInspectionWindows(item)
  return quota === '-' ? [] : [{ model: '账号额度', quota }]
}

function accountStatusLabel(acc: OAuthAccount): string {
  if ((acc as UnifiedAccount).requiresReauth) return '需重新登录'
  if (acc.disabledByUpstream) return '上游403禁用'
  if (acc.isQuotaCooling) return '冷却中'
  return acc.isEnabled ? '正常' : '已禁用'
}

function accountStatusType(acc: OAuthAccount): 'success' | 'warning' | 'default' | 'error' {
  if ((acc as UnifiedAccount).requiresReauth) return 'error'
  if (acc.disabledByUpstream) return 'warning'
  if (acc.isQuotaCooling) return 'warning'
  return acc.isEnabled ? 'success' : 'default'
}

// 额度进度条颜色
function quotaColor(percent: number | null | undefined): 'success' | 'warning' | 'error' {
  if (percent == null) return 'success'
  if (percent < 20) return 'error'
  if (percent < 50) return 'warning'
  return 'success'
}

watch(activeTab, (tab) => {
  const nextHash = tab === 'inspection' ? '#inspection' : '#accounts'
  if (tab === 'inspection') {
    if (exportMode.value) cancelExportCredentials()
    void loadInspection(true)
  }
  if (route.hash !== nextHash) {
    void router.replace({ hash: nextHash })
  }
})

watch(() => route.hash, () => {
  activeTab.value = getOAuthTabFromHash()
})
watch(() => route.query.tab, () => {
  activeTab.value = getOAuthTabFromHash()
})

onMounted(() => {
  void load()
  pollTimer = setInterval(() => {
    if (document.visibilityState === 'visible') {
      void refreshSilently()
    }
  }, pollingIntervalMs)
})
onUnmounted(() => {
  if (pollTimer) clearInterval(pollTimer)
  clearAllDeviceFlows()
  invalidatePendingRefreshes()
})
</script>

<template>
  <div class="page-container oauth-page">
    <PageHeader title="OAuth 管理" subtitle="管理 OAuth 登录账号、凭证导入、额度、巡检与自动禁用">
      <template #actions>
        <template v-if="!exportMode">
          <NButtonGroup size="small">
            <NButton size="small" :secondary="accountViewMode !== 'card'" :type="accountViewMode === 'card' ? 'primary' : 'default'" title="卡片视图" @click="accountViewMode = 'card'">卡片</NButton>
            <NButton size="small" :secondary="accountViewMode !== 'table'" :type="accountViewMode === 'table' ? 'primary' : 'default'" title="表格视图" @click="accountViewMode = 'table'">表格</NButton>
          </NButtonGroup>

          <NSelect
            :value="providerFilter"
            :disabled="!canUseVendorCatalog"
            @update:value="setProviderFilter"
            :options="providerFilterSelectOptions"
            :render-label="renderProviderFilterLabel"
            size="small"
            style="width: 170px"
          />
          <NSelect
            v-model:value="accountStatusFilter"
            :options="accountStatusFilterOptions"
            class="oauth-status-filter"
            size="small"
            style="width: 110px"
          />
          <NButton v-if="networkReady" size="small" secondary @click="networkBatchErrors = []; networkBatchModal = true">批量网络策略</NButton>
          <NButton size="small" secondary :disabled="codexAccountCount === 0" @click="beginExportCredentials">导出凭证</NButton>
          <NDropdown trigger="click" :options="loginDropdownOptions" @select="handleSelectLoginProvider">
            <NButton size="small" type="primary">＋ OAuth 登录</NButton>
          </NDropdown>
          <NDropdown trigger="click" :options="importDropdownOptions" @select="handleSelectImportProvider">
            <NButton size="small" secondary type="primary">上传凭证</NButton>
          </NDropdown>
        </template>
      </template>
    </PageHeader>
    <NAlert v-if="vendorsLoading" type="info">厂商清单加载中，编辑和筛选暂不可用</NAlert>
    <NAlert v-else-if="vendorsError" type="error">
      {{ vendorsError }} <NButton size="small" @click="loadDeviceVendors">重试</NButton>
    </NAlert>
    <NAlert v-else-if="vendorsLoaded && deviceVendors.length === 0" type="warning">暂无可选厂商</NAlert>
    <NSpin :show="loading">
      <NTabs v-model:value="activeTab" type="line" animated>
        <NTabPane name="accounts" tab="账号额度">
          <div v-if="exportMode" class="oauth-export-toolbar">
            <strong>已选中 {{ selectedExportAccountIds.length }} 个账号
            <span v-if="pine && accountKeyword.trim()" class="pine-caption">当前筛选：{{ accountKeyword }}</span></strong>
            <NButton size="small" type="warning" :loading="exportLoading" :disabled="selectedExportAccountIds.length === 0" @click="handleExportCredentials">下载凭证 JSON</NButton>
            <NButton size="small" secondary @click="cancelExportCredentials">取消</NButton>
          </div>
          <NAlert v-if="networkError" type="warning">{{ networkError }} <NButton size="tiny" @click="loadNetwork">重试</NButton></NAlert>
          <template v-if="pine && !featureDisabled && !exportMode && !loading">
            <PineSummary :items="[
              ['全部账号', accounts.length], ['已启用', accounts.filter(a => a.isEnabled).length, 'good'],
              ['额度冷却', accounts.filter(a => a.isQuotaCooling).length, 'warn'], ['需重新授权', accounts.filter(a => a.requiresReauth).length, 'bad']
            ]" />
            <div v-if="accounts.length" class="pine-tools">
              <h3>账号列表 <small>{{ filteredAccounts.length }} / {{ accounts.length }}</small></h3>
              <NInput v-model:value="accountKeyword" class="pine-search" clearable placeholder="搜索账号、邮箱或套餐" />
            </div>
          </template>
          <div class="oauth-stack">
            <NEmpty v-if="featureDisabled" description="OAuth 功能未开启，请在系统设置中开启" />
            <NEmpty v-else-if="accounts.length === 0" description="暂无 OAuth 账号，可使用右上角 OAuth 登录或导入凭证" />

            <template v-else>

              <NEmpty v-if="filteredAccounts.length === 0" description="当前筛选条件暂无账号" />
              <!-- 表格视图：与卡片二选一（视图切换在顶部），操作与卡片同源 -->
              <NDataTable
                v-else-if="accountViewMode === 'table'"
                class="oauth-data-table"
                :columns="accountTableColumns"
                :data="accountTableRows"
                :row-key="(row: AccountTableRow) => row.id"
                size="small"
                :bordered="false"
                :max-height="680"
                :scroll-x="networkReady ? 1400 : 1245"
              />
              <div v-else class="oauth-grid" :class="{ 'export-mode': exportMode }">
              <article
                v-for="acc in filteredAccounts"
                :key="acc.id"
                class="oauth-card"
                :class="{ disabled: !acc.isEnabled, selected: selectedExportAccountIds.includes(acc.id), 'oauth-card-codex': acc.provider === 'codex', 'oauth-card-antigravity': acc.provider === 'antigravity', 'oauth-card-workbuddy': isWorkBuddyProvider(acc.provider) }"
                @click="exportMode && (acc.provider === 'codex' || acc.provider === 'kimi') && toggleExportAccount(acc.id, !selectedExportAccountIds.includes(acc.id))"
              >
                <NCheckbox
                  v-if="exportMode && (acc.provider === 'codex' || acc.provider === 'kimi')"
                  class="oauth-export-checkbox"
                  :checked="selectedExportAccountIds.includes(acc.id)"
                  @click.stop
                  @update:checked="(checked: boolean) => toggleExportAccount(acc.id, checked)"
                />
                <div class="oauth-card-header">
                  <span v-if="pine" class="pine-avatar" aria-hidden="true">{{ (acc.displayName || acc.provider).slice(0, 1).toUpperCase() }}</span>
                  <div class="oauth-card-header-main">
                    <div class="oauth-account-name">
                      <span :style="acc.requiresReauth ? { color: '#e5484d' } : undefined">{{ acc.displayName }}</span>
                      <span v-if="networkReady" class="oauth-network-badge" :class="{ blocked: networkSummary(acc)?.blockReason }" :title="`网络：${networkLabel(acc)}`">网络：{{ networkLabel(acc) }}</span>
                    </div>
                    <div class="oauth-account-email">
                      {{ acc.email || '' }}
                      <button
                        v-if="acc.provider === 'codex' && (acc.resetCreditsAvailableCount ?? 0) > 0"
                        type="button"
                        class="oauth-reset-credits-hint"
                        title="点击查看详情"
                        @click.stop="openResetCredit(acc)"
                      >
                        剩余 {{ acc.resetCreditsAvailableCount }} 次手动重置
                      </button>
                    </div>
                    <div class="oauth-badges">
                      <NTag size="small" :type="providerTagType(acc)" :bordered="false">{{ providerLabel(acc) }}</NTag>
                      <NTag size="small" :type="accountStatusType(acc)" :bordered="false">{{ accountStatusLabel(acc) }}</NTag>
                      <span v-if="acc.planType" class="oauth-plan">{{ acc.planType }}</span>
                      <span v-if="acc.creditAmount != null" class="oauth-plan">积分 {{ acc.creditAmount }}</span>
                      <!-- Kimi 的 access_token 官方即约 15 分钟一换（后台自动续期），常驻红色预警没有参考价值 -->
                      <span
                        v-if="acc.tokenExpiresAt"
                        class="oauth-token-expiry"
                        :class="{
                          'oauth-token-expired': acc.provider !== 'kimi' && isTokenExpired(acc.tokenExpiresAt),
                          'oauth-token-warning': acc.provider !== 'kimi' && isTokenExpiringSoon(acc.tokenExpiresAt)
                        }"
                      >
                        Token：{{ formatDateTime(acc.tokenExpiresAt) }}
                      </span>
                    </div>
                    <div v-if="acc.projectId" class="oauth-project-id">项目：{{ acc.projectId }}</div>
                  </div>
                </div>

                <div v-if="acc.provider === 'antigravity'" class="oauth-ag-panel">
                  <div class="oauth-ag-models-row">
                    <template v-if="antigravityGoogleModels(acc).length > 0">
                      <div class="oauth-ag-model-chips">
                        <span
                          v-for="modelName in antigravityGoogleModels(acc).slice(0, 2)"
                          :key="modelName"
                          class="oauth-ag-model-chip"
                          :title="modelName"
                        >{{ modelName }}</span>
                        <NPopover v-if="antigravityGoogleModels(acc).length > 2" trigger="hover" placement="top">
                          <template #trigger>
                            <span class="oauth-ag-model-more">+{{ antigravityGoogleModels(acc).length - 2 }}</span>
                          </template>
                          <div class="oauth-ag-model-popover">
                            <div class="oauth-ag-model-popover-title">已启用 Google / Gemini 模型（{{ antigravityGoogleModels(acc).length }}）</div>
                            <div class="oauth-ag-model-popover-list">
                              <span v-for="m in antigravityGoogleModels(acc)" :key="m" class="oauth-ag-model-chip">{{ m }}</span>
                            </div>
                          </div>
                        </NPopover>
                      </div>
                    </template>
                    <button
                      v-else
                      type="button"
                      class="oauth-ag-models-empty"
                      @click.stop="openFetchModels(acc)"
                    >暂无 Gemini 模型 · 导入 ›</button>
                    <span
                      v-if="antigravityCardStats[acc.id]?.week?.totalCostUsd != null && antigravityCardStats[acc.id]!.week!.totalCostUsd! > 0"
                      class="oauth-ag-cost-pill"
                      :title="`本周估算 ${formatTotalCost(antigravityCardStats[acc.id]!.week!.totalCostUsd)}`"
                    >本周 {{ formatTotalCost(antigravityCardStats[acc.id]!.week!.totalCostUsd) }}</span>
                  </div>

                  <div v-if="antigravityGoogleWindows(acc).length > 0" class="oauth-ag-quota-list">
                    <div
                      v-for="w in antigravityGoogleWindows(acc)"
                      :key="w.id"
                      class="oauth-ag-quota-item"
                    >
                      <div class="oauth-ag-quota-head">
                        <span class="oauth-ag-quota-name">
                          <i
                            class="oauth-ag-quota-dot"
                            :class="remainingQuotaPercent(w.usedPercent) != null ? quotaColor(remainingQuotaPercent(w.usedPercent)!) : 'success'"
                          ></i>
                          {{ w.label }}
                        </span>
                        <div class="oauth-ag-quota-right">
                          <span v-if="w.resetLabel" class="oauth-ag-quota-reset">{{ compactResetLabel(w.resetLabel) }}</span>
                          <span
                            class="oauth-ag-quota-percent"
                            :class="remainingQuotaPercent(w.usedPercent) != null ? quotaColor(remainingQuotaPercent(w.usedPercent)!) : 'muted'"
                          >{{ remainingQuotaPercent(w.usedPercent) != null ? `${remainingQuotaPercent(w.usedPercent)}%` : '—' }}</span>
                        </div>
                      </div>
                      <NProgress
                        v-if="remainingQuotaPercent(w.usedPercent) != null"
                        :percentage="remainingQuotaPercent(w.usedPercent)!"
                        :status="quotaColor(remainingQuotaPercent(w.usedPercent)!)"
                        :show-indicator="false"
                        :height="6"
                        :border-radius="4"
                      />
                      <div v-else class="oauth-ag-quota-empty-bar">暂无进度数据，请刷新额度</div>
                    </div>
                  </div>
                  <div v-else class="oauth-ag-quota-empty">
                    <span>暂无 Gemini 额度数据</span>
                    <small>点击下方刷新按钮获取最新谷歌配额</small>
                  </div>

                  <button
                    type="button"
                    class="oauth-ag-traffic-card"
                    @click.stop="openAntigravityStats(acc)"
                  >
                    <div class="oauth-ag-traffic-metrics">
                      <div class="oauth-ag-metric">
                        <span class="oauth-ag-metric-label">今日请求</span>
                        <strong class="oauth-ag-metric-value">
                          {{ antigravityCardStats[acc.id]?.day ? `${formatCompactCount(antigravityCardStats[acc.id]!.day!.totalRequests)} 次` : (antigravityCardStats[acc.id]?.loading ? '…' : '0 次') }}
                        </strong>
                      </div>
                      <div class="oauth-ag-metric">
                        <span class="oauth-ag-metric-label">今日 Token</span>
                        <strong class="oauth-ag-metric-value">
                          {{ antigravityCardStats[acc.id]?.day ? formatPeriodTokens(antigravityCardStats[acc.id]!.day!.totalTokens) : (antigravityCardStats[acc.id]?.loading ? '…' : '0') }}
                        </strong>
                      </div>
                      <div class="oauth-ag-metric">
                        <span class="oauth-ag-metric-label">今日金额</span>
                        <strong class="oauth-ag-metric-value accent">
                          {{ antigravityCardStats[acc.id]?.day?.totalCostUsd != null ? formatTotalCost(antigravityCardStats[acc.id]!.day!.totalCostUsd) : (antigravityCardStats[acc.id]?.loading ? '…' : formatTotalCost(0)) }}
                        </strong>
                      </div>
                    </div>
                    <div class="oauth-ag-traffic-foot">
                      <span class="oauth-ag-traffic-sub">
                        <template v-if="antigravityCardStats[acc.id]?.week">
                          本周 {{ formatCompactCount(antigravityCardStats[acc.id]!.week!.totalRequests) }} 次 · {{ formatPeriodTokens(antigravityCardStats[acc.id]!.week!.totalTokens) }} · 成功率 {{ Math.round(antigravityCardStats[acc.id]!.week!.successRate) }}%
                        </template>
                        <template v-else-if="antigravityCardStats[acc.id]?.loading">
                          正在加载流量统计…
                        </template>
                        <template v-else-if="antigravityCardStats[acc.id]?.loaded && !antigravityCardStats[acc.id]?.siteId">
                          点击查看额度详情
                        </template>
                        <template v-else>
                          查看流量统计与谷歌模型明细
                        </template>
                      </span>
                      <span class="oauth-period-arrow">流量与额度 ›</span>
                    </div>
                  </button>
                </div>

                <div v-else-if="isWorkBuddyProvider(acc.provider)" class="oauth-wb-panel">
                  <template v-if="workBuddySummaries[acc.id]?.mode === 'three-bars'">
                    <div class="oauth-wb-group">
                      <div
                        v-for="bar in workBuddySummaries[acc.id].bars.slice(0, 2)"
                        :key="bar.id"
                        class="oauth-wb-bar"
                      >
                        <div class="oauth-wb-bar-head">
                          <span class="oauth-wb-bar-title">{{ bar.title }}</span>
                          <span class="oauth-wb-bar-stat">
                            <strong>{{ bar.displayValue }}</strong>
                            <span class="oauth-wb-sep">·</span>
                            <span :class="{ 'wb-empty': bar.total <= 0 }">{{ bar.percentText }}</span>
                          </span>
                        </div>
                        <NProgress
                          :percentage="bar.total > 0 ? bar.remainingPercent : 0"
                          :color="bar.total > 0 ? workBuddyBarColor(bar.remainingPercent) : '#9ca3af'"
                          :show-indicator="false"
                          :height="6"
                          :border-radius="4"
                        />
                        <div v-if="bar.resetText || bar.paceText || bar.expiryText" class="oauth-wb-bar-sub">
                          <template v-if="bar.resetText">{{ bar.resetText }}</template>
                          <template v-if="bar.resetText && bar.paceText"> · </template>
                          <template v-if="bar.paceText">{{ bar.paceText }}</template>
                          <template v-if="(bar.resetText || bar.paceText) && bar.expiryText"> · </template>
                          <template v-if="bar.expiryText">{{ bar.expiryText }}</template>
                        </div>
                      </div>
                    </div>

                    <div
                      v-if="workBuddySummaries[acc.id].bars[2]"
                      class="oauth-wb-total-card"
                    >
                      <div class="oauth-wb-bar">
                        <div class="oauth-wb-bar-head">
                          <span class="oauth-wb-bar-title">{{ workBuddySummaries[acc.id].bars[2].title }}</span>
                          <span class="oauth-wb-bar-stat">
                            <strong>{{ workBuddySummaries[acc.id].bars[2].displayValue }}</strong>
                            <span class="oauth-wb-sep">·</span>
                            <span>{{ workBuddySummaries[acc.id].bars[2].percentText }}</span>
                          </span>
                        </div>
                        <NProgress
                          :percentage="workBuddySummaries[acc.id].bars[2].total > 0 ? workBuddySummaries[acc.id].bars[2].remainingPercent : 0"
                          :color="workBuddySummaries[acc.id].bars[2].total > 0 ? workBuddyBarColor(workBuddySummaries[acc.id].bars[2].remainingPercent) : '#9ca3af'"
                          :show-indicator="false"
                          :height="7"
                          :border-radius="4"
                        />
                        <div
                          v-if="workBuddySummaries[acc.id].bars[2].resetText || workBuddySummaries[acc.id].bars[2].paceText || workBuddySummaries[acc.id].bars[2].expiryText"
                          class="oauth-wb-bar-sub oauth-wb-total-sub"
                        >
                          <span v-if="workBuddySummaries[acc.id].bars[2].resetText || workBuddySummaries[acc.id].bars[2].paceText">
                            {{ [workBuddySummaries[acc.id].bars[2].resetText, workBuddySummaries[acc.id].bars[2].paceText].filter(Boolean).join(' · ') }}
                          </span>
                          <span v-if="workBuddySummaries[acc.id].bars[2].expiryText">
                            {{ workBuddySummaries[acc.id].bars[2].expiryText }}
                          </span>
                        </div>
                      </div>
                    </div>
                  </template>

                  <template v-else-if="workBuddySummaries[acc.id]?.mode === 'enterprise' && workBuddySummaries[acc.id].enterpriseBar">
                    <div class="oauth-wb-total-card">
                      <div class="oauth-wb-bar">
                        <div class="oauth-wb-bar-head">
                          <span class="oauth-wb-bar-title">{{ workBuddySummaries[acc.id].enterpriseBar!.title }}</span>
                          <span class="oauth-wb-bar-stat">
                            <strong>{{ workBuddySummaries[acc.id].enterpriseBar!.displayValue }}</strong>
                            <span class="oauth-wb-sep">·</span>
                            <span>{{ workBuddySummaries[acc.id].enterpriseBar!.percentText }}</span>
                          </span>
                        </div>
                        <NProgress
                          :percentage="workBuddySummaries[acc.id].enterpriseBar!.remainingPercent"
                          :color="workBuddyBarColor(workBuddySummaries[acc.id].enterpriseBar!.remainingPercent)"
                          :show-indicator="false"
                          :height="7"
                          :border-radius="4"
                        />
                      </div>
                    </div>
                  </template>

                  <template v-else-if="workBuddySummaries[acc.id]?.mode === 'legacy-packages'">
                    <div class="oauth-wb-total-card oauth-wb-legacy-box">
                      <div class="oauth-wb-bar-head">
                        <span class="oauth-wb-bar-title">当前剩余总积分（{{ workBuddySummaries[acc.id].legacyPackageCount }} 个资源包）</span>
                        <span class="oauth-wb-bar-stat"><strong>{{ workBuddySummaries[acc.id].legacyRemainTotal }} 积分</strong></span>
                      </div>
                      <div class="oauth-wb-bar-sub">
                        <template v-if="workBuddySummaries[acc.id].legacyNearestExpiry">最近到期：{{ workBuddySummaries[acc.id].legacyNearestExpiry }} · </template>
                        点击下方刷新额度加载三段积分进度条
                      </div>
                    </div>
                  </template>

                  <div v-else class="oauth-wb-empty">
                    <span>暂无 WorkBuddy 积分数据</span>
                    <small>点击下方刷新按钮获取「积分 / 额外积分 / 积分合计」三段进度</small>
                  </div>
                </div>

                <div v-else-if="acc.windows && acc.windows.length > 0" class="oauth-windows-container">
                  <div v-for="w in acc.windows" :key="w.id" class="oauth-window" :class="{ 'no-progress': w.usedPercent == null }">
                    <div class="oauth-window-label">{{ w.label }}</div>
                    <template v-if="w.usedPercent != null">
                      <NProgress
                        :percentage="Math.max(0, 100 - Math.round(Number(w.usedPercent)))"
                        :status="quotaColor(100 - Number(w.usedPercent))"
                        :show-indicator="false"
                        :height="6"
                        :border-radius="3"
                      />
                      <span class="oauth-window-percent">{{ Math.max(0, 100 - Math.round(Number(w.usedPercent))) }}%</span>
                    </template>
                    <template v-else>
                      <span class="oauth-window-percent oauth-window-no-bar">—</span>
                    </template>
                    <div v-if="w.resetLabel" class="oauth-window-reset">于 {{ w.resetLabel }}</div>
                    <button v-if="acc.provider === 'codex' && currentPeriod(acc, w.id)" class="oauth-period-trigger" type="button" @click.stop="openQuotaPeriods(acc)">
                      <span>本周期 Token</span><strong>{{ formatPeriodTokens(currentPeriod(acc, w.id)!.totalTokens) }}</strong><span class="oauth-period-arrow">查看 ›</span>
                    </button>
                    <button v-else-if="acc.provider === 'codex' && /^(five-hour|weekly|monthly|window-[12])$/.test(w.id)" class="oauth-period-unavailable" type="button" @click.stop="openQuotaPeriods(acc)">{{ quotaPeriodErrors[acc.id] ? '周期用量加载失败 · 查看' : '周期用量等待额度刷新 · 查看' }}</button>
                  </div>
                </div>
                <div v-else class="oauth-window-placeholder">
                  {{ acc.lastQuotaCheckedAt ? '暂无额度数据' : '未刷新额度，点击下方「刷新额度」获取' }}
                </div>

                <div v-if="!exportMode" class="oauth-card-meta">
                  <div class="oauth-source-meta">
                    <div v-if="acc.lastQuotaCheckedAt">刷新时间：{{ formatDateTime(acc.lastQuotaCheckedAt) }}</div>
                  </div>
                  <div class="oauth-card-actions">
                    <NButton v-if="acc.provider === 'codex' && acc.requiresReauth" class="oauth-icon-button primary" circle secondary title="重新登录原账号" aria-label="重新登录原账号" :disabled="!canOperateAccount(acc.provider)" @click="openCodexReauthorization(acc)">
                      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 12a9 9 0 1 0 3-6.7" /><polyline points="3 3 3 9 9 9" /><path d="M12 8v4l3 2" /></svg>
                    </NButton>
                    <NButton class="oauth-icon-button" circle secondary title="刷新额度" aria-label="刷新额度" :disabled="!canOperateAccount(acc.provider)" @click="handleRefreshQuota(acc)">
                      <svg viewBox="0 0 24 24" aria-hidden="true"><polyline points="23 4 23 10 17 10" /><path d="M20.49 15a9 9 0 1 1-2.12-9.36L23 10" /></svg>
                    </NButton>
                    <NButton class="oauth-icon-button" circle secondary :title="acc.isEnabled ? '禁用账号' : '启用账号'" :aria-label="acc.isEnabled ? '禁用账号' : '启用账号'" :disabled="!canOperateAccount(acc.provider)" @click="handleToggle(acc)">
                      <svg v-if="acc.isEnabled" viewBox="0 0 24 24" aria-hidden="true"><line x1="18" y1="6" x2="6" y2="18" /><line x1="6" y1="6" x2="18" y2="18" /></svg>
                      <svg v-else viewBox="0 0 24 24" aria-hidden="true"><polyline points="20 6 9 17 4 12" /></svg>
                    </NButton>
                    <NButton class="oauth-icon-button primary" circle secondary title="编辑账号" aria-label="编辑账号" :disabled="!canUseVendorCatalog || !canOperateAccount(acc.provider)" @click="openEdit(acc)">
                      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7" /><path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z" /></svg>
                    </NButton>
                    <NButton v-if="canFetchModelsProvider(acc.provider)" class="oauth-icon-button info" circle secondary title="拉取模型" aria-label="拉取模型" @click="openFetchModels(acc)">
                      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" /><polyline points="7 10 12 15 17 10" /><line x1="12" y1="15" x2="12" y2="3" /></svg>
                    </NButton>
                    <NPopconfirm @positive-click="handleDelete(acc)">
                      <template #trigger>
                        <NButton class="oauth-icon-button danger" circle secondary title="删除账号" aria-label="删除账号" :disabled="!canOperateAccount(acc.provider)">
                          <svg viewBox="0 0 24 24" aria-hidden="true"><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /></svg>
                        </NButton>
                      </template>
                      删除账号「{{ acc.displayName }}」？关联站点和路由会一并清理。
                    </NPopconfirm>
                  </div>
                </div>
              </article>
              </div>
            </template>
          </div>
        </NTabPane>

        <NTabPane name="inspection" tab="巡检">
          <div v-if="inspectionDisabled" class="inspection-empty-state">
            <NEmpty description="OAuth 巡检功能未开启" />
            <NButton size="small" secondary @click="loadInspection(true)">重新检测</NButton>
          </div>
          <div v-else-if="!inspection" class="inspection-empty-state">
            <NEmpty :description="inspectionStatusError || '正在加载巡检状态'" />
            <NButton size="small" secondary @click="loadInspection(true)">重试</NButton>
          </div>
          <div v-else class="inspection-workspace">
            <NAlert v-if="inspectionStatusError" type="error" :show-icon="false">
              巡检状态刷新失败，当前显示上次成功状态。
            </NAlert>
            <NCard class="inspection-card" size="small">
              <div class="inspection-content">
                <div class="inspection-main">
                  <NTag :type="inspection.isRunning || inspectionRunning ? 'warning' : 'success'" :bordered="false">
                    {{ inspection.isRunning || inspectionRunning ? '巡检中' : '空闲' }}
                  </NTag>
                  <div>
                    <div class="inspection-title">OAuth 巡检状态</div>
                    <div class="inspection-meta">上次完成：{{ formatDateTime(inspection.lastFinishedAt) }}</div>
                  </div>
                </div>
                <div class="inspection-actions">
                  <span v-if="inspection.nextScheduledAt" class="inspection-meta">下次：{{ formatDateTime(inspection.nextScheduledAt) }}</span>
                  <NButton size="small" :loading="inspectionRunning" @click="handleRunInspection(false)">手动巡检</NButton>
                  <NButton size="small" type="primary" :loading="inspectionRunning" @click="handleRunInspection(true)">真实巡检</NButton>
                  <NButton size="small" secondary :disabled="inspectionRunning" @click="loadInspection()">刷新状态</NButton>
                </div>
              </div>
            </NCard>

            <NAlert v-if="inspectionLastRunError" type="error" :show-icon="false">
              {{ inspectionLastRunError }}
            </NAlert>
            <NCard v-if="inspectionLastRun" title="上次巡检结果" size="small">
              <div class="inspection-summary-grid">
                <div><span>保留</span><strong>{{ inspectionLastRun.keepCount }}</strong></div>
                <div><span>禁用</span><strong>{{ inspectionLastRun.disableCount }}</strong></div>
                <div><span>启用</span><strong>{{ inspectionLastRun.enableCount }}</strong></div>
                <div><span>缓存命中</span><strong>{{ inspectionLastRun.cacheCount }}</strong></div>
                <div><span>真实刷新</span><strong>{{ inspectionLastRun.realRefreshCount }}</strong></div>
              </div>
              <div class="inspection-run-meta">
                {{ inspectionLastRun.autoTriggered ? '自动巡检' : '手动巡检' }} ·
                {{ inspectionLastRun.forcedRefresh ? '强制真实刷新' : '允许使用缓存' }} ·
                完成于 {{ formatDateTime(inspectionLastRun.finishedAt) }}
              </div>
              <div class="inspection-table-scroll">
                <div class="inspection-table">
                  <div class="inspection-table-head">
                    <span>账号</span><span>模型</span><span>额度</span><span>来源</span><span>动作</span><span>原因</span>
                  </div>
                  <template v-for="item in inspectionLastRun.accounts" :key="`${item.providerKey ?? 'account'}-${item.accountId}`">
                    <div v-for="row in inspectionRows(item)" :key="`${item.accountId}-${row.model}`" class="inspection-table-row">
                      <strong>{{ item.displayName }}</strong>
                      <span class="inspection-model-name">{{ row.model }}</span>
                      <span>{{ row.quota }}</span>
                      <NTag size="tiny" :bordered="false">{{ item.fromCache ? '缓存' : '实时' }}</NTag>
                      <NTag size="tiny" :type="item.action === 'disable' ? 'error' : item.action === 'enable' ? 'success' : 'default'" :bordered="false">{{ inspectionActionLabel(item.action) }}</NTag>
                      <span class="inspection-reason">{{ item.reason }}</span>
                    </div>
                  </template>
                  <div v-if="inspectionLastRun.accounts.every(item => inspectionRows(item).length === 0)" class="inspection-empty-row">
                    暂无已拉取模型的额度
                  </div>
                </div>
              </div>
            </NCard>

            <NCard title="巡检日志" size="small">
              <NAlert v-if="inspectionLogsError" type="error" :show-icon="false">
                {{ inspectionLogsError }}
              </NAlert>
              <NEmpty v-if="inspectionLogs.length === 0 && !inspectionLogsError" description="暂无巡检日志" size="small" />
              <div v-if="inspectionLogs.length > 0" class="inspection-log-list">
                <div v-for="(log, idx) in inspectionLogs" :key="`${log.at}-${idx}`" class="inspection-log-row">
                  <span>{{ formatDateTime(log.at) }}</span>
                  <NTag size="tiny" :bordered="false">{{ log.category }}</NTag>
                  <strong>{{ log.message }}</strong>
                </div>
              </div>
            </NCard>
          </div>
        </NTabPane>
        </NTabs>
    </NSpin>

    <!-- OAuth 弹窗：保持旧页面“先填写名称，再开始登录”的操作顺序；按厂商展示对应流程。 -->
    <NModal v-model:show="oauthModal" :title="reauthorizeAccount ? `重新登录 - ${reauthorizeAccount.displayName}` : `OAuth 登录 - ${providerLabelOf(oauthProvider)}`" preset="card" style="width: 720px; max-width: 92vw" :mask-closable="false" @after-leave="clearAllDeviceFlows">
      <NAlert v-if="reauthorizeAccount" type="info" style="margin-bottom: 12px">请登录原账号并选择原工作空间。身份匹配后更新原账号，保留已有配置与统计；网络连接沿用原账号策略。</NAlert>
      <div v-if="!reauthorizeAccount" class="oauth-form-group">
        <p class="oauth-form-label">账号显示名称（可选）</p>
        <NInput v-model:value="oauthDisplayName" :placeholder="oauthProvider === 'kimi' ? '留空则默认 Kimi 账号' : oauthProvider === 'xai' ? '留空则默认 Grok 账号' : '留空则用邮箱'" />
      </div>
      <NAlert v-if="!reauthorizeAccount && networkError" type="warning">{{ networkError }} <NButton size="tiny" @click="loadNetwork">重试</NButton></NAlert>
      <NCheckbox v-if="!reauthorizeAccount && networkLoadState === 'legacy'" v-model:checked="legacyNetworkConfirmed">确认使用旧网络路径</NCheckbox>
      <AccountNetworkSelector v-if="!reauthorizeAccount && networkReady" v-model="oauthNetworkSelection" :options="networkOptions" :disabled="oauthStartLoading || !!oauthUrl || !!kimiDeviceCode || !!xaiDeviceCode" style="margin-bottom: 16px" />
      <NButton type="primary" :loading="oauthStartLoading" @click="handleStartOAuth">
        {{ (oauthProvider === 'kimi' && kimiUserCode) || (oauthProvider === 'xai' && xaiUserCode) ? '重新获取验证码' : '开始登录' }}
      </NButton>

      <NAlert v-if="deviceFlowError" type="error" style="margin-top: 12px">{{ deviceFlowError }}</NAlert>

      <!-- Kimi / xAI RFC 8628 设备码授权区域（两厂商流程同构） -->
      <div v-if="(oauthProvider === 'kimi' && kimiUserCode) || (oauthProvider === 'xai' && xaiUserCode)" class="oauth-auth-area">
        <NAlert type="info" :show-icon="false">
          <strong>操作步骤：</strong>
          <ol class="oauth-steps">
            <li>点击下方<strong>「打开{{ oauthProvider === 'xai' ? ' xAI' : ' Kimi' }}授权页面」</strong>按钮，将在新标签页中打开官方授权页。</li>
            <li>在授权页中确认或输入用户验证码：<strong class="oauth-user-code">{{ oauthProvider === 'xai' ? xaiUserCode : kimiUserCode }}</strong></li>
            <li>授权成功后系统将自动检测并完成登录（有效时间剩余：<strong>{{ formatSeconds(oauthProvider === 'xai' ? xaiCountdown : kimiCountdown) }}</strong>）。</li>
          </ol>
        </NAlert>
        <p class="oauth-form-label">用户验证码 (User Code)</p>
        <div class="oauth-url-row">
          <NInput :value="oauthProvider === 'xai' ? xaiUserCode : kimiUserCode" readonly style="font-weight: bold; font-size: 1.25em; text-align: center; letter-spacing: 2px" />
          <NButton secondary @click="copyText(oauthProvider === 'xai' ? xaiUserCode : kimiUserCode)">复制验证码</NButton>
          <NButton tag="a" :href="oauthProvider === 'xai' ? (xaiVerificationUriComplete || xaiVerificationUri) : (kimiVerificationUriComplete || kimiVerificationUri)" target="_blank" type="primary">打开{{ oauthProvider === 'xai' ? ' xAI' : ' Kimi' }}授权页面</NButton>
        </div>
        <div style="margin-top: 14px; display: flex; align-items: center; justify-content: space-between; color: var(--n-text-color-3)">
          <span style="display: inline-flex; align-items: center">
            <NSpin size="small" style="margin-right: 8px" />
            正在等待浏览器授权确认...
          </span>
          <NButton size="small" secondary :loading="oauthLoading" @click="handleManualCheckDeviceAuth">已完成授权，立即检查</NButton>
        </div>
      </div>

      <!-- Codex / Google 标准重定向授权区域 -->
      <div v-else-if="oauthUrl" class="oauth-auth-area">
        <NAlert type="info" :show-icon="false">
          <strong>操作步骤：</strong>
          <ol class="oauth-steps">
            <li v-if="deviceVendorOf(oauthProvider)">{{ deviceInstructions || '点击下方链接，在新标签页完成授权。' }}</li>
            <template v-else>
              <li v-if="oauthProvider === 'codex'">点击下方链接，在新标签页中登录 OpenAI 账号。</li>
              <li v-else>点击下方链接，在新标签页中登录 Google 账号并完成授权。</li>
              <li>登录后浏览器跳转到 localhost 并显示无法访问是正常现象。</li>
            </template>
            <li>回调式登录：复制浏览器地址栏完整 URL 粘贴到下方；轮询式登录：留空等待自动检测即可。</li>
            <li>点击“完成登录”可立即检查。</li>
          </ol>
        </NAlert>
        <p class="oauth-form-label">授权链接</p>
        <div class="oauth-url-row">
          <NInput :value="oauthUrl" readonly />
          <NButton secondary @click="copyText(oauthUrl)">复制</NButton>
          <NButton tag="a" :href="oauthUrl" target="_blank" secondary type="primary">打开</NButton>
        </div>
        <p class="oauth-form-label">粘贴登录后跳转的完整 URL</p>
        <NInput v-model:value="oauthCallbackInput" :placeholder="deviceVendorOf(oauthProvider) ? '粘贴回跳地址（回调式登录）；轮询式留空即可' : oauthProvider === 'codex' ? 'http://localhost:1455/auth/callback?code=...&state=...' : 'http://localhost:17891/?code=...&state=...'" type="textarea" :autosize="{ minRows: 3 }" />
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="oauthModal = false">取消</NButton>
          <NButton v-if="oauthProvider !== 'kimi' && oauthProvider !== 'xai'" type="primary" :loading="oauthLoading" @click="handleCompleteOAuth">完成登录</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 导入凭证弹窗：Codex / Kimi 支持文件+JSON；Google 仅支持粘贴 gcli2api 凭证 JSON -->
    <NModal v-model:show="importModal" :title="`导入 ${providerLabelOf(importProvider)} 凭证`" preset="card" style="width: 600px; max-width: 92vw" :mask-closable="false" @after-leave="closeImportCredential">
      <template v-if="networkReady">
        <NAlert type="info" style="margin-bottom: 12px">不选择时保留已有账户策略；新账户使用默认策略。选择后会明确更新导入账户策略。</NAlert>
        <AccountNetworkSelector v-model="importNetworkSelection" :options="networkOptions" :disabled="importLoading" style="margin-bottom: 12px" />
        <NButton v-if="importNetworkSelection" size="small" :disabled="importLoading" @click="importNetworkSelection = undefined">保持现有策略（不提交更改）</NButton>
      </template>
      <template v-if="importProvider === 'codex' || importProvider === 'kimi'">
        <p class="credential-import-label">选择一个或多个 {{ importProvider === 'kimi' ? 'Kimi' : 'CPA' }} 凭证 JSON 文件：</p>
        <input class="credential-file-input" type="file" accept=".json,application/json" multiple @change="handleCredentialFiles">
        <div v-if="importFiles.length" class="credential-file-summary">已选择 {{ importFiles.length }} 个文件，将优先导入所选文件。</div>
        <div class="credential-import-divider"><span>或粘贴 JSON</span></div>
        <p class="credential-import-label">粘贴 {{ importProvider === 'kimi' ? 'Kimi' : 'CPA' }} 格式的凭证 JSON：</p>
      </template>
      <template v-else>
        <p class="credential-import-label">粘贴 gcli2api 凭证 JSON（需包含 refresh_token 字段，可选 project_id）：</p>
      </template>
      <NInput
        v-model:value="importJsonText"
        type="textarea"
        :autosize="{ minRows: 8, maxRows: 20 }"
        :placeholder="importPlaceholder"
        style="font-family: monospace"
      />
      <div v-if="importFailures.length" class="credential-import-failures">
        <strong>导入失败明细</strong>
        <div v-for="(failure, idx) in importFailures" :key="`${failure.fileName}-${idx}`">
          {{ failure.fileName || '凭证 JSON' }}：{{ failure.error }}
        </div>
      </div>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="closeImportCredential">取消</NButton>
          <NButton type="primary" :loading="importLoading" @click="handleImportCredential">导入</NButton>
        </NSpace>
      </template>
    </NModal>

    <NModal v-model:show="networkBatchModal" title="批量设置账户网络（与凭证导出选择无关）" preset="card" style="width: 600px; max-width: 92vw" :mask-closable="false">
      <NSpace vertical :size="16">
        <NSelect v-model:value="networkBatchAccounts" multiple filterable :options="networkBatchOptions" placeholder="选择要更新的账户" :disabled="networkBatchLoading" />
        <AccountNetworkSelector v-model="networkBatchSelection" :options="networkOptions" :disabled="networkBatchLoading" />
        <NAlert type="warning">逐账户保存，部分失败不会回滚已成功的账户。</NAlert>
        <NAlert v-for="error in networkBatchErrors" :key="error" type="error">{{ error }}</NAlert>
      </NSpace>
      <template #footer><NSpace justify="end"><NButton :disabled="networkBatchLoading" @click="networkBatchModal = false">关闭</NButton><NButton type="primary" :loading="networkBatchLoading" :disabled="!networkBatchAccounts.length || !networkSelectionValid(networkBatchSelection)" @click="handleNetworkBatch">应用网络策略</NButton></NSpace></template>
    </NModal>

    <NModal v-model:show="quotaPeriodModal" preset="card" style="width: 620px; max-width: calc(100vw - 32px)" :title="`${quotaPeriodAccount?.displayName ?? ''} · 额度周期`">
      <div v-if="quotaWindowCards.length" class="quota-dashboard-list">
        <section v-for="card in quotaWindowCards" :key="card.window.id" class="quota-dashboard">
        <div class="quota-overview">
          <div class="quota-overview-title"><span class="quota-icon">◷</span><div><strong>{{ card.window.label }}</strong><small>预计重置 {{ card.period ? formatDateTime(card.period.resetAt) : (card.window.resetLabel ?? '—') }}</small></div></div>
          <div class="quota-remaining"><span>剩余</span><strong>{{ card.usedPercent != null ? `${Math.max(0, Math.min(100, 100 - Math.round(card.usedPercent)))}%` : '—' }}</strong></div>
        </div>
        <NProgress v-if="card.usedPercent != null" :percentage="Math.max(0, Math.min(100, 100 - Number(card.usedPercent)))" :status="quotaColor(100 - Number(card.usedPercent))" :show-indicator="false" :height="6" :border-radius="4" />
        <div v-if="card.period" class="quota-compare-grid">
          <section class="quota-compare-card">
            <strong class="quota-compare-title">上个周期用量</strong>
            <div class="quota-compare-date">{{ card.previous ? `${formatDateTime(card.previous.startAt)} — ${formatDateTime(card.previous.endAt)}` : '暂无已记录的上个周期' }}</div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon blue">↗</i>请求数</span><b>{{ card.previous?.requestCount ?? '—' }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon teal">◫</i>Token</span><b>{{ card.previous ? formatPeriodTokens(card.previous.totalTokens) : '—' }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon amber">$</i>参考金额</span><b>{{ card.previous?.estimatedCostUsd == null ? '—' : formatTotalCost(card.previous.estimatedCostUsd) }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon green">✓</i>成功率</span><b>{{ successRate(card.previous) }}</b></div>
            <small v-if="card.previous?.boundaryUncertain || card.previous?.unknownCount || card.previous?.unpricedCount" class="quota-card-warning">{{ card.previous?.boundaryUncertain ? '周期边界不确定 · ' : '' }}{{ card.previous?.unknownCount ? `${card.previous.unknownCount} 次用量未知 · ` : '' }}{{ card.previous?.unpricedCount ? `${card.previous.unpricedCount} 次未定价` : '' }}</small>
          </section>
          <section class="quota-compare-card">
            <strong class="quota-compare-title">当前周期已用</strong>
            <div class="quota-compare-date">{{ formatDateTime(card.period.startAt) }} — {{ formatDateTime(card.period.resetAt) }}</div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon blue">↗</i>请求数</span><b>{{ card.period.requestCount }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon teal">◫</i>Token</span><b>{{ formatPeriodTokens(card.period.totalTokens) }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon amber">$</i>参考金额</span><b>{{ card.period.estimatedCostUsd == null ? '—' : formatTotalCost(card.period.estimatedCostUsd) }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon green">✓</i>成功率</span><b>{{ successRate(card.period) }}</b></div>
            <small v-if="card.period.unknownCount || card.period.unpricedCount || card.period.boundaryUncertain" class="quota-card-warning">{{ card.period.boundaryUncertain ? '周期边界不确定 · ' : '' }}{{ card.period.unknownCount ? `${card.period.unknownCount} 次用量未知 · ` : '' }}{{ card.period.unpricedCount ? `${card.period.unpricedCount} 次未定价` : '' }}</small>
          </section>
          <section class="quota-compare-card projected">
            <strong class="quota-compare-title">↗ 当前周期预测</strong>
            <div class="quota-compare-date">额度用尽时本周期的估算总量</div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon blue">↗</i>预计请求</span><b>{{ card.projection?.requests ?? '—' }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon teal">◫</i>预计 Token</span><b>{{ card.projection ? formatPeriodTokens(card.projection.tokens) : '—' }}</b></div>
            <div class="quota-compare-row"><span><i class="quota-metric-icon amber">$</i>预计金额</span><b>{{ card.projection?.costUsd == null ? '—' : formatTotalCost(card.projection.costUsd) }}</b></div>
            <div class="quota-projection-note">
              <NPopover trigger="click" :style="{ maxWidth: '280px' }">
                <template #trigger><button type="button" class="quota-projection-info">{{ card.projection ? '估算仅供参考 ⓘ' : '暂无预测 ⓘ' }}</button></template>
                {{ card.projection ? card.projection.warnings.join('；') + '。' : '缺少当前周期同一时刻的有效额度比例或调用用量，暂无法估算。' }}
              </NPopover>
            </div>
          </section>
        </div>
        <div v-if="card.period?.models?.length" class="quota-model-breakdown">
          <div class="quota-model-heading"><div><strong>模型用量明细</strong><small>当前周期 · 按实际上游模型统计</small></div><span>{{ card.period.models.length }} 个模型</span></div>
          <div class="quota-model-list">
            <div v-for="model in card.period.models" :key="model.model" class="quota-model-row">
              <div class="quota-model-name"><strong :title="model.model">{{ model.model || '未知模型' }}</strong><span>{{ model.requests }} 次调用<span v-if="model.unknownCount"> · {{ model.unknownCount }} 次用量未知</span></span></div>
              <div class="quota-model-value"><strong>{{ formatPeriodTokens(model.totalTokens) }}</strong><span>Token</span></div>
              <div class="quota-model-value amount"><strong>{{ model.estimatedCostUsd == null ? '—' : formatTotalCost(model.estimatedCostUsd) }}</strong><span>{{ model.unpricedCount ? `${model.unpricedCount} 次未定价` : model.estimatedCostUsd == null ? '暂无价格' : '参考金额' }}</span></div>
            </div>
          </div>
        </div>
        <div v-if="card.period" class="quota-period-foot">额度刷新 {{ formatDateTime(card.period.lastObservedAt) }} · 用量汇总 {{ formatDateTime(card.period.aggregatedAt) }} · 周期起点为推算值</div>
        <div v-if="card.period?.historyNormalized" class="quota-period-foot quota-card-warning">已根据记录的重置边界关联上期；两个周期之间的调用可在调用日志中按时间查看。</div>
          <div v-if="!card.period" class="quota-window-empty">{{ quotaPeriodAccount && quotaPeriodErrors[quotaPeriodAccount.id] ? '周期用量加载失败，请稍后重试' : '暂无当前周期记录，等待下次真实额度刷新' }}</div>
        </section>
      </div>
      <NEmpty v-else description="暂无额度窗口，请先刷新额度" />
      <div class="quota-period-note">
        <NPopover trigger="click" :style="{ maxWidth: '320px' }">
          <template #trigger><button type="button" class="quota-projection-info">统计说明 ⓘ</button></template>
          模型明细按实际调用汇总；上游没有提供各模型独立的额度扣减比例。请求数与成功率按上游调用尝试统计。参考金额按模型价格表估算，并非 Codex 订阅实际账单；当前周期使用当前价格表，上个周期使用最后保存时的价格。日志清理、外部使用或中断请求可能造成缺失。周期开始时间为推算值，不同窗口的用量会重叠，请勿相加。
        </NPopover>
      </div>
    </NModal>

    <!-- 编辑账号（重命名）弹窗 -->
    <NModal v-model:show="editModal" title="编辑账号" preset="card" style="width: 480px; max-width: 92vw">
      <NSpace vertical :size="16">
        <NAlert v-if="editPartialError" type="error">{{ editPartialError }}</NAlert>
        <NButton v-if="editNetworkConflict" :loading="editLoading" @click="rebaseEditNetwork">确认基于最新策略重新编辑（保留待保存输入）</NButton>
        <NAlert v-if="networkReady" type="info">网络策略先独立保存，再更新账户资料和刷新凭证；资料失败不会回滚已保存的网络配置。</NAlert>
        <AccountNetworkSelector v-if="networkReady" v-model="editNetworkSelection" :options="networkOptions" :block-reason="editNetworkOriginal?.blockReason" :disabled="editLoading || !editNetworkOriginal" />
        <div>
          <p class="edit-label">显示名称</p>
          <NInput v-model:value="editDisplayName" placeholder="显示名称" />
        </div>
        <div>
          <p class="edit-label">更新凭证（可选）</p>
          <NInput
            v-model:value="editRefreshToken"
            type="textarea"
            placeholder="粘贴新的 refresh_token，留空则不修改凭证"
            :autosize="{ minRows: 2, maxRows: 4 }"
          />
          <p class="edit-hint">{{ deviceVendorOf(editAccount?.provider ?? '') ? '填入后保存为新 refresh_token，额度查询时按需重登恢复' : '填入后会立即用新凭证刷新 access_token' }}。token 过期或失效时可用此功能恢复。</p>
        </div>
        <div v-if="editAccount?.provider === 'codex' || editAccount?.provider === 'kimi'">
          <p class="edit-label">手动刷新 Token</p>
          <NSpace align="center" :size="8">
            <NButton v-if="editAccount && !deviceVendorOf(editAccount.provider)" :loading="editTokenRefreshing" @click="handleManualRefreshToken">立即刷新 access_token</NButton>
            <span v-if="editAccount?.tokenExpiresAt" class="edit-hint">
              当前过期：{{ formatDateTime(editAccount.tokenExpiresAt) }}
            </span>
          </NSpace>
          <p class="edit-hint">用现有 refresh_token 立即刷新 access_token 并更新过期时间。自动刷新未生效时可在此手动恢复。</p>
        </div>
      </NSpace>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="editModal = false">取消</NButton>
          <NButton type="primary" :loading="editLoading" :disabled="editNetworkConflict || !canUseVendorCatalog || (editAccount != null && !canOperateAccount(editAccount.provider))" @click="handleSaveEdit">保存</NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- Antigravity 谷歌额度与流量统计详情弹窗（借鉴 Codex 额度弹窗样式） -->
    <NModal v-model:show="antigravityStatsModal" preset="card" style="width: 660px; max-width: calc(100vw - 32px)" :title="`${antigravityStatsAccount?.displayName ?? ''} · 流量统计与谷歌额度`">
      <div v-if="antigravityStatsAccount" class="ag-stats-modal-body">
        <section class="quota-dashboard">
          <div class="ag-modal-account-bar">
            <div class="ag-modal-account-info">
              <span v-if="antigravityStatsAccount.email" class="ag-modal-email">{{ antigravityStatsAccount.email }}</span>
              <span v-if="antigravityStatsAccount.planType" class="oauth-plan">{{ antigravityStatsAccount.planType }}</span>
              <span v-if="antigravityStatsAccount.creditAmount != null" class="oauth-plan">积分 {{ antigravityStatsAccount.creditAmount }}</span>
              <span v-if="antigravityStatsAccount.projectId" class="ag-modal-project">项目：{{ antigravityStatsAccount.projectId }}</span>
            </div>
            <NButton size="tiny" secondary :loading="antigravityModalRefreshing" @click="refreshAntigravityModalAll">刷新额度</NButton>
          </div>

          <div v-if="antigravityGoogleWindows(antigravityStatsAccount).length > 0" class="ag-modal-quota-cards">
            <div v-for="w in antigravityGoogleWindows(antigravityStatsAccount)" :key="w.id" class="ag-modal-quota-card">
              <div class="ag-modal-quota-head">
                <div>
                  <strong>{{ w.label }}</strong>
                  <small v-if="w.resetLabel"> · 于 {{ compactResetLabel(w.resetLabel) }}</small>
                </div>
                <span
                  class="ag-modal-quota-pct"
                  :class="remainingQuotaPercent(w.usedPercent) != null ? quotaColor(remainingQuotaPercent(w.usedPercent)!) : 'muted'"
                >
                  {{ remainingQuotaPercent(w.usedPercent) != null ? `剩余 ${remainingQuotaPercent(w.usedPercent)}%` : '暂无数据' }}
                </span>
              </div>
              <NProgress
                v-if="remainingQuotaPercent(w.usedPercent) != null"
                :percentage="remainingQuotaPercent(w.usedPercent)!"
                :status="quotaColor(remainingQuotaPercent(w.usedPercent)!)"
                :show-indicator="false"
                :height="9"
                :border-radius="5"
              />
              <div class="ag-modal-quota-foot">
                <span>已用 {{ w.usedPercent != null ? `${Math.round(Number(w.usedPercent))}%` : '—' }}</span>
                <span>最近检查：{{ formatDateTime(antigravityStatsAccount.lastQuotaCheckedAt) }}</span>
              </div>
            </div>
          </div>
          <div v-else class="ag-modal-quota-empty">当前账号暂未获取到 Google / Gemini 额度信息</div>

          <div v-if="antigravityGoogleModels(antigravityStatsAccount).length > 0" class="ag-modal-enabled-models">
            <span class="ag-modal-enabled-label">已启用谷歌模型（{{ antigravityGoogleModels(antigravityStatsAccount).length }}）：</span>
            <div class="ag-modal-enabled-chips">
              <span v-for="m in antigravityGoogleModels(antigravityStatsAccount)" :key="m" class="oauth-ag-model-chip">{{ m }}</span>
            </div>
          </div>
        </section>

        <section class="quota-dashboard">
          <div class="ag-stats-section-head">
            <div>
              <strong>多周期流量统计</strong>
              <small v-if="antigravityModalRanges.all">
                历史累计 {{ antigravityModalRanges.all.totalRequests }} 次 · {{ formatPeriodTokens(antigravityModalRanges.all.totalTokens) }} Token
                <template v-if="antigravityModalRanges.all.totalCostUsd != null"> · {{ formatTotalCost(antigravityModalRanges.all.totalCostUsd) }}</template>
              </small>
            </div>
            <NSpin v-if="antigravityStatsLoading" :size="14" />
          </div>

          <div v-if="!antigravityModalSiteId && !antigravityStatsLoading" class="ag-modal-no-site">
            暂未匹配到关联的代理站点流量日志（仅展示谷歌账号配额与已导入模型）。
          </div>

          <div v-else class="ag-stat-compare">
            <button
              v-for="item in ([
                { key: 'day', title: '今日流量' },
                { key: 'week', title: '本周流量' },
                { key: 'month', title: '本月流量' }
              ] as const)"
              :key="item.key"
              type="button"
              class="ag-stat-card"
              :class="{ current: antigravityStatsRange === item.key }"
              @click="selectAntigravityStatsRange(item.key)"
            >
              <h5>{{ item.title }}</h5>
              <div class="quota-compare-row">
                <span>请求次数</span>
                <b>{{ antigravityModalRanges[item.key] ? `${antigravityModalRanges[item.key]!.totalRequests} 次` : '—' }}</b>
              </div>
              <div class="quota-compare-row">
                <span>成功率</span>
                <b>{{ antigravityModalRanges[item.key] ? `${antigravityModalRanges[item.key]!.successRate.toFixed(1)}%` : '—' }}</b>
              </div>
              <div class="quota-compare-row">
                <span>总 Token</span>
                <b>{{ antigravityModalRanges[item.key] ? formatPeriodTokens(antigravityModalRanges[item.key]!.totalTokens) : '—' }}</b>
              </div>
              <div class="quota-compare-row">
                <span>参考金额</span>
                <b>{{ antigravityModalRanges[item.key]?.totalCostUsd != null ? formatTotalCost(antigravityModalRanges[item.key]!.totalCostUsd) : '—' }}</b>
              </div>
            </button>
          </div>

          <div class="quota-model-breakdown">
            <div class="quota-model-heading">
              <div>
                <strong>谷歌模型用量明细</strong>
                <small>仅展示 Google / Gemini 系列模型调用分布</small>
              </div>
              <div class="ag-range-pills">
                <button
                  v-for="tab in ANTIGRAVITY_RANGE_LABELS"
                  :key="tab.key"
                  type="button"
                  class="ag-range-pill"
                  :class="{ active: antigravityStatsRange === tab.key }"
                  @click="selectAntigravityStatsRange(tab.key)"
                >{{ tab.label }}</button>
              </div>
            </div>

            <NSpin :show="antigravityStatsModelsLoading">
              <div v-if="antigravityModalModels.length > 0" class="quota-model-list">
                <div v-for="model in antigravityModalModels" :key="model.model" class="quota-model-row">
                  <div class="quota-model-name">
                    <strong :title="model.model">{{ model.model }}</strong>
                    <span>{{ model.requests }} 次调用 · 成功 {{ model.successRequests }}<template v-if="model.failedRequests > 0"> · 失败 {{ model.failedRequests }}</template><template v-if="model.averageDurationMs > 0"> · 均耗 {{ model.averageDurationMs }}ms</template></span>
                  </div>
                  <div class="quota-model-value">
                    <strong>{{ formatPeriodTokens(model.totalTokens) }}</strong>
                    <span>Token</span>
                  </div>
                  <div class="quota-model-value amount">
                    <strong>{{ model.totalCostUsd == null ? '—' : formatTotalCost(model.totalCostUsd) }}</strong>
                    <span>参考金额</span>
                  </div>
                </div>
              </div>
              <div v-else-if="!antigravityStatsModelsLoading" class="ag-model-empty">
                当前时间范围内暂无 Google / Gemini 模型调用记录
              </div>
            </NSpin>

            <small v-if="antigravityModalOmittedNonGoogle > 0 || (antigravityModalFromFallbackLogs && antigravityModalLogsPartial)" class="quota-projection-note">
              <template v-if="antigravityModalOmittedNonGoogle > 0">已隐藏 {{ antigravityModalOmittedNonGoogle }} 个非 Google 模型记录<template v-if="antigravityModalFromFallbackLogs && antigravityModalLogsPartial">；</template></template>
              <template v-if="antigravityModalFromFallbackLogs && antigravityModalLogsPartial">统计队列繁忙，模型明细仅基于最近 100 条请求日志聚合。</template>
            </small>
          </div>
        </section>
      </div>
    </NModal>

    <!-- 重置额度信用弹窗 -->
    <NModal v-model:show="resetCreditModal" title="重置额度信用" preset="card" style="width: 480px; max-width: 92vw">
      <NSpin :show="resetCreditLoading">
        <div v-if="resetCreditInfo">
          <p v-if="!resetCreditInfo.success" class="reset-credit-error">
            {{ resetCreditInfo.error || '重置信用加载失败' }}
          </p>
          <template v-else>
            <p class="reset-credit-count">
              可用重置次数：<strong>{{ resetCreditInfo.availableCount }}</strong>
            </p>
            <div v-if="resetCreditInfo.credits.length > 0" class="reset-credit-list">
              <p class="reset-credit-list-title">各次重置过期时间（北京时间 GMT+8）：</p>
              <div
                v-for="(credit, idx) in resetCreditInfo.credits"
                :key="credit.id || idx"
                class="reset-credit-item"
              >
                <div>
                  <strong>第 {{ idx + 1 }} 次重置</strong>
                  <span>发放时间：{{ formatBeijingTime(credit.grantedAt) }}</span>
                </div>
                <div class="reset-credit-expiry">
                  <span>过期时间</span>
                  <strong>{{ formatBeijingTime(credit.expiresAt) }}</strong>
                </div>
              </div>
            </div>
          </template>
        </div>
      </NSpin>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="resetCreditModal = false">关闭</NButton>
          <NPopconfirm
            v-if="resetCreditInfo?.success && resetCreditInfo.availableCount > 0"
            @positive-click="handleConsumeResetCredit"
          >
            <template #trigger>
              <NButton type="primary" :loading="resetCreditSubmitting">消耗一次重置</NButton>
            </template>
            确认消耗一张手动重置额度并执行真实额度重置？此操作不可撤销。
          </NPopconfirm>
        </NSpace>
      </template>
    </NModal>

    <!-- 拉取/导入模型弹窗 -->
    <NModal v-model:show="modelModal" :title="`拉取模型 - ${modelAccount?.displayName ?? ''}`" preset="card" style="width: 720px; max-width: 94vw">
      <NSpin :show="modelLoading">
        <NAlert v-if="modelCatalogIsPublic" type="warning">
          该清单来自厂商公共模型目录（models.dev），不代表该账号订阅的实际可用范围；请只勾选确认可用的模型，上游拒绝的模型请取消勾选。
        </NAlert>
        <NEmpty v-if="!modelLoading && modelList.length === 0" :description="modelCatalogIsPublic ? '未从公共模型目录获取到文本模型' : '该账号无可用模型'" size="small" />
        <template v-else>
          <div class="oauth-model-toolbar">
            <NInput v-model:value="modelSearch" size="small" clearable placeholder="搜索模型" />
            <NCheckbox
              v-if="canImportModels"
              :checked="allVisibleModelsChecked"
              :indeterminate="someVisibleModelsChecked"
              @update:checked="toggleVisibleModels"
            >
              已选 {{ visibleCheckedModelCount }} / {{ filteredModelList.length }} 个
            </NCheckbox>
          </div>
          <div class="oauth-model-hint">{{ modelSyncHint }}</div>
          <div v-if="canImportModels && modelGroupCount > 1" class="oauth-model-group-apply">
            各账号的模型权限可能不同，请逐账号拉取并同步模型，其他账号不会自动应用。
          </div>
          <div class="oauth-model-list-header">
            <span class="col-check"></span>
            <span class="col-remote">远端模型名</span>
            <span class="col-alias">对外模型名</span>
            <span class="col-status">状态</span>
          </div>
          <div class="oauth-model-list">
            <div
              v-for="m in filteredModelList"
              :key="m.remoteModelName"
              class="oauth-model-row"
            >
              <NCheckbox
                :disabled="!canImportModels"
                :checked="checkedModels.includes(m.remoteModelName)"
                @update:checked="(checked: boolean) => checked
                  ? checkedModels.push(m.remoteModelName)
                  : (checkedModels = checkedModels.filter(name => name !== m.remoteModelName))"
              />
              <code :title="m.remoteModelName">{{ m.remoteModelName }}</code>
              <NInput v-model:value="m.alias" :disabled="!canImportModels" size="small" placeholder="对外模型名（留空用原始名）" />
              <NTag
                size="tiny"
                :type="m.existingMappingId ? (m.isEnabled ? 'success' : 'default') : 'info'"
                :bordered="false"
              >
                {{ m.existingMappingId ? (m.isEnabled ? '已启用' : '已禁用') : '新' }}
              </NTag>
            </div>
          </div>
        </template>
      </NSpin>
      <template #footer>
        <NSpace justify="end">
          <NButton @click="modelModal = false">取消</NButton>
          <NPopconfirm v-if="canImportModels && modelGroupMode" @positive-click="handleImportModels">
            <template #trigger>
              <NButton type="primary" :disabled="!canSubmitModelSync" :loading="modelLoading">{{ isCodexImportOnly ? `导入到组（${modelGroupCount} 个账号）` : `应用到组（${modelGroupCount} 个账号）` }}</NButton>
            </template>
            {{ isCodexImportOnly
              ? `将把勾选项导入到：${modelGroupAccounts.map(a => a.displayName).join('、')}。Codex 只增：未勾选项不会被导入或停用，仅源账号会被写入；各账号模型权限可能不同。确定继续？`
              : `将应用到：${modelGroupAccounts.map(a => a.displayName).join('、')}。未勾选的清单内模型会被禁用；各账号模型权限可能不同。确定继续？` }}
          </NPopconfirm>
          <NButton v-else-if="canImportModels" type="primary" :disabled="!canSubmitModelSync" :loading="modelLoading" @click="handleImportModels">
            <template v-if="modelGroupMode">{{ isCodexImportOnly ? `导入到组（${modelGroupCount} 个账号）` : `应用到组（${modelGroupCount} 个账号）` }}</template>
            <template v-else>{{ modelAccount?.provider === 'codex' ? '导入选中' : '同步启用' }}（{{ checkedModels.length }}）</template>
          </NButton>
        </NSpace>
      </template>
    </NModal>

    <!-- 表格「更多」菜单删除二次确认弹窗 -->
    <NModal v-model:show="deleteConfirmVisible" title="确认删除账号" preset="card" style="width: 420px; max-width: 92vw">
      <p style="margin: 0; color: var(--text-primary)">
        确认删除账号「<strong>{{ deleteConfirmAccount?.displayName }}</strong>」？删除后将无法恢复。
      </p>
      <template #footer>
        <NSpace justify="end">
          <NButton :disabled="deleteConfirmLoading" @click="deleteConfirmVisible = false">取消</NButton>
          <NButton type="error" :loading="deleteConfirmLoading" @click="confirmDeleteAccount">确认删除</NButton>
        </NSpace>
      </template>
    </NModal>
  </div>
</template>

<style scoped>
.oauth-model-toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.oauth-model-hint {
  margin: -4px 0 10px;
  color: var(--text-color-secondary);
  font-size: 12px;
  line-height: 1.6;
}

.oauth-model-group-apply {
  margin: -4px 0 10px;
  font-size: 12px;
}

.oauth-model-toolbar :deep(.n-input) {
  flex: 1;
}

.oauth-model-list-header,
.oauth-model-row {
  display: grid;
  grid-template-columns: 28px minmax(180px, 1fr) minmax(200px, 1.2fr) 68px;
  align-items: center;
  gap: 12px;
}

.oauth-model-list-header {
  padding: 6px 8px;
  margin-bottom: 4px;
  font-size: 12px;
  font-weight: 600;
  color: var(--text-color-secondary);
  border-bottom: 1px solid var(--border-color-global);
}

.oauth-model-list-header .col-status {
  text-align: center;
}

.oauth-model-list {
  max-height: 420px;
  overflow: auto;
  padding-right: 4px;
}

.oauth-model-row {
  padding: 7px 8px;
  border-bottom: 1px solid var(--border-color-global);
  border-radius: 6px;
  transition: background 0.15s ease;
}

.oauth-model-row:hover {
  background: var(--bg-hover, rgba(255, 255, 255, 0.04));
}

.oauth-model-row code {
  overflow: hidden;
  font-size: 12.5px;
  font-family: var(--font-mono, monospace);
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-model-row :deep(.n-input) {
  width: 100%;
  min-width: 0;
}

.oauth-model-row :deep(.n-tag) {
  display: flex;
  justify-content: center;
  width: 100%;
}

.oauth-form-group {
  margin-bottom: 12px;
}

.oauth-form-label {
  margin: 14px 0 8px;
  color: var(--text-primary);
  font-size: 14px;
  font-weight: 600;
}

.oauth-auth-area {
  display: grid;
  gap: 10px;
  margin-top: 16px;
}

.oauth-steps {
  margin: 8px 0 0;
  padding-left: 20px;
  font-size: 13px;
  line-height: 1.8;
}

.oauth-url-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto auto;
  gap: 8px;
}

.credential-import-label {
  margin: 0 0 8px;
  color: var(--text-color-secondary);
  font-size: 13px;
}

.credential-file-input {
  width: 100%;
  padding: 9px 10px;
  border: 1px solid var(--border-color-global);
  border-radius: 8px;
  background: var(--bg-input);
  color: var(--text-primary);
  font-size: 13px;
}

.credential-file-summary {
  margin-top: 7px;
  color: var(--status-success-text);
  font-size: 13px;
}

.credential-import-divider {
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 14px 0;
  color: var(--text-color-secondary);
  font-size: 12px;
}

.credential-import-divider::before,
.credential-import-divider::after {
  height: 1px;
  flex: 1;
  background: var(--border-color-global);
  content: '';
}

.credential-import-failures {
  display: grid;
  gap: 5px;
  margin-top: 12px;
  padding: 10px 12px;
  border: 1px solid color-mix(in srgb, var(--status-danger-text) 30%, transparent);
  border-radius: 8px;
  background: var(--status-danger-bg);
  color: var(--status-danger-text);
  font-size: 13px;
}

.reset-credit-count {
  margin: 0 0 12px;
}

.reset-credit-error {
  margin: 0;
  color: var(--status-danger-text);
}

.edit-label {
  margin: 0 0 6px;
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
}

.edit-hint {
  margin: 6px 0 0;
  font-size: 12px;
  color: var(--text-color-secondary);
  line-height: 1.5;
}

.oauth-token-expired {
  color: var(--status-danger-text, #e03131);
  font-weight: 600;
}

.oauth-token-warning {
  color: var(--status-danger-text, #e03131);
  font-weight: 600;
}

[data-theme='dark'] .oauth-token-expired { color: #f87171; }
[data-theme='dark'] .oauth-token-warning { color: #f87171; }

.oauth-user-code {
  color: var(--status-success-text, #18a058);
  font-size: 1.15em;
}

[data-theme='dark'] .oauth-user-code { color: #4ade80; }

.reset-credit-list-title {
  margin: 0 0 8px;
  color: var(--text-color-secondary);
  font-size: 13px;
}

.reset-credit-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: 8px;
  padding: 12px 16px;
  border: 1px solid var(--border-color-global);
  border-radius: 6px;
  background: var(--bg-page);
  font-size: 13px;
}

.reset-credit-item > div {
  display: grid;
  gap: 4px;
}

.reset-credit-item span {
  color: var(--text-color-secondary);
  font-size: 12px;
}

.reset-credit-expiry {
  text-align: right;
}

.reset-credit-expiry strong {
  color: var(--status-warning-text);
}

.oauth-export-toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 16px;
  padding: 12px;
  border: 1px solid color-mix(in srgb, var(--status-warning-text) 35%, transparent);
  border-radius: 8px;
  background: var(--status-warning-bg);
  color: var(--status-warning-text);
}

.oauth-stack {
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-width: 0;
}

.inspection-card {
  min-width: 0;
}

.inspection-content {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
}

.inspection-main {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}

.inspection-title {
  color: var(--text-primary);
  font-weight: 700;
}

.inspection-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  flex-wrap: wrap;
}

.inspection-empty-state {
  display: grid;
  justify-items: center;
  gap: 12px;
  padding: 32px 0;
}

.inspection-workspace {
  display: grid;
  gap: 16px;
  min-width: 0;
  padding-top: 8px;
}

.inspection-summary-grid {
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  gap: 10px;
}

.inspection-summary-grid > div {
  display: grid;
  gap: 4px;
  padding: 12px;
  border-radius: 8px;
  background: var(--bg-page);
}

.inspection-summary-grid span,
.inspection-run-meta,
.inspection-log-row > span,
.inspection-reason {
  color: var(--text-color-secondary);
  font-size: 12px;
}

.inspection-summary-grid strong {
  color: var(--text-primary);
  font-size: 18px;
}

.inspection-run-meta {
  margin: 12px 0;
}

.inspection-table-scroll {
  width: 100%;
  max-width: 100%;
  overflow-x: auto;
}

.inspection-table {
  min-width: 1080px;
}

.inspection-table-head,
.inspection-table-row {
  display: grid;
  grid-template-columns: minmax(130px, 0.9fr) minmax(190px, 1.3fr) minmax(180px, 1.2fr) 60px 72px minmax(220px, 1.5fr);
  gap: 12px;
  align-items: center;
  padding: 11px 12px;
  border-bottom: 1px solid var(--border-color-global);
  font-size: 13px;
}

.inspection-table-head {
  color: var(--text-color-secondary);
  background: var(--bg-page);
  font-weight: 600;
}

.inspection-log-list {
  display: grid;
  max-height: 360px;
  overflow: auto;
}

.inspection-log-row {
  display: grid;
  grid-template-columns: 170px 90px minmax(0, 1fr);
  gap: 12px;
  align-items: center;
  padding: 10px 0;
  border-bottom: 1px solid var(--border-color-global);
  font-size: 13px;
}

.inspection-meta,
.account-subtitle,
.quota-label,
.quota-empty {
  color: var(--text-color-secondary);
  font-size: 12px;
}

.inspection-model-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.inspection-empty-row {
  padding: 24px 12px;
  color: var(--text-color-secondary);
  text-align: center;
}


.oauth-status-filter {
  flex-shrink: 0;
}

.oauth-status-filter :deep(.n-base-selection) {
  min-height: 28px;
}

/* 表格视图单元格样式见文件末尾的全局块——本组件的 h() 元素渲染在 Naive UI Cell 上下文中，
   拿不到本组件的 data-v 作用域属性，scoped 规则永远匹配不上（进度条曾因此塌成三行）。 */

/* 表格：覆盖全局过宽的内边距，给内容腾出呼吸空间 */
.oauth-data-table :deep(.n-data-table-th) {
  padding: 10px 12px !important;
}
.oauth-data-table :deep(.n-data-table-td) {
  padding: 10px 12px !important;
}

.oauth-grid {
  display: grid;
  /* 竖长方形卡片：列宽锁在 360–375，不随窗口拉伸，
     窗口越宽排更多列而不是把卡片撑宽；整体靠左，剩余空白留右侧。 */
  grid-template-columns: repeat(auto-fill, minmax(min(360px, 100%), 375px));
  justify-content: start;
  align-items: stretch;
  gap: 18px;
  margin-top: 16px;
}

.oauth-card {
  display: flex;
  position: relative;
  flex-direction: column;
  min-width: 0;
  height: auto;
  min-height: 440px;
  box-sizing: border-box;
  padding: 20px;
  border: 1px solid var(--border-color-global);
  border-radius: 12px;
  background: var(--bg-card);
  box-shadow: 0 2px 8px rgba(15, 23, 42, 0.06);
  transition: border-color 0.2s ease, box-shadow 0.2s ease, background 0.2s ease;
}

.oauth-card:hover {
  border-color: color-mix(in srgb, var(--primary-color, #3b82f6) 36%, var(--border-color-global));
  box-shadow: 0 6px 20px rgba(15, 23, 42, 0.08);
}

.oauth-card.disabled {
  background: color-mix(in srgb, var(--bg-surface-soft) 72%, var(--bg-card));
  border-color: var(--border-color-soft);
}

.oauth-card.disabled .oauth-account-name,
.oauth-card.disabled .oauth-window-label,
.oauth-card.disabled .oauth-window-percent {
  color: var(--text-color-secondary);
}

.oauth-card.disabled .oauth-windows-container,
.oauth-card.disabled .oauth-ag-panel,
.oauth-card.disabled .oauth-wb-panel {
  opacity: 0.85;
}

.oauth-card.disabled .oauth-window,
.oauth-card.disabled .oauth-ag-quota-list,
.oauth-card.disabled .oauth-ag-traffic-card,
.oauth-card.disabled .oauth-wb-group,
.oauth-card.disabled .oauth-wb-total-card {
  background: var(--bg-card);
  border-color: var(--border-color-soft);
}

.export-mode .oauth-card {
  padding-left: 48px;
  cursor: pointer;
}

.oauth-card.selected {
  border-color: var(--primary-color, #3b82f6);
  background: color-mix(in srgb, var(--primary-color, #3b82f6) 10%, var(--bg-card));
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--primary-color, #3b82f6) 20%, transparent);
}

.oauth-export-checkbox {
  position: absolute;
  top: 18px;
  left: 16px;
}

.oauth-card-header {
  display: flex;
  flex: 0 0 auto;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  min-height: 112px;
  box-sizing: border-box;
  margin-bottom: 16px;
  padding-bottom: 12px;
  border-bottom: 1px solid var(--border-color-global);
}

.oauth-card-header-main {
  min-width: 0;
  flex: 1;
}

.oauth-account-name {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  color: var(--text-primary);
  font-size: 15px;
  font-weight: 700;
  line-height: 1.45;
  word-break: break-all;
}

.oauth-network-badge {
  max-width: 100%;
  overflow: hidden;
  padding: 2px 8px;
  border-radius: 10px;
  background: color-mix(in srgb, var(--text-color-secondary) 12%, transparent);
  color: var(--text-color-secondary);
  font-size: 11px;
  font-weight: 500;
  line-height: 1.5;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-network-badge.blocked {
  background: color-mix(in srgb, #e5484d 12%, transparent);
  color: #e5484d;
}

.oauth-account-email {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-top: 4px;
  color: var(--text-color-secondary);
  font-size: 12px;
  word-break: break-all;
}

.oauth-badges {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  margin-top: 8px;
}

.oauth-reset-credits-hint {
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--text-color-secondary);
  cursor: pointer;
  font: inherit;
  text-decoration: underline dotted;
}

.oauth-reset-credits-hint:hover {
  color: var(--status-info-text);
}

.oauth-plan {
  flex-shrink: 0;
  padding: 2px 9px;
  border-radius: 6px;
  border: 1px solid var(--border-color-global);
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
  font-size: 11px;
  font-weight: 500;
}

.oauth-project-id {
  margin-top: 4px;
  font-size: 11px;
  color: var(--text-color-secondary);
  font-family: monospace;
  word-break: break-all;
}

.oauth-token-expiry {
  flex-shrink: 0;
  font-size: 11px;
  color: var(--text-color-secondary);
}

.oauth-token-expiry.oauth-token-expired {
  color: var(--status-danger-text, #e03131);
  font-weight: 600;
}

.oauth-token-expiry.oauth-token-warning {
  color: var(--status-danger-text, #e03131);
  font-weight: 600;
}

[data-theme='dark'] .oauth-token-expiry.oauth-token-expired { color: #f87171; }
[data-theme='dark'] .oauth-token-expiry.oauth-token-warning { color: #f87171; }
[data-theme='dark'] .oauth-token-expiry { color: var(--text-color-secondary); }

.oauth-windows-container {
  /* 额度内容占用卡片中间的剩余空间，超出时只在此区域滚动。 */
  flex: 1 1 auto;
  max-height: 256px;
  min-height: 60px;
  margin: 14px 0;
  overflow-y: auto;
  padding-right: 2px;
  scrollbar-color: var(--border-color-global) transparent;
  scrollbar-width: thin;
  display: flex;
  flex-direction: column;
  gap: 10px;
}

/* Codex 的额度窗口完整展开；仅其他厂商的多资源包内容在中间区域滚动。 */
.oauth-card-codex .oauth-windows-container {
  max-height: none;
  overflow: visible;
  padding-right: 0;
}

.oauth-window {
  display: grid;
  grid-template-columns: 74px minmax(0, 1fr) auto;
  align-items: center;
  column-gap: 10px;
  row-gap: 6px;
  padding: 12px 14px;
  border: 1px solid var(--border-color-soft);
  border-radius: 10px;
  background: var(--bg-surface-soft);
  box-sizing: border-box;
}

.oauth-window :deep(.n-progress-graph-line-rail) {
  background: color-mix(in srgb, var(--border-color-global) 75%, transparent);
}

.oauth-window-label {
  min-width: 0;
  color: var(--text-primary);
  font-size: 12.5px;
  font-weight: 500;
  text-align: left;
  overflow-wrap: anywhere;
  word-break: break-word;
}

.oauth-window-percent {
  min-width: 38px;
  color: var(--text-primary);
  font-size: 13px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  text-align: right;
  white-space: nowrap;
}

.oauth-window-no-bar {
  font-weight: 400;
  color: var(--text-color-secondary);
}

.oauth-window-reset {
  grid-column: 1 / -1;
  min-width: 0;
  overflow: hidden;
  color: var(--text-color-secondary);
  font-size: 11px;
  line-height: 1.5;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-period-trigger, .oauth-period-unavailable {
  grid-column: 1 / -1;
  min-width: 0;
  font-size: 11px;
  line-height: 1.5;
}
.oauth-period-trigger {
  display: flex;
  align-items: baseline;
  gap: 6px;
  padding: 5px 8px;
  border: 1px solid color-mix(in srgb, var(--primary-color, #3b82f6) 14%, transparent);
  border-radius: 7px;
  background: color-mix(in srgb, var(--primary-color, #3b82f6) 6%, var(--bg-card));
  color: var(--text-color-secondary);
  cursor: pointer;
  text-align: left;
}
.oauth-period-trigger:hover { border-color: var(--primary-color, #3b82f6); }
.oauth-period-trigger strong { color: var(--text-primary); font-size: 12px; font-variant-numeric: tabular-nums; }
.oauth-period-arrow { margin-left: auto; color: var(--primary-color, #3b82f6); white-space: nowrap; }
.oauth-period-unavailable { padding: 0; border: 0; background: none; color: var(--text-color-secondary); text-align: left; cursor: pointer; }
.quota-period-note { color: var(--text-color-secondary); font-size: 12px; line-height: 1.7; }
.quota-period-note { margin-top: 16px; }
.quota-dashboard-list { display: grid; gap: 14px; max-height: min(70vh, 720px); overflow-y: auto; padding: 1px 3px 1px 1px; }
.quota-dashboard { padding: 14px; border: 1px solid var(--border-color-global); border-radius: 10px; }
.quota-window-empty { padding: 24px 0 10px; color: var(--text-color-secondary); font-size: 12px; text-align: center; }
.quota-overview { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 12px; }
.quota-overview-title { display: flex; align-items: center; gap: 10px; min-width: 0; }
.quota-overview-title > div { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.quota-overview-title small { color: var(--text-color-secondary); font-size: 11px; }
.quota-icon { display: grid; width: 32px; height: 32px; flex: none; place-items: center; border-radius: 9px; background: color-mix(in srgb, var(--primary-color, #3b82f6) 12%, transparent); color: var(--primary-color, #3b82f6); font-size: 21px; }
.quota-remaining { display: flex; align-items: baseline; gap: 5px; color: var(--primary-color, #3b82f6); white-space: nowrap; }
.quota-remaining span { font-size: 11px; }
.quota-remaining strong { font-size: 22px; font-variant-numeric: tabular-nums; }
.quota-compare-grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 9px; margin-top: 14px; }
.quota-compare-card { min-width: 0; padding: 12px 10px; border: 1px solid var(--border-color-global); border-radius: 9px; background: var(--bg-card); }
.quota-compare-card.projected { background: color-mix(in srgb, var(--primary-color, #3b82f6) 5%, var(--bg-card)); border-color: color-mix(in srgb, var(--primary-color, #3b82f6) 20%, var(--border-color-global)); }
.quota-compare-title { display: block; color: var(--text-primary); font-size: 12px; }
.quota-compare-date { min-height: 33px; margin-top: 5px; color: var(--text-color-secondary); font-size: 10px; line-height: 1.5; overflow-wrap: anywhere; }
.quota-compare-row { display: flex; align-items: center; justify-content: space-between; gap: 4px; margin-top: 10px; font-size: 11px; }
.quota-compare-row > span { display: flex; align-items: center; gap: 5px; color: var(--text-color-secondary); white-space: nowrap; }
.quota-compare-row b { color: var(--text-primary); font-size: 11px; font-variant-numeric: tabular-nums; text-align: right; overflow-wrap: anywhere; }
.quota-metric-icon { display: inline-grid; width: 19px; height: 19px; flex: none; place-items: center; border-radius: 50%; font-size: 11px; font-style: normal; }
.quota-metric-icon.blue { color: #4295f5; background: #4295f522; }
.quota-metric-icon.teal { color: #12a895; background: #12a89522; }
.quota-metric-icon.amber { color: #d89a17; background: #d89a1722; }
.quota-metric-icon.green { color: #10a77b; background: #10a77b22; }
.quota-card-warning, .quota-projection-note { display: block; margin-top: 10px; padding-top: 8px; border-top: 1px dashed var(--border-color-global); color: var(--text-color-secondary); font-size: 10px; line-height: 1.5; }
.quota-projection-info { padding: 0; border: 0; background: none; color: inherit; font: inherit; cursor: pointer; }
.quota-projection-info:hover, .quota-projection-info:focus-visible { color: var(--primary-color, #3b82f6); }
.quota-card-warning { color: var(--status-warning-text); }
.quota-model-breakdown { margin-top: 15px; border-top: 1px solid var(--border-color-global); padding-top: 13px; }
.quota-model-heading { display: flex; align-items: flex-start; justify-content: space-between; gap: 8px; }
.quota-model-heading > div { display: flex; flex-wrap: wrap; align-items: baseline; gap: 8px; }
.quota-model-heading strong { color: var(--text-primary); font-size: 12px; }
.quota-model-heading small, .quota-model-heading > span { color: var(--text-color-secondary); font-size: 10px; }
.quota-model-list { display: grid; gap: 5px; max-height: 220px; overflow-y: auto; margin-top: 9px; scrollbar-width: thin; }
.quota-model-row { display: grid; grid-template-columns: minmax(0, 1fr) minmax(64px, auto) minmax(72px, auto); align-items: center; gap: 10px; padding: 8px 9px; border-radius: 7px; background: var(--bg-surface-soft); }
.quota-model-name, .quota-model-value { display: grid; min-width: 0; gap: 2px; }
.quota-model-name strong { overflow: hidden; color: var(--text-primary); font-size: 11px; text-overflow: ellipsis; white-space: nowrap; }
.quota-model-name span, .quota-model-value span { color: var(--text-color-secondary); font-size: 10px; }
.quota-model-value { text-align: right; }
.quota-model-value strong { color: var(--text-primary); font-size: 12px; font-variant-numeric: tabular-nums; }
.quota-model-value.amount strong { color: var(--primary-color, #3b82f6); }
.quota-period-foot { margin-top: 12px; color: var(--text-color-secondary); font-size: 11px; }
@media (max-width: 520px) {
  .quota-compare-grid { grid-template-columns: 1fr; }
  .quota-compare-date { min-height: 0; }
}

.oauth-window-placeholder {
  display: flex;
  min-height: 60px;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  margin: 16px 0;
  padding: 20px;
  border: 1px dashed var(--border-color-global);
  border-radius: 8px;
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
  font-size: 13px;
  text-align: center;
}

.oauth-card-meta {
  flex: 0 0 auto;
  margin-top: auto;
  padding-top: 16px;
  border-top: 1px solid var(--border-color-global);
}

.oauth-source-meta {
  min-height: 16px;
  margin-bottom: 12px;
  color: var(--text-color-secondary);
  font-size: 11px;
  line-height: 1.5;
}

.oauth-card-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

.oauth-icon-button {
  width: 36px;
  height: 36px;
}

.oauth-icon-button :deep(.n-button__content) {
  line-height: 0;
}

.oauth-icon-button svg {
  width: 16px;
  height: 16px;
  fill: none;
  stroke: currentColor;
  stroke-width: 2;
  stroke-linecap: round;
  stroke-linejoin: round;
}

.oauth-icon-button.primary { color: var(--primary-color, #3b82f6); }
.oauth-icon-button.info { color: var(--status-info-text, #3b82f6); }
.oauth-icon-button.danger { color: var(--status-danger-text, #e03131); }

/* 暗色模式下确保图标按钮在深色背景上清晰可见 */
[data-theme='dark'] .oauth-icon-button.primary { color: #60a5fa; }
[data-theme='dark'] .oauth-icon-button.info { color: #38bdf8; }
[data-theme='dark'] .oauth-icon-button.danger { color: #f87171; }

[data-theme='dark'] .oauth-card {
  border-color: var(--border-color-global);
  background: var(--bg-card);
}

[data-theme='dark'] .oauth-card.disabled {
  background: color-mix(in srgb, var(--bg-page) 45%, var(--bg-card));
  border-color: var(--border-color-soft);
}

[data-theme='dark'] .oauth-card-header,
[data-theme='dark'] .oauth-card-meta {
  border-color: var(--border-color-soft);
}

[data-theme='dark'] .oauth-account-name {
  color: var(--text-primary);
}

[data-theme='dark'] .oauth-window-placeholder {
  border-color: var(--border-color-global);
  background: var(--bg-input);
}

[data-theme='dark'] .oauth-export-toolbar {
  border-color: color-mix(in srgb, var(--status-warning-text) 35%, transparent);
  background: var(--status-warning-bg);
  color: var(--status-warning-text);
}

/* —— Antigravity 卡片固定尺寸内部设计 —— */
.oauth-card-antigravity .oauth-card-header {
  min-height: 102px;
  margin-bottom: 10px;
  padding-bottom: 10px;
}

.oauth-card-antigravity .oauth-card-meta {
  padding-top: 12px;
}

.oauth-ag-panel {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin: 0 0 10px;
  min-width: 0;
}

.oauth-ag-models-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  min-height: 24px;
  min-width: 0;
}

.oauth-ag-model-chips {
  display: flex;
  align-items: center;
  gap: 4px;
  flex: 1;
  min-width: 0;
  overflow: hidden;
}

.oauth-ag-model-chip {
  display: inline-block;
  max-width: 112px;
  padding: 2px 7px;
  border-radius: 999px;
  background: var(--bg-surface-soft);
  border: 1px solid var(--border-color-global);
  color: var(--text-primary);
  font-size: 11px;
  line-height: 1.4;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-ag-model-more {
  flex-shrink: 0;
  padding: 2px 7px;
  border-radius: 999px;
  background: var(--bg-surface-soft);
  border: 1px solid var(--border-color-global);
  color: var(--text-color-secondary);
  font-size: 11px;
  line-height: 1.4;
  cursor: pointer;
}

.oauth-ag-models-empty {
  padding: 2px 8px;
  border-radius: 999px;
  border: 1px dashed var(--border-color-global);
  background: transparent;
  color: var(--text-color-secondary);
  font-family: inherit;
  font-size: 11px;
  line-height: 1.4;
  cursor: pointer;
  white-space: nowrap;
}

.oauth-ag-models-empty:hover {
  border-color: var(--primary-color, #3b82f6);
  color: var(--primary-color, #3b82f6);
}

.oauth-ag-cost-pill {
  flex-shrink: 0;
  padding: 2px 8px;
  border-radius: 999px;
  background: color-mix(in srgb, #6366f1 12%, transparent);
  color: #4f46e5;
  font-size: 11px;
  font-weight: 600;
  line-height: 1.4;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}

.oauth-ag-model-popover {
  max-width: 280px;
}

.oauth-ag-model-popover-title {
  font-size: 11px;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 6px;
}

.oauth-ag-model-popover-list {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}

.oauth-ag-quota-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--bg-surface-soft);
  border: 1px solid var(--border-color-global);
}

.oauth-ag-quota-item {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.oauth-ag-quota-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  min-width: 0;
}

.oauth-ag-quota-name {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  font-weight: 600;
  color: var(--text-primary);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-ag-quota-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
}

.oauth-ag-quota-dot.success { background: #10b981; }
.oauth-ag-quota-dot.warning { background: #f59e0b; }
.oauth-ag-quota-dot.error { background: #ef4444; }

.oauth-ag-quota-right {
  display: inline-flex;
  align-items: baseline;
  gap: 6px;
  flex-shrink: 0;
}

.oauth-ag-quota-reset {
  font-size: 11px;
  color: var(--text-color-secondary);
  white-space: nowrap;
}

.oauth-ag-quota-percent {
  font-size: 13px;
  font-weight: 700;
  font-variant-numeric: tabular-nums;
}

.oauth-ag-quota-percent.success { color: #10b981; }
.oauth-ag-quota-percent.warning { color: #d97706; }
.oauth-ag-quota-percent.error { color: #ef4444; }
.oauth-ag-quota-percent.muted { color: var(--text-color-secondary); }

.oauth-ag-quota-empty-bar {
  font-size: 11px;
  color: var(--text-color-secondary);
}

.oauth-ag-quota-empty {
  display: flex;
  flex-direction: column;
  justify-content: center;
  gap: 2px;
  padding: 10px 11px;
  border-radius: 10px;
  border: 1px dashed var(--border-color-global);
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
  font-size: 12px;
}

.oauth-ag-quota-empty small {
  font-size: 11px;
  opacity: 0.85;
}

.oauth-ag-traffic-card {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 8px 11px;
  border-radius: 10px;
  border: 1px solid var(--border-color-global);
  background: var(--bg-surface-soft);
  color: inherit;
  font-family: inherit;
  text-align: left;
  cursor: pointer;
  transition: border-color 0.16s ease, background-color 0.16s ease;
}

.oauth-ag-traffic-card:hover {
  border-color: var(--primary-color, #3b82f6);
}

.oauth-ag-traffic-metrics {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 8px;
}

.oauth-ag-metric {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.oauth-ag-metric-label {
  font-size: 10px;
  color: var(--text-color-secondary);
  line-height: 1.2;
}

.oauth-ag-metric-value {
  font-size: 12px;
  font-weight: 700;
  color: var(--text-primary);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.oauth-ag-metric-value.accent {
  color: var(--primary-color, #3b82f6);
}

.oauth-ag-traffic-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  padding-top: 6px;
  border-top: 1px dashed var(--border-color-global);
  font-size: 11px;
}

.oauth-ag-traffic-sub {
  color: var(--text-color-secondary);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* —— Antigravity 流量与额度详情弹窗 —— */
.ag-stats-modal-body {
  display: grid;
  gap: 14px;
  max-height: min(72vh, 740px);
  overflow-y: auto;
  padding: 1px 3px 1px 1px;
}

.ag-modal-account-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
}

.ag-modal-account-info {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  font-size: 12px;
  color: var(--text-color-secondary);
}

.ag-modal-email {
  color: var(--text-primary);
  font-weight: 500;
}

.ag-modal-quota-cards {
  display: grid;
  gap: 10px;
  margin-top: 12px;
}

.ag-modal-quota-card {
  padding: 11px 12px;
  border-radius: 8px;
  background: var(--bg-surface-soft);
  border: 1px solid var(--border-color-global);
  display: grid;
  gap: 8px;
}

.ag-modal-quota-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
}

.ag-modal-quota-head strong {
  color: var(--text-primary);
  font-size: 13px;
}

.ag-modal-quota-head small {
  color: var(--text-color-secondary);
  font-size: 11px;
}

.ag-modal-quota-pct {
  font-size: 13px;
  font-weight: 700;
  font-variant-numeric: tabular-nums;
}

.ag-modal-quota-pct.success { color: #10b981; }
.ag-modal-quota-pct.warning { color: #d97706; }
.ag-modal-quota-pct.error { color: #ef4444; }
.ag-modal-quota-pct.muted { color: var(--text-color-secondary); }

.ag-modal-quota-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 11px;
  color: var(--text-color-secondary);
}

.ag-modal-quota-empty,
.ag-modal-no-site,
.ag-model-empty {
  margin-top: 10px;
  padding: 12px;
  border-radius: 8px;
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
  font-size: 12px;
  text-align: center;
}

.ag-modal-enabled-models {
  margin-top: 12px;
  padding-top: 10px;
  border-top: 1px dashed var(--border-color-global);
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.ag-modal-enabled-label {
  font-size: 11px;
  color: var(--text-color-secondary);
}

.ag-modal-enabled-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 5px;
}

.ag-stats-section-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
}

.ag-stats-section-head > div {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 8px;
}

.ag-stats-section-head strong {
  color: var(--text-primary);
  font-size: 13px;
}

.ag-stats-section-head small {
  color: var(--text-color-secondary);
  font-size: 11px;
}

.ag-stat-compare {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 10px;
  margin-top: 12px;
}

.ag-stat-card {
  display: grid;
  gap: 6px;
  padding: 11px 12px;
  border-radius: 8px;
  border: 1px solid var(--border-color-global);
  background: var(--bg-surface-soft);
  color: inherit;
  font-family: inherit;
  text-align: left;
  cursor: pointer;
  transition: border-color 0.16s ease;
}

.ag-stat-card:hover {
  border-color: var(--primary-color, #3b82f6);
}

.ag-stat-card.current {
  border-color: color-mix(in srgb, var(--primary-color, #3b82f6) 55%, var(--border-color-global));
  background: color-mix(in srgb, var(--primary-color, #3b82f6) 6%, var(--bg-surface-soft));
}

.ag-stat-card h5 {
  margin: 0 0 4px;
  font-size: 12px;
  font-weight: 600;
  color: var(--text-primary);
}

.ag-stat-card .quota-compare-row {
  margin-top: 2px;
}

.ag-range-pills {
  display: inline-flex;
  gap: 4px;
  flex-wrap: wrap;
}

.ag-range-pill {
  padding: 3px 9px;
  border-radius: 999px;
  border: 1px solid var(--border-color-global);
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
  font-family: inherit;
  font-size: 11px;
  cursor: pointer;
}

.ag-range-pill.active {
  border-color: var(--primary-color, #3b82f6);
  background: color-mix(in srgb, var(--primary-color, #3b82f6) 12%, transparent);
  color: var(--primary-color, #3b82f6);
  font-weight: 600;
}

[data-theme='dark'] .oauth-ag-cost-pill {
  background: color-mix(in srgb, #818cf8 18%, transparent);
  color: #a5b4fc;
}

/* —— WorkBuddy 卡片固定尺寸三段进度条设计 —— */
.oauth-card-workbuddy .oauth-card-header {
  min-height: 92px;
  margin-bottom: 10px;
  padding-bottom: 10px;
}

.oauth-card-workbuddy .oauth-card-meta {
  padding-top: 12px;
}

.oauth-wb-panel {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin: 0 0 10px;
  min-width: 0;
}

.oauth-wb-group,
.oauth-wb-total-card {
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--bg-surface-soft);
  border: 1px solid var(--border-color-global);
}

.oauth-wb-group {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.oauth-wb-bar + .oauth-wb-bar {
  padding-top: 10px;
  border-top: 1px solid var(--border-color-soft);
}

.oauth-wb-total-card {
  background: color-mix(in srgb, #5b5ce6 5%, var(--bg-surface-soft));
  border-color: color-mix(in srgb, #5b5ce6 22%, var(--border-color-global));
}

.oauth-wb-bar {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}

.oauth-wb-bar-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 6px;
  min-width: 0;
}

.oauth-wb-bar-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-primary);
  white-space: nowrap;
  flex-shrink: 0;
}

.oauth-wb-bar-stat {
  font-size: 11px;
  color: var(--text-color-secondary);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.oauth-wb-bar-stat strong {
  color: var(--text-primary);
  font-weight: 600;
}

.oauth-wb-sep {
  margin: 0 3px;
  opacity: 0.7;
}

.oauth-wb-bar-sub {
  font-size: 10.5px;
  line-height: 1.35;
  color: var(--text-color-secondary);
  font-variant-numeric: tabular-nums;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-wb-total-sub {
  display: flex;
  flex-direction: column;
  gap: 1px;
  white-space: normal;
}

.oauth-wb-total-sub > span {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.oauth-wb-legacy-box {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.oauth-wb-empty {
  display: flex;
  flex-direction: column;
  justify-content: center;
  gap: 3px;
  padding: 18px 12px;
  border-radius: 10px;
  border: 1px dashed var(--border-color-global);
  background: var(--bg-surface-soft);
  color: var(--text-color-secondary);
  font-size: 12px;
  text-align: center;
}

.oauth-wb-empty small {
  font-size: 11px;
  opacity: 0.85;
}

[data-theme='dark'] .oauth-wb-total-card {
  background: color-mix(in srgb, #818cf8 10%, var(--bg-surface-soft));
  border-color: color-mix(in srgb, #818cf8 28%, var(--border-color-global));
}

@media (max-width: 720px) {
  .oauth-grid,
  .account-kpi-row,
  .account-meta-grid,
  .inspection-summary-grid,
  .inspection-log-row,
  .ag-stat-compare {
    grid-template-columns: 1fr;
  }

  .oauth-card-header,
  .inspection-content,
  .reset-credit-item {
    align-items: stretch;
    flex-direction: column;
  }

  .oauth-export-toolbar,
  .oauth-card-actions {
    flex-wrap: wrap;
  }

  .oauth-url-row {
    grid-template-columns: 1fr;
  }

  .oauth-model-row {
    grid-template-columns: 30px minmax(0, 1fr) auto;
  }

  .oauth-model-row :deep(.n-input) {
    grid-column: 2 / -1;
  }

  .reset-credit-expiry {
    text-align: left;
  }
}
</style>

<style>
.oauth-provider-filter-a11y {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}
.n-base-select-option .oauth-provider-filter-a11y {
  display: none;
}
/* 表格视图单元格——必须是非 scoped 全局块。
   原因：这些 class 都出现在 NDataTable columns 的 h() 渲染函数里，由 Naive UI 的 Cell
   组件在自己的渲染上下文中调用，元素上没有本组件的 data-v 属性，scoped 选择器永远匹配不上。
   所有类名均带 oauth-table- 前缀，不会污染全局。 */
.oauth-table-name-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}
.oauth-table-name {
  font-weight: 500;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.oauth-table-sub {
  font-size: 12px;
  color: var(--text-color-secondary, #888);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.oauth-table-email { font-size: 11px; }
.oauth-table-provider-tag {
  max-width: 100%;
}
.oauth-table-provider-tag .n-tag__content {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
/* 网格三列（标签｜条｜百分比）：标签列取组内最宽（fit-content 上限 136px），
   上下窗口行的进度条与百分比随之纵向对齐成列，不再跟着各自标签宽度左右漂移 */
.oauth-table-windows {
  display: grid;
  grid-template-columns: fit-content(136px) minmax(110px, 1fr) auto;
  align-items: center;
  gap: 5px 8px;
}
/* 行容器只做语义分组：display:contents 让「文字/条/百分比」直接成为网格项；
   纯文本行用整行跨列（grid-column: 1 / -1）实现分行并使用整格宽度，带进度条行仍钉死各自列纵向对齐 */
.oauth-table-window-row {
  display: contents;
}
.oauth-table-window-name {
  grid-column: 1;
}
.oauth-table-window-label-only,
.oauth-table-window-none {
  grid-column: 1 / -1;
}
.oauth-table-window-bar {
  grid-column: 2;
}
.oauth-table-window-pct {
  grid-column: 3;
}
.oauth-table-window-name {
  /* 数值型窗口（企业周期（已用 8/100）、积分（3/10）等）短名按内容自适应，超长省略悬浮看全 */
  min-width: 0;
  font-size: 12px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.oauth-table-window-bar .n-progress {
  display: block;
}
.oauth-table-window-bar .n-progress-graph-line {
  padding: 0;
}
.oauth-table-window-bar .n-progress-graph-line-rail,
.oauth-table-window-bar .n-progress-graph-line-fill {
  height: 8px !important;
  border-radius: 999px;
}
.oauth-table-window-bar .n-progress-graph-line-rail {
  background: var(--border-color-soft, #e5eaf3);
}
.oauth-table-window-pct {
  flex-shrink: 0;
  width: 42px;
  text-align: right;
  font-size: 12px;
  color: var(--text-color-secondary, #666);
  font-variant-numeric: tabular-nums;
}
.oauth-table-window-none {
  min-width: 0;
  font-size: 12px;
  color: var(--text-color-secondary, #888);
}
.oauth-table-window-label-only {
  min-width: 0;
  font-size: 12px;
  color: var(--text-color-secondary, #666);
  line-height: 1.4;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.oauth-table-nowrap {
  white-space: nowrap;
}
/* Token 列不折行 */
.oauth-table-token {
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
/* 操作按钮——单行精简展示（主操作 + 更多下拉） */
.oauth-table-actions {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}
.oauth-table-actions .n-button {
  --n-height: 24px;
  font-size: 12px;
  padding: 0 8px;
  border-radius: 4px;
}
</style>
