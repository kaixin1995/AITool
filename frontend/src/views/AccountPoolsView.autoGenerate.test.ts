import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, defineComponent, nextTick, ssrContextKey, type App, type Ref } from 'vue'
import AccountPoolsView from './AccountPoolsView.vue'
import * as api from '@/api/accountPools'
import type { AutoPoolPreviewItem } from '@/api/accountPools'

const mocks = vi.hoisted(() => ({ message: { error: vi.fn(), warning: vi.fn(), success: vi.fn() } }))
vi.mock('naive-ui', () => ({
  NButton: {}, NCard: {}, NCheckbox: {}, NEmpty: {}, NInput: {}, NModal: {}, NPopconfirm: {},
  NRadio: {}, NRadioGroup: {}, NSelect: {}, NSpace: {}, NSpin: {}, NSwitch: {}, NTag: {}, NTooltip: {},
  useMessage: () => mocks.message,
}))
vi.mock('@/api/accountPools', async original => ({
  ...await original<typeof import('@/api/accountPools')>(),
  fetchAccountPools: vi.fn(),
  fetchPoolSyncStatus: vi.fn(),
  previewAutoAccountPools: vi.fn(),
  autoGenerateAccountPools: vi.fn(),
}))

interface AutoGenerateSetup {
  autoModal: Ref<boolean>
  autoPreviewItems: Ref<AutoPoolPreviewItem[]>
  autoSelectedVendors: Ref<string[]>
  autoPriorityMode: Ref<'oauth_first' | 'site_first' | 'equal'>
  autoImportModels: Ref<boolean>
  autoClaimRoutes: Ref<boolean>
  openAutoGenerate(): Promise<void>
  toggleAutoVendor(vendorKey: string, checked: boolean): void
  handleAutoGenerate(): Promise<void>
}

const renderer = createRenderer<object, object>({
  patchProp: () => {}, insert: () => {}, remove: () => {}, createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  setText: () => {}, setElementText: () => {}, parentNode: () => null, nextSibling: () => null,
})

let app: App | undefined

async function mountView(props: Record<string, unknown> = {}, emitSpy = vi.fn()): Promise<AutoGenerateSetup> {
  let state!: AutoGenerateSetup
  const component = AccountPoolsView as unknown as {
    setup(p: Record<string, unknown>, context: { expose: () => void; emit: (e: string) => void }): AutoGenerateSetup
  }
  app = renderer.createApp(defineComponent({
    setup() {
      state = component.setup(props, { expose: () => {}, emit: emitSpy })
      return () => null
    },
  }))
  app.provide(ssrContextKey, {})
  app.mount({})
  await Promise.resolve()
  await nextTick()
  return state
}

function previewItem(vendorKey: string, poolName: string): AutoPoolPreviewItem {
  return {
    vendorKey,
    vendorLabel: vendorKey,
    action: 'create',
    existingPoolId: null,
    poolName,
    oauthCount: 2,
    siteCount: 1,
    unmappedCount: 0,
    modelCount: 5,
    claimableRouteCount: 0,
    conflictRouteCount: 0,
    members: [],
  }
}

beforeEach(() => {
  vi.resetAllMocks()
  vi.mocked(api.fetchAccountPools).mockResolvedValue([])
  vi.mocked(api.fetchPoolSyncStatus).mockResolvedValue({ scanFailure: null, poolFailures: {} })
})
afterEach(() => { app?.unmount(); app = undefined })

describe('一键生成/更新号池', () => {
  it('全选预览项提交时 vendorKeys 传 undefined 并展示汇总结果', async () => {
    vi.mocked(api.previewAutoAccountPools).mockResolvedValueOnce({
      items: [previewItem('codex', 'Codex 号池'), previewItem('claude', 'Claude 号池')],
      unclassifiedUnmappedSites: [],
    })
    vi.mocked(api.autoGenerateAccountPools).mockResolvedValueOnce({
      createdCount: 2,
      updatedCount: 0,
      pools: [
        {
          poolId: 'p1', name: 'Codex 号池', vendorKey: 'codex', vendorLabel: 'Codex', action: 'created',
          oauthCount: 2, siteCount: 1,
          sync: { poolId: 'p1', name: 'Codex 号池', memberCount: 3, modelCount: 5, ruleCount: 15, skippedModels: [] },
        },
      ],
      bootstrap: { bootstrappedAccounts: 2, bootstrappedSites: 1, importedModels: 10, warnings: [] },
    })

    const state = await mountView()
    await state.openAutoGenerate()

    expect(state.autoModal.value).toBe(true)
    expect(state.autoSelectedVendors.value).toEqual(['codex', 'claude'])

    await state.handleAutoGenerate()

    expect(api.autoGenerateAccountPools).toHaveBeenCalledWith({
      vendorKeys: undefined,
      autoImportModels: true,
      priorityMode: 'oauth_first',
      claimExistingRoutes: true,
    })
    expect(state.autoModal.value).toBe(false)
    expect(mocks.message.success).toHaveBeenCalledWith(expect.stringContaining('新建 2 个号池'))
    expect(mocks.message.success).toHaveBeenCalledWith(expect.stringContaining('自动补齐 3 个账号/站点'))
  })

  it('取消部分勾选时仅提交选中的 vendorKeys', async () => {
    vi.mocked(api.previewAutoAccountPools).mockResolvedValueOnce({
      items: [previewItem('codex', 'Codex 号池'), previewItem('claude', 'Claude 号池')],
      unclassifiedUnmappedSites: [],
    })
    vi.mocked(api.autoGenerateAccountPools).mockResolvedValueOnce({
      createdCount: 1,
      updatedCount: 0,
      pools: [],
      bootstrap: { bootstrappedAccounts: 0, bootstrappedSites: 0, importedModels: 0, warnings: [] },
    })

    const state = await mountView()
    await state.openAutoGenerate()
    state.toggleAutoVendor('claude', false)
    state.autoPriorityMode.value = 'site_first'

    await state.handleAutoGenerate()

    expect(api.autoGenerateAccountPools).toHaveBeenCalledWith({
      vendorKeys: ['codex'],
      autoImportModels: true,
      priorityMode: 'site_first',
      claimExistingRoutes: true,
    })
  })

  it('传入 autoOpenGenerate 时自动拉起预览并通知父组件消费标记', async () => {
    vi.mocked(api.previewAutoAccountPools).mockResolvedValueOnce({
      items: [previewItem('codex', 'Codex 号池')],
      unclassifiedUnmappedSites: [],
    })
    const emitSpy = vi.fn()
    const state = await mountView({ autoOpenGenerate: true }, emitSpy)
    await Promise.resolve()
    await nextTick()

    expect(emitSpy).toHaveBeenCalledWith('consumed-auto-open')
    expect(state.autoModal.value).toBe(true)
    expect(api.previewAutoAccountPools).toHaveBeenCalledTimes(1)
  })
})
