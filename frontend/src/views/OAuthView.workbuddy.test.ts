import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, defineComponent, nextTick, ssrContextKey, type App, type Ref } from 'vue'
import OAuthView from './OAuthView.vue'
import oauthTemplate from './OAuthView.vue?raw'
import * as api from '@/api/oauth'
import * as deviceApi from '@/api/deviceOauth'
import { getAccountNetworkCapabilities, getAccountNetworkSummaries, getAccountProxyOptions } from '@/api/accountNetwork'
import type { WorkBuddyQuotaSummary } from './oauthWorkBuddyDisplay'

const mocks = vi.hoisted(() => ({ message: { warning: vi.fn(), success: vi.fn(), error: vi.fn(), info: vi.fn() } }))
vi.mock('vue-router', () => ({ useRoute: () => ({ hash: '', query: {} }), useRouter: () => ({ replace: vi.fn() }) }))
vi.mock('@/composables/useCurrency', () => ({ useCurrency: () => ({ formatTotalCost: (value: number) => `$${value}`, setUsdToCny: vi.fn() }) }))
vi.mock('naive-ui', () => ({
  NAlert: {}, NCard: {}, NButton: {}, NButtonGroup: {}, NDropdown: {}, NSpace: {}, NTag: {}, NEmpty: {}, NSpin: {}, NModal: {}, NInput: {}, NPopconfirm: {}, NPopover: {}, NProgress: {}, NCheckbox: {}, NTabs: {}, NTabPane: {}, NSelect: {}, NDataTable: {},
  useMessage: () => mocks.message
}))
vi.mock('@/api/oauth', async (original) => ({
  ...await original<typeof import('@/api/oauth')>(),
  listOAuthAccounts: vi.fn(), listGoogleAccounts: vi.fn(), listKimiAccounts: vi.fn(), listXaiAccounts: vi.fn()
}))
vi.mock('@/api/deviceOauth', async (original) => ({
  ...await original<typeof import('@/api/deviceOauth')>(), fetchDeviceOAuthAccounts: vi.fn(), fetchDeviceOAuthVendors: vi.fn()
}))
vi.mock('@/api/accountNetwork', async (original) => ({
  ...await original<typeof import('@/api/accountNetwork')>(), getAccountNetworkCapabilities: vi.fn(), getAccountNetworkSummaries: vi.fn(), getAccountProxyOptions: vi.fn()
}))

interface WorkBuddySetup {
  accounts: Ref<Array<{ id: string; provider: string; windows?: deviceApi.DeviceOAuthWindow[] }>>
  workBuddySummaries: Ref<Record<string, WorkBuddyQuotaSummary>>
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

async function mountOAuth(): Promise<WorkBuddySetup> {
  let state!: WorkBuddySetup
  const component = OAuthView as unknown as { setup(props: object, context: { expose: () => void }): WorkBuddySetup }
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
  vi.mocked(api.listGoogleAccounts).mockResolvedValue([])
  vi.mocked(api.listKimiAccounts).mockResolvedValue([])
  vi.mocked(api.listXaiAccounts).mockResolvedValue([])
  vi.mocked(deviceApi.fetchDeviceOAuthVendors).mockResolvedValue([
    { vendorKey: 'workbuddy-cn', label: 'WorkBuddy', chatSupported: true, modelFetchSupported: true },
    { vendorKey: 'workbuddy-global', label: 'WorkBuddy AI', chatSupported: true, modelFetchSupported: true }
  ])
  vi.mocked(getAccountNetworkCapabilities).mockResolvedValue({ ready: false })
  vi.mocked(getAccountNetworkSummaries).mockResolvedValue([])
  vi.mocked(getAccountProxyOptions).mockResolvedValue([])
})

afterEach(() => {
  app?.unmount()
  app = undefined
  vi.unstubAllGlobals()
})

describe('OAuthView WorkBuddy card 3-progress-bar integration', () => {
  it('preserves window id and limitWindowSeconds from device OAuth API and builds 3 WorkBuddy progress bars', async () => {
    expect(oauthTemplate).toContain('v-else-if="isWorkBuddyProvider(acc.provider)" class="oauth-wb-panel"')
    expect(oauthTemplate).toContain('min-height: 440px;')

    const futureReset = new Date(Date.now() + 2 * 86_400_000).toISOString()
    const futureExp = new Date(Date.now() + 6 * 86_400_000)
    const expStr = `${futureExp.getUTCFullYear()}-${String(futureExp.getUTCMonth() + 1).padStart(2, '0')}-${String(futureExp.getUTCDate()).padStart(2, '0')} 10:54`

    const wbAccount: deviceApi.DeviceOAuthAccount = {
      id: 'wb-1',
      vendorKey: 'workbuddy-cn',
      vendorLabel: 'WorkBuddy',
      displayName: 'Kai',
      email: null,
      isEnabled: true,
      manuallyDisabled: false,
      disabledByFeatureToggle: false,
      requiresReauth: false,
      tokenExpiresAt: null,
      linkedSiteId: 'site-wb-1',
      modelImportSupported: true,
      createdAt: '2026-11-01T00:00:00Z',
      lastQuotaCheckedAt: '2026-11-28T05:00:00Z',
      planType: 'Free Plan',
      windows: [
        { id: 'wb_credits', label: '积分 · 369.81 / 500', usedPercent: 26, resetAtUtc: futureReset, limitWindowSeconds: 30 * 86400, resetLabel: '重置于 2026-11-30 23:59' },
        { id: 'wb_extra', label: '额外积分 · 3001 / 4501', usedPercent: 33.3, resetAtUtc: futureExp.toISOString(), limitWindowSeconds: null, resetLabel: `100 积分将于 ${expStr} 过期` },
        { id: 'wb_total', label: '积分合计 · 3370.81 / 5001', usedPercent: 32.6, resetAtUtc: futureReset, limitWindowSeconds: 30 * 86400, resetLabel: `重置于 2026-11-30 23:59 · 100 积分将于 ${expStr} 过期` }
      ]
    }
    vi.mocked(deviceApi.fetchDeviceOAuthAccounts).mockResolvedValue([wbAccount])

    const state = await mountOAuth()

    expect(state.accounts.value[0].windows?.map(w => w.id)).toEqual(['wb_credits', 'wb_extra', 'wb_total'])
    expect(state.accounts.value[0].windows?.[0].limitWindowSeconds).toBe(30 * 86400)

    const summary = state.workBuddySummaries.value['wb-1']
    expect(summary.mode).toBe('three-bars')
    expect(summary.bars.map(b => b.title)).toEqual(['积分', '额外积分', '积分合计'])
    expect(summary.bars[0].paceText).toMatch(/^配速 /)
    expect(summary.bars[1].expiryText).toContain('100 积分将于')
    expect(summary.bars[2].displayValue).toBe('3,370.81 / 5,001 积分')
  })
})
