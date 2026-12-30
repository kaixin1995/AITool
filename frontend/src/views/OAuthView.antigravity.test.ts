import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, defineComponent, nextTick, ssrContextKey, type App, type Ref } from 'vue'
import OAuthView from './OAuthView.vue'
import oauthTemplate from './OAuthView.vue?raw'
import * as api from '@/api/oauth'
import * as deviceApi from '@/api/deviceOauth'
import * as sitesApi from '@/api/sites'
import * as usageLogsApi from '@/api/usageLogs'
import * as analyticsApi from '@/api/analytics'
import { getAccountNetworkCapabilities, getAccountNetworkSummaries, getAccountProxyOptions } from '@/api/accountNetwork'

const mocks = vi.hoisted(() => ({ message: { warning: vi.fn(), success: vi.fn(), error: vi.fn(), info: vi.fn() } }))
vi.mock('vue-router', () => ({ useRoute: () => ({ hash: '', query: {} }), useRouter: () => ({ replace: vi.fn() }) }))
vi.mock('@/composables/useCurrency', () => ({ useCurrency: () => ({ formatTotalCost: (value: number) => `$${value.toFixed(2)}`, setUsdToCny: vi.fn() }) }))
vi.mock('naive-ui', () => ({
  NAlert: {}, NCard: {}, NButton: {}, NButtonGroup: {}, NDropdown: {}, NSpace: {}, NTag: {}, NEmpty: {}, NSpin: {}, NModal: {}, NInput: {}, NPopconfirm: {}, NPopover: {}, NProgress: {}, NCheckbox: {}, NTabs: {}, NTabPane: {}, NSelect: {}, NDataTable: {},
  useMessage: () => mocks.message
}))
vi.mock('@/api/oauth', async (original) => ({
  ...await original<typeof import('@/api/oauth')>(),
  listOAuthAccounts: vi.fn(), listGoogleAccounts: vi.fn(), listKimiAccounts: vi.fn(), listXaiAccounts: vi.fn(),
  getGoogleQuotaPeriods: vi.fn()
}))
vi.mock('@/api/deviceOauth', async (original) => ({
  ...await original<typeof import('@/api/deviceOauth')>(), fetchDeviceOAuthAccounts: vi.fn(), fetchDeviceOAuthVendors: vi.fn()
}))
vi.mock('@/api/accountNetwork', async (original) => ({
  ...await original<typeof import('@/api/accountNetwork')>(), getAccountNetworkCapabilities: vi.fn(), getAccountNetworkSummaries: vi.fn(), getAccountProxyOptions: vi.fn()
}))
vi.mock('@/api/sites', async (original) => ({
  ...await original<typeof import('@/api/sites')>(), listSites: vi.fn()
}))
vi.mock('@/api/usageLogs', async (original) => ({
  ...await original<typeof import('@/api/usageLogs')>(), getUsageLogSummary: vi.fn(), listUsageLogs: vi.fn()
}))
vi.mock('@/api/analytics', async (original) => ({
  ...await original<typeof import('@/api/analytics')>(), getAnalyticsDashboard: vi.fn()
}))

interface AntigravityOAuthSetup {
  accounts: Ref<Array<api.GoogleAccountSummary & { provider: string }>>
  accountTableRows: Ref<Array<{ id: string; windows: Array<{ label: string }> }>>
  quotaPeriods: Ref<Record<string, api.CodexQuotaPeriod[]>>
  quotaWindowCards: Ref<Array<{ window: { id: string }; period?: { requestCount: number; totalTokens: number } }>>
  antigravityCardStats: Ref<Record<string, { siteId: string | null; day: { totalRequests: number } | null; week: { totalRequests: number } | null; loading: boolean; loaded: boolean }>>
  antigravityStatsModal: Ref<boolean>
  antigravityStatsLoading: Ref<boolean>
  antigravityStatsModelsLoading: Ref<boolean>
  antigravityModalModels: Ref<Array<{ model: string; requests: number; totalTokens: number }>>
  antigravityModalFromFallbackLogs: Ref<boolean>
  antigravityModalLogsPartial: Ref<boolean>
  antigravityGoogleWindows(acc: unknown): Array<{ id: string; label: string }>
  antigravityGoogleModels(acc: unknown): string[]
  openQuotaPeriods(acc: unknown): void
  openAntigravityStats(acc: unknown): Promise<void>
}

const renderer = createRenderer<object, object>({
  patchProp: () => {}, insert: () => {}, remove: () => {}, createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  setText: () => {}, setElementText: () => {}, parentNode: () => null, nextSibling: () => null
})

let app: App | undefined
async function flushAsync() {
  for (let i = 0; i < 20; i++) await Promise.resolve()
  await nextTick()
}

async function mountOAuth(): Promise<AntigravityOAuthSetup> {
  let state!: AntigravityOAuthSetup
  const component = OAuthView as unknown as { setup(props: object, context: { expose: () => void }): AntigravityOAuthSetup }
  app = renderer.createApp(defineComponent({ setup() { state = component.setup({}, { expose: () => {} }); return () => null } }))
  app.provide(ssrContextKey, {})
  app.mount({})
  await flushAsync()
  return state
}

beforeEach(() => {
  vi.resetAllMocks()
  vi.stubGlobal('localStorage', { getItem: () => null, setItem: vi.fn() })
  vi.stubGlobal('document', { visibilityState: 'hidden' })
  vi.mocked(api.listOAuthAccounts).mockResolvedValue([])
  vi.mocked(api.listKimiAccounts).mockResolvedValue([])
  vi.mocked(api.listXaiAccounts).mockResolvedValue([])
  vi.mocked(api.getGoogleQuotaPeriods).mockResolvedValue([])
  vi.mocked(deviceApi.fetchDeviceOAuthAccounts).mockResolvedValue([])
  vi.mocked(deviceApi.fetchDeviceOAuthVendors).mockResolvedValue([{ vendorKey: 'claude', label: 'Claude', chatSupported: true, modelFetchSupported: true }])
  vi.mocked(getAccountNetworkCapabilities).mockResolvedValue({ ready: false })
  vi.mocked(getAccountNetworkSummaries).mockResolvedValue([])
  vi.mocked(getAccountProxyOptions).mockResolvedValue([])
})

afterEach(() => {
  app?.unmount()
  app = undefined
  vi.unstubAllGlobals()
})

describe('OAuthView Antigravity card & traffic modal integration', () => {
  const googleAccount: api.GoogleAccountSummary = {
    id: 'ag-1',
    displayName: 'AntigravityDemo',
    email: 'antigravity@example.com',
    accountKind: 'Antigravity',
    projectId: 'demo-project-12345',
    subscriptionTier: 'pro',
    creditAmount: null,
    isEnabled: true,
    disabledByUpstream: false,
    isQuotaCooling: false,
    quotaCoolingUntil: null,
    selectedModels: ['claude-sonnet-4-5', 'gemini-2.5-pro', 'gemini-3-flash'],
    windows: [
      { id: 'claude-gpt-oss', label: 'Claude/GPT-OSS 系列', usedPercent: 57, resetLabel: '1小时后重置' },
      { id: 'gemini', label: 'Gemini 系列', usedPercent: 2, resetLabel: '4小时后重置' }
    ],
    lastQuotaCheckedAt: '2026-11-28T05:37:04Z',
    tokenExpiresAt: '2026-11-28T07:08:41Z',
    createdAt: '2026-11-20T00:00:00Z'
  }

  it('filters out Claude buckets/models on both cards and table rows, hides card model chips and traffic box, and keeps card grid dimensions untouched', async () => {
    expect(oauthTemplate).toContain("v-if=\"acc.provider === 'antigravity'\" class=\"oauth-ag-panel\"")
    expect(oauthTemplate).not.toContain('class="oauth-ag-models-row"')
    expect(oauthTemplate).not.toContain('class="oauth-ag-traffic-card"')
    expect(oauthTemplate).toContain('oauth-ag-period-trigger')
    expect(oauthTemplate).toContain('min-height: 440px;')

    vi.mocked(api.listGoogleAccounts).mockResolvedValue([googleAccount])
    vi.mocked(sitesApi.listSites).mockImplementation(async (includeManaged = false) => includeManaged ? [{
      id: 'site-ag-1', name: 'AntigravityDemo', baseUrl: 'https://cloudcode-pa.googleapis.com', endpointPathMode: 'standard-root',
      apiKeyMasked: 'ya29', keyCount: 1, supportsOpenAi: false, supportsAnthropic: false, supportsResponses: false,
      protocolType: 'Gemini', isEnabled: true, createdAt: '2026-11-20T00:00:00Z'
    }] : [])
    vi.mocked(usageLogsApi.getUsageLogSummary).mockResolvedValue({
      totalRequests: 14, failedRequests: 1, successRate: 92.86, totalTokens: 82_000, totalCostUsd: 0.25, maxDurationMs: 2100
    })

    const state = await mountOAuth()
    await flushAsync()

    const acc = state.accounts.value[0]
    expect(state.antigravityGoogleWindows(acc).map(w => w.id)).toEqual(['gemini'])
    expect(state.antigravityGoogleModels(acc)).toEqual(['gemini-2.5-pro', 'gemini-3-flash'])
    expect(state.accountTableRows.value[0].windows.map(w => w.label)).toEqual(['Gemini 系列'])
    expect(state.antigravityCardStats.value['ag-1']).toMatchObject({
      siteId: 'site-ag-1',
      loaded: true,
      loading: false,
      day: { totalRequests: 14 }
    })
  })

  it('displays Gemini 5H and weekly windows in order on Antigravity cards and table rows', async () => {
    const dualWindowAccount: api.GoogleAccountSummary = {
      ...googleAccount,
      windows: [
        { id: 'claude-gpt-oss', label: 'Claude/GPT-OSS 系列', usedPercent: 57, resetLabel: '1小时后重置' },
        { id: 'gemini-weekly', label: 'Gemini 周配额', usedPercent: 54, resetLabel: '5天19小时后重置' },
        { id: 'gemini-5h', label: 'Gemini 5H', usedPercent: 37, resetLabel: '4小时6分后重置' }
      ]
    }
    vi.mocked(api.listGoogleAccounts).mockResolvedValue([dualWindowAccount])
    vi.mocked(sitesApi.listSites).mockResolvedValue([])

    const state = await mountOAuth()
    await flushAsync()

    const acc = state.accounts.value[0]
    expect(state.antigravityGoogleWindows(acc).map(w => w.id)).toEqual(['gemini-5h', 'gemini-weekly'])
    expect(state.accountTableRows.value[0].windows.map(w => w.label)).toEqual(['Gemini 5H', 'Gemini 周配额'])
  })

  it('resets model breakdown loading spinner when analytics succeeds and retries once on pending status', async () => {
    vi.mocked(api.listGoogleAccounts).mockResolvedValue([googleAccount])
    vi.mocked(sitesApi.listSites).mockImplementation(async (includeManaged = false) => includeManaged ? [{
      id: 'site-ag-1', name: 'AntigravityDemo', baseUrl: 'https://cloudcode-pa.googleapis.com', endpointPathMode: 'standard-root',
      apiKeyMasked: 'ya29', keyCount: 1, supportsOpenAi: false, supportsAnthropic: false, supportsResponses: false,
      protocolType: 'Gemini', isEnabled: true, createdAt: '2026-11-20T00:00:00Z'
    }] : [])
    vi.mocked(usageLogsApi.getUsageLogSummary).mockResolvedValue({
      totalRequests: 5, failedRequests: 0, successRate: 100, totalTokens: 20_000, totalCostUsd: 0.12, maxDurationMs: 900
    })
    vi.mocked(analyticsApi.getAnalyticsDashboard)
      .mockResolvedValueOnce({ status: 'pending', retryAfterMs: 10 })
      .mockResolvedValueOnce({
        modelDistribution: [
          { key: 'claude-sonnet-4-5', label: 'claude-sonnet-4-5', requestCount: 3, totalTokens: 9000, totalCostUsd: 0.08 },
          { key: 'gemini-2.5-pro', label: 'gemini-2.5-pro', requestCount: 5, successCount: 5, failedCount: 0, totalTokens: 20_000, totalCostUsd: 0.12, averageTotalDurationMs: 700 }
        ]
      } as unknown as analyticsApi.AnalyticsDashboard)

    const state = await mountOAuth()
    await flushAsync()

    await state.openAntigravityStats(state.accounts.value[0])

    expect(state.antigravityStatsModal.value).toBe(true)
    expect(state.antigravityStatsLoading.value).toBe(false)
    expect(state.antigravityStatsModelsLoading.value).toBe(false)
    expect(state.antigravityModalFromFallbackLogs.value).toBe(false)
    expect(state.antigravityModalModels.value).toHaveLength(1)
    expect(state.antigravityModalModels.value[0].model).toBe('gemini-2.5-pro')
  })

  it('falls back to usage logs cleanly without flagging partial warning when all logs fit on page 1', async () => {
    vi.mocked(api.listGoogleAccounts).mockResolvedValue([googleAccount])
    vi.mocked(sitesApi.listSites).mockImplementation(async (includeManaged = false) => includeManaged ? [{
      id: 'site-ag-1', name: 'AntigravityDemo', baseUrl: 'https://cloudcode-pa.googleapis.com', endpointPathMode: 'standard-root',
      apiKeyMasked: 'ya29', keyCount: 1, supportsOpenAi: false, supportsAnthropic: false, supportsResponses: false,
      protocolType: 'Gemini', isEnabled: true, createdAt: '2026-11-20T00:00:00Z'
    }] : [])
    vi.mocked(usageLogsApi.getUsageLogSummary).mockResolvedValue({
      totalRequests: 2, failedRequests: 0, successRate: 100, totalTokens: 6000, totalCostUsd: 0.02, maxDurationMs: 500
    })
    vi.mocked(analyticsApi.getAnalyticsDashboard).mockRejectedValue(new Error('queue busy'))
    vi.mocked(usageLogsApi.listUsageLogs).mockResolvedValue({
      page: 1,
      pageSize: 100,
      totalCount: 2,
      totalPages: 1,
      items: [
        { attemptedModel: 'claude-opus-4-6', requestModel: 'claude-opus-4-6', status: 'success', totalTokens: 1000, costUsd: 0.01, totalDurationMs: 400 },
        { attemptedModel: 'gemini-3-flash', requestModel: 'gemini-3-flash', status: 'success', totalTokens: 5000, costUsd: 0.01, totalDurationMs: 500 }
      ] as unknown as usageLogsApi.UsageLogItem[]
    })

    const state = await mountOAuth()
    await flushAsync()

    await state.openAntigravityStats(state.accounts.value[0])

    expect(state.antigravityStatsModelsLoading.value).toBe(false)
    expect(state.antigravityModalFromFallbackLogs.value).toBe(true)
    expect(state.antigravityModalLogsPartial.value).toBe(false)
    expect(state.antigravityModalModels.value.map(m => m.model)).toEqual(['gemini-3-flash'])
  })

  it('loads 5H and weekly quota periods for Antigravity accounts and resolves linkedSiteId directly', async () => {
    const dualWithSite: api.GoogleAccountSummary = {
      ...googleAccount,
      linkedSiteId: 'site-direct-1',
      windows: [
        { id: 'gemini-5h', label: 'Gemini 5H', usedPercent: 20, resetLabel: '4小时后重置' },
        { id: 'gemini-weekly', label: 'Gemini 周配额', usedPercent: 10, resetLabel: '6天后重置' }
      ]
    }
    vi.mocked(api.listGoogleAccounts).mockResolvedValue([dualWithSite])
    vi.mocked(api.getGoogleQuotaPeriods).mockResolvedValue([
      {
        id: 'p-5h', windowId: 'gemini-5h', label: 'Gemini 5H',
        startAt: '2026-12-29T10:00:00Z', resetAt: '2026-12-29T15:00:00Z', endAt: null,
        firstObservedAt: '2026-12-29T10:05:00Z', lastObservedAt: '2026-12-29T11:00:00Z',
        aggregatedAt: '2026-12-29T11:00:00Z', usedPercent: 20, boundaryUncertain: false, isCurrent: true,
        inputTokens: 1000, cachedTokens: 2000, outputTokens: 300, totalTokens: 3300,
        requestCount: 5, successCount: 5, lastUsageAt: '2026-12-29T10:59:00Z',
        unknownCount: 0, estimatedCostUsd: null, unpricedCount: 5, models: []
      },
      {
        id: 'p-wk', windowId: 'gemini-weekly', label: 'Gemini 周配额',
        startAt: '2026-12-25T10:00:00Z', resetAt: '2027-01-01T10:00:00Z', endAt: null,
        firstObservedAt: '2026-12-29T10:05:00Z', lastObservedAt: '2026-12-29T11:00:00Z',
        aggregatedAt: '2026-12-29T11:00:00Z', usedPercent: 10, boundaryUncertain: false, isCurrent: true,
        inputTokens: 5000, cachedTokens: 10000, outputTokens: 1500, totalTokens: 16500,
        requestCount: 18, successCount: 18, lastUsageAt: '2026-12-29T10:59:00Z',
        unknownCount: 0, estimatedCostUsd: null, unpricedCount: 18, models: []
      }
    ])
    vi.mocked(usageLogsApi.getUsageLogSummary).mockResolvedValue({
      totalRequests: 5, failedRequests: 0, successRate: 100, totalTokens: 3300, totalCostUsd: 0, maxDurationMs: 900
    })

    const state = await mountOAuth()
    await flushAsync()

    expect(api.getGoogleQuotaPeriods).toHaveBeenCalledWith('ag-1')
    expect(sitesApi.listSites).not.toHaveBeenCalled()
    expect(state.antigravityCardStats.value['ag-1']?.siteId).toBe('site-direct-1')
    expect(state.quotaPeriods.value['ag-1']).toHaveLength(2)

    state.openQuotaPeriods(state.accounts.value[0])
    expect(state.quotaWindowCards.value.map(c => c.window.id)).toEqual(['gemini-5h', 'gemini-weekly'])
    expect(state.quotaWindowCards.value[0].period?.requestCount).toBe(5)
    expect(state.quotaWindowCards.value[1].period?.totalTokens).toBe(16500)
  })
})
