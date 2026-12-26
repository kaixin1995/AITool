import { pineTheme } from './pineTheme'
import { computed, ref, watch } from 'vue'
import { darkTheme, type GlobalThemeOverrides } from 'naive-ui'

export type SkinMode = 'modern' | 'cpa' | 'pine'

const THEME_KEY = 'aitool.theme'
const SKIN_KEY = 'aitool.skin'

const isDark = ref<boolean>(loadInitialTheme())
const skin = ref<SkinMode>(loadInitialSkin())

function loadInitialTheme(): boolean {
  const stored = localStorage.getItem(THEME_KEY)
  if (stored === 'dark') return true
  if (stored === 'light') return false
  return window.matchMedia?.('(prefers-color-scheme: dark)').matches ?? false
}

function loadInitialSkin(): SkinMode {
  const stored = localStorage.getItem(SKIN_KEY)
  if (stored === 'modern' || stored === 'cpa' || stored === 'pine') {
    return stored
  }
  return 'modern'
}

// 1. 现代化 AI 科技质感皮肤覆盖 (Modern)
const modernThemeOverrides: GlobalThemeOverrides = {
  common: {
    primaryColor: '#6366F1', // Indigo
    primaryColorHover: '#4F46E5',
    primaryColorPressed: '#4338CA',
    primaryColorSuppl: '#6366F1',
    infoColor: '#0EA5E9',
    infoColorHover: '#0284C7',
    successColor: '#10B981',
    successColorHover: '#059669',
    warningColor: '#F59E0B',
    warningColorHover: '#D97706',
    errorColor: '#EF4444',
    errorColorHover: '#DC2626',
    borderRadius: '14px',
    borderRadiusSmall: '10px',
    bodyColor: '#F4F6F9',
    cardColor: '#FFFFFF',
    modalColor: '#FFFFFF',
    popoverColor: '#FFFFFF',
    textColorBase: '#0F172A',
    textColor1: '#0F172A',
    textColor2: '#475569',
    textColor3: '#94A3B8',
    borderColor: '#E2E8F0',
    dividerColor: '#F1F5F9'
  },
  Card: {
    boxShadow: '0 4px 20px -2px rgba(15, 23, 42, 0.06), 0 2px 6px -1px rgba(15, 23, 42, 0.03)',
    borderRadius: '16px',
    paddingMedium: '22px'
  },
  Menu: {
    itemColorActive: 'rgba(99, 102, 241, 0.1)',
    itemColorActiveHover: 'rgba(99, 102, 241, 0.15)',
    itemColorActiveCollapsed: 'rgba(99, 102, 241, 0.1)',
    itemTextColorActive: '#6366F1',
    itemTextColorActiveHover: '#4F46E5',
    itemTextColorHorizontalActive: '#6366F1',
    itemIconColorActive: '#6366F1',
    itemIconColorActiveHover: '#4F46E5',
    borderRadius: '10px'
  },
  Button: {
    borderRadiusMedium: '10px',
    borderRadiusSmall: '8px',
    heightMedium: '36px',
    heightSmall: '30px',
    heightTiny: '24px',
    fontSizeMedium: '13.5px'
  }
}

// CPA Manager Plus 风格：蓝白工作区与深蓝灰暗色表面。
const cpaThemeOverrides: GlobalThemeOverrides = {
  common: {
    primaryColor: '#3b82f6', primaryColorHover: '#60a5fa', primaryColorPressed: '#2563eb', primaryColorSuppl: '#3b82f6',
    infoColor: '#3b82f6', successColor: '#10b981', warningColor: '#e6a23c', errorColor: '#ef4444',
    borderRadius: '12px', borderRadiusSmall: '8px',
    bodyColor: '#eff5fc', cardColor: '#ffffff', modalColor: '#ffffff', popoverColor: '#ffffff',
    inputColor: '#ffffff', textColorBase: '#2c3e50', textColor1: '#2c3e50', textColor2: '#5f6c7b', textColor3: '#8b95a6',
    borderColor: '#dbe5f0', dividerColor: '#e8eef5'
  },
  Card: { borderRadius: '12px', boxShadow: '0 4px 20px rgba(47, 92, 145, 0.05)' },
  Button: { borderRadiusMedium: '10px', borderRadiusSmall: '8px' }
}

const cpaDarkOverrides: GlobalThemeOverrides = {
  common: {
    ...cpaThemeOverrides.common,
    primaryColor: '#60a5fa', primaryColorHover: '#93c5fd', primaryColorPressed: '#3b82f6', primaryColorSuppl: '#60a5fa',
    infoColor: '#60a5fa', successColor: '#34d399', warningColor: '#fbbf24', errorColor: '#f87171',
    bodyColor: '#0b1324', cardColor: '#181c28', modalColor: '#222a3a', popoverColor: '#222a3a',
    tableColor: '#181c28', tableHeaderColor: '#202a3b', inputColor: '#202a3b', inputColorDisabled: '#1b2230',
    actionColor: '#202a3b', hoverColor: '#29364a', borderColor: '#374459', dividerColor: '#2b374a',
    textColorBase: '#e9f0fa', textColor1: '#e9f0fa', textColor2: '#b0bed0', textColor3: '#8493a8'
  },
  Card: { ...cpaThemeOverrides.Card, color: '#181c28', colorModal: '#222a3a', colorPopover: '#222a3a' },
  Button: cpaThemeOverrides.Button,
  Checkbox: { border: '1px solid #77869a', borderDisabled: '1px solid #465267' },
  Radio: { boxShadow: 'inset 0 0 0 1px #77869a', boxShadowDisabled: 'inset 0 0 0 1px #465267', buttonBorderColor: '#77869a' }
}

// 现代质感暗色
const modernDarkOverrides: GlobalThemeOverrides = {
  common: {
    primaryColor: '#818CF8',
    primaryColorHover: '#9FA8FF',
    primaryColorPressed: '#6366F1',
    primaryColorSuppl: '#818CF8',
    bodyColor: '#0B0F19',
    cardColor: '#111827',
    modalColor: '#1E293B',
    popoverColor: '#1E293B',
    tableColor: '#111827',
    tableHeaderColor: '#1F2937',
    inputColor: '#1F2937',
    inputColorDisabled: '#111827',
    actionColor: '#1F2937',
    hoverColor: '#374151',
    borderColor: '#1F2937',
    dividerColor: '#1F2937',
    textColorBase: '#F8FAFC',
    textColor1: '#F8FAFC',
    textColor2: '#94A3B8',
    textColor3: '#64748B'
  },
  Card: {
    color: '#111827',
    colorModal: '#1E293B',
    colorPopover: '#1E293B',
    boxShadow: '0 4px 25px rgba(0, 0, 0, 0.4)'
  },
  // Checkbox/Radio 的边框直接取 common.borderColor（与弹窗/表格背景同色系），
  // 未选中态是透明底+纯边框，不单独提亮边框会整体隐形。
  Checkbox: {
    border: '1px solid rgba(255, 255, 255, 0.28)',
    borderDisabled: '1px solid rgba(255, 255, 255, 0.15)'
  },
  Radio: {
    boxShadow: 'inset 0 0 0 1px rgba(255, 255, 255, 0.28)',
    boxShadowDisabled: 'inset 0 0 0 1px rgba(255, 255, 255, 0.15)',
    buttonBorderColor: 'rgba(255, 255, 255, 0.28)'
  }
}

function applyAttributes(dark: boolean, sk: SkinMode): void {
  document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light')
  document.documentElement.setAttribute('data-skin', sk)
  // 同步 Tailwind dark: 变体（darkMode: selector 策略依赖 <html> 上的 .dark 类）。
  document.documentElement.classList.toggle('dark', dark)
}

// 初始化
applyAttributes(isDark.value, skin.value)

watch([isDark, skin], ([dark, sk]) => {
  localStorage.setItem(THEME_KEY, dark ? 'dark' : 'light')
  localStorage.setItem(SKIN_KEY, sk)
  applyAttributes(dark, sk)
})

export function useTheme() {
  const naiveTheme = computed(() => (isDark.value ? darkTheme : null))
  const effectiveOverrides = computed(() => {
    switch (skin.value) {
      case 'pine':
        return pineTheme(isDark.value)
      case 'cpa':
        return isDark.value ? cpaDarkOverrides : cpaThemeOverrides
      case 'modern':
      default:
        return isDark.value ? { ...modernThemeOverrides, ...modernDarkOverrides } : modernThemeOverrides
    }
  })

  function toggleTheme(): void {
    isDark.value = !isDark.value
  }

  function setSkin(newSkin: SkinMode): void {
    skin.value = newSkin
  }

  function toggleSkin(): void {
    const skins: SkinMode[] = ['modern', 'cpa', 'pine']
    const nextIdx = (skins.indexOf(skin.value) + 1) % skins.length
    skin.value = skins[nextIdx]
  }

  return {
    isDark,
    skin,
    naiveTheme,
    themeOverrides: effectiveOverrides,
    toggleTheme,
    setSkin,
    toggleSkin
  }
}
