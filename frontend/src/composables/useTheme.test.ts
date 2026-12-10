import { describe, expect, it } from 'vitest'
import { mergeThemeOverrides, useTheme } from './useTheme'

describe('useTheme 暗色主题覆盖二级合并', () => {
  it('mergeThemeOverrides 保留浅色基座的圆角与间距并叠加暗色色板', () => {
    const merged = mergeThemeOverrides(
      {
        common: {
          borderRadius: '14px',
          borderRadiusSmall: '10px',
          bodyColor: '#F4F6F9',
          textColor1: '#0F172A'
        },
        Card: {
          borderRadius: '16px',
          paddingMedium: '22px',
          boxShadow: '0 4px 20px rgba(0, 0, 0, 0.06)'
        },
        Button: {
          borderRadiusMedium: '10px',
          heightMedium: '36px'
        }
      },
      {
        common: {
          bodyColor: '#0B0F19',
          textColor1: '#F8FAFC'
        },
        Card: {
          color: '#111827',
          boxShadow: '0 4px 25px rgba(0, 0, 0, 0.4)'
        },
        Checkbox: {
          border: '1px solid rgba(255, 255, 255, 0.28)'
        }
      }
    )

    expect(merged.common?.borderRadius).toBe('14px')
    expect(merged.common?.borderRadiusSmall).toBe('10px')
    expect(merged.common?.bodyColor).toBe('#0B0F19')
    expect(merged.common?.textColor1).toBe('#F8FAFC')

    expect(merged.Card?.borderRadius).toBe('16px')
    expect(merged.Card?.paddingMedium).toBe('22px')
    expect(merged.Card?.color).toBe('#111827')
    expect(merged.Card?.boxShadow).toBe('0 4px 25px rgba(0, 0, 0, 0.4)')

    expect(merged.Button?.borderRadiusMedium).toBe('10px')
    expect(merged.Button?.heightMedium).toBe('36px')
    expect(merged.Checkbox?.border).toBe('1px solid rgba(255, 255, 255, 0.28)')
  })

  it('classic 与 modern 暗色模式下不会丢失浅色皮肤的圆角和内边距', () => {
    const { isDark, setSkin, themeOverrides } = useTheme()
    const prevDark = isDark.value

    try {
      isDark.value = true

      setSkin('classic')
      expect(themeOverrides.value.common?.borderRadius).toBe('12px')
      expect(themeOverrides.value.common?.bodyColor).toBe('#101014')
      expect(themeOverrides.value.Card?.borderRadius).toBe('12px')
      expect(themeOverrides.value.Card?.paddingMedium).toBe('20px')
      expect(themeOverrides.value.Card?.color).toBe('#18181C')
      expect(themeOverrides.value.Button?.heightMedium).toBe('36px')
      expect(themeOverrides.value.Checkbox?.border).toBe('1px solid rgba(255, 255, 255, 0.28)')

      setSkin('modern')
      expect(themeOverrides.value.common?.borderRadius).toBe('14px')
      expect(themeOverrides.value.common?.bodyColor).toBe('#0B0F19')
      expect(themeOverrides.value.Card?.borderRadius).toBe('16px')
      expect(themeOverrides.value.Card?.paddingMedium).toBe('22px')
      expect(themeOverrides.value.Card?.color).toBe('#111827')
      expect(themeOverrides.value.Menu?.borderRadius).toBe('10px')
    } finally {
      isDark.value = prevDark
    }
  })
})
