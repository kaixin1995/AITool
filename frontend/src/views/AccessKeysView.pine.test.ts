import { describe, expect, it, vi } from 'vitest'
import { createRenderer, defineComponent, ref, ssrContextKey, type Ref } from 'vue'
import { pineKey } from '@/composables/usePine'
import * as api from '@/api/accessKeys'
import AccessKeysView from './AccessKeysView.vue'

vi.mock('naive-ui', () => ({ useMessage: () => ({ error: vi.fn() }) }))
vi.mock('@/api/routes', () => ({ getRouteEntries: async () => [] }))
vi.mock('@/api/accessKeys', () => ({ listAccessKeys: vi.fn(), getAccessKeyPlain: vi.fn() }))

const renderer = createRenderer<object, object>({
  patchProp() {}, insert() {}, remove() {}, setText() {}, setElementText() {},
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  parentNode: () => null, nextSibling: () => null
})

interface Setup {
  keySearch: Ref<string>
  visibleKeys: Ref<api.AccessKeyItem[]>
  revealedKeys: Ref<Record<string, string>>
  handleToggleReveal(row: api.AccessKeyItem): Promise<void>
}

const row = { id: 'a', keyName: 'demo', maskedValue: '***', isEnabled: true, allowedRouteNames: [] }

async function mount() {
  vi.mocked(api.listAccessKeys).mockResolvedValue([row])
  let view!: Setup
  const pine = ref(true)
  const app = renderer.createApp(defineComponent({
    setup() {
      view = (AccessKeysView as unknown as { setup: (props: object, ctx: object) => Setup }).setup({}, { expose() {} })
      return () => null
    }
  }))
  app.provide(ssrContextKey, {})
  app.provide(pineKey, pine)
  app.mount({})
  await vi.waitFor(() => expect(view.visibleKeys.value).toHaveLength(1))
  return { view, pine, app }
}

describe('密钥列表的明文显示边界', () => {
  it('清除搜索、退出松墨皮肤都不会再次显示之前的明文', async () => {
    const { view, pine, app } = await mount()
    vi.mocked(api.getAccessKeyPlain).mockResolvedValue({ plainKey: 'test-only' })
    await view.handleToggleReveal(row)
    expect(view.revealedKeys.value.a).toBe('test-only')
    view.keySearch.value = 'no-match'
    expect(view.visibleKeys.value).toHaveLength(0)
    view.keySearch.value = ''
    expect(view.revealedKeys.value).toEqual({})
    await view.handleToggleReveal(row)
    pine.value = false
    expect(view.revealedKeys.value).toEqual({})
    app.unmount()
  })

  it('筛选变化后丢弃迟到的明文响应', async () => {
    const { view, app } = await mount()
    vi.mocked(api.getAccessKeyPlain).mockResolvedValueOnce({ plainKey: 'late' })
    const pending = view.handleToggleReveal(row)
    view.keySearch.value = 'no-match'
    view.keySearch.value = ''
    await pending
    expect(view.revealedKeys.value).toEqual({})
    app.unmount()
  })
})
