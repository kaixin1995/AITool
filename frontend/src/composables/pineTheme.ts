import type { GlobalThemeOverrides } from 'naive-ui'

// Naive UI computes hover, focus and disabled colors from concrete values.
export function pineTheme(dark: boolean): GlobalThemeOverrides {
  const accent = dark ? '#86dfbc' : '#11654f'
  const surface = dark ? '#192724' : '#ffffff'
  const raised = dark ? '#20332e' : '#ffffff'
  const soft = dark ? '#233530' : '#f2f6f2'
  const ink = dark ? '#edf6ef' : '#192e28'
  const line = dark ? '#374c44' : '#dae3dc'
  const outline = dark ? '#80998e' : '#84998e'
  return {
    common: {
      primaryColor: accent, primaryColorSuppl: accent,
      primaryColorHover: dark ? '#a7eed1' : '#197b60',
      primaryColorPressed: dark ? '#61c8a1' : '#0b4c3c',
      successColor: dark ? '#95d994' : '#407943', infoColor: dark ? '#92c8ea' : '#356986',
      warningColor: dark ? '#f2bd70' : '#a56318', errorColor: dark ? '#ff9688' : '#b54235',
      bodyColor: dark ? '#101b19' : '#f5f6f1', cardColor: surface, tableColor: surface,
      modalColor: raised, popoverColor: raised, inputColor: raised, inputColorDisabled: soft,
      tableHeaderColor: soft, actionColor: soft, hoverColor: dark ? '#2b413a' : '#e8f2eb',
      borderColor: line, dividerColor: line, textColorBase: ink, textColor1: ink,
      textColor2: dark ? '#c6d7cf' : '#40564f', textColor3: dark ? '#9eb6ac' : '#60746b',
      borderRadius: '8px', borderRadiusSmall: '5px', fontWeightStrong: '600'
    },
    Card: { borderRadius: '14px', titleFontSizeMedium: '16px' },
    Button: { heightMedium: '36px', heightSmall: '30px', borderRadiusSmall: '7px', fontWeight: '500' },
    Checkbox: { border: `1px solid ${outline}` },
    Radio: { boxShadow: `inset 0 0 0 1px ${outline}`, buttonBorderColor: line },
    Tabs: { tabFontWeightActive: '600' }
  }
}
