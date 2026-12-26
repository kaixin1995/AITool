import type { GlobalThemeOverrides } from 'naive-ui'

// Naive UI computes hover, focus and disabled colors from concrete values.
export function pineTheme(dark: boolean): GlobalThemeOverrides {
  const accent = dark ? '#7ab8ff' : '#1764ce'
  const surface = dark ? '#122136' : '#ffffff'
  const raised = dark ? '#172a45' : '#ffffff'
  const soft = dark ? '#172942' : '#f1f8ff'
  const ink = dark ? '#eaf3ff' : '#153458'
  const line = dark ? '#263d5c' : '#d5e7fa'
  const outline = dark ? '#6e90b8' : '#81a8d4'
  return {
    common: {
      primaryColor: accent, primaryColorSuppl: accent,
      primaryColorHover: dark ? '#a4d5ff' : '#2879ea',
      primaryColorPressed: dark ? '#5aaaff' : '#124ea7',
      successColor: dark ? '#68dfbd' : '#12816b', infoColor: dark ? '#92c8ea' : '#2167ad',
      warningColor: dark ? '#f2bd70' : '#a56318', errorColor: dark ? '#ff9688' : '#b54235',
      bodyColor: dark ? '#0c1726' : '#f4faff', cardColor: surface, tableColor: surface,
      modalColor: raised, popoverColor: raised, inputColor: raised, inputColorDisabled: soft,
      tableHeaderColor: soft, actionColor: soft, hoverColor: dark ? '#1d3554' : '#e7f3ff',
      borderColor: line, dividerColor: line, textColorBase: ink, textColor1: ink,
      textColor2: dark ? '#c2d7ef' : '#385679', textColor3: dark ? '#96b1d0' : '#506d91',
      borderRadius: '8px', borderRadiusSmall: '5px', fontWeightStrong: '600'
    },
    Card: { borderRadius: '14px', titleFontSizeMedium: '16px' },
    Button: { heightMedium: '36px', heightSmall: '30px', borderRadiusSmall: '7px', fontWeight: '500' },
    Checkbox: { border: `1px solid ${outline}` },
    Radio: { boxShadow: `inset 0 0 0 1px ${outline}`, buttonBorderColor: line },
    Tabs: { tabFontWeightActive: '600' }
  }
}
