import { afterEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'

vi.mock('naive-ui', () => ({ darkTheme: { name: 'dark' } }))

async function start(saved?: string) {
  const storage = new Map<string, string>()
  if (saved) storage.set('aitool.skin', saved)
  const attributes = new Map<string, string>()
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => storage.get(key) ?? null,
    setItem: (key: string, value: string) => storage.set(key, value)
  })
  vi.stubGlobal('window', { matchMedia: () => ({ matches: false }) })
  vi.stubGlobal('document', { documentElement: {
    setAttribute: (name: string, value: string) => attributes.set(name, value),
    classList: { toggle: vi.fn() }
  } })
  const { useTheme } = await import('./useTheme')
  return { theme: useTheme(), storage, attributes }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.resetModules()
})

describe('晴空蓝与原有皮肤共存', () => {
  it.each(['modern', 'cpa', 'pine'])('恢复已保存的 %s', async saved => {
    const { attributes, theme } = await start(saved)
    expect(attributes.get('data-skin')).toBe(saved)
    expect(theme.skin.value).toBe(saved)
  })

  it('历史已保存的 classic 自动回退到 modern', async () => {
    const { attributes, theme } = await start('classic')
    expect(attributes.get('data-skin')).toBe('modern')
    expect(theme.skin.value).toBe('modern')
  })

  it('保持现代默认值，切换时同步组件配色、DOM 和本地偏好', async () => {
    const { theme, storage, attributes } = await start()
    expect(theme.skin.value).toBe('modern')
    const modern = theme.themeOverrides.value
    theme.setSkin('pine')
    await nextTick()
    expect(storage.get('aitool.skin')).toBe('pine')
    expect(attributes.get('data-skin')).toBe('pine')
    const light = theme.themeOverrides.value.common
    theme.toggleTheme()
    await nextTick()
    expect(attributes.get('data-theme')).toBe('dark')
    expect(storage.get('aitool.theme')).toBe('dark')
    expect(theme.themeOverrides.value.common?.cardColor).not.toBe(light?.cardColor)
    theme.toggleTheme()
    theme.toggleSkin()
    await nextTick()
    expect(theme.skin.value).toBe('modern')
    expect(theme.themeOverrides.value).toEqual(modern)
  })
})
