import { computed, ref, watchEffect } from 'vue'
import type { GlobalThemeOverrides } from 'naive-ui'
import type { ITheme } from '@xterm/xterm'

// 界面主题。颜色只在这里定义一次：同一份色板既写成 CSS 变量给手写样式用，
// 也喂给 Naive UI 的主题覆盖和 xterm 的配色，三处不会走样。
// Naive UI 要对颜色做运算，所以这里只能写字面值，不能写 var(--x)。

export type ThemeMode = 'system' | 'light' | 'dark'

const STORE_KEY = 'webssh.theme'

function stored(): ThemeMode {
  try {
    const v = localStorage.getItem(STORE_KEY)
    if (v === 'light' || v === 'dark') return v
  } catch {
    /* 存储不可用时按跟随系统处理 */
  }
  return 'system'
}

const media = window.matchMedia('(prefers-color-scheme: dark)')
const systemDark = ref(media.matches)
media.addEventListener('change', (e) => (systemDark.value = e.matches))

export const themeMode = ref<ThemeMode>(stored())
export const isDark = computed(() => (themeMode.value === 'system' ? systemDark.value : themeMode.value === 'dark'))

export function setThemeMode(mode: ThemeMode) {
  themeMode.value = mode
  try {
    if (mode === 'system') localStorage.removeItem(STORE_KEY)
    else localStorage.setItem(STORE_KEY, mode)
  } catch {
    /* 存不下就只在本次打开期间生效 */
  }
}

interface Palette {
  win: string // 窗口底色，侧栏透出来的就是它
  winTint: string // 叠在窗口底色上的淡彩
  side: string // 侧栏（半透明）
  surface: string // 主内容区与终端
  panel: string // 对话框、卡片
  popover: string // 菜单、提示
  input: string
  hover: string
  active: string
  line: string
  lineStrong: string
  text: string
  muted: string
  faint: string
  accent: string
  accentHover: string
  accentPressed: string
  accentSoft: string
  ok: string
  warn: string
  danger: string
  dangerHover: string
  dangerPressed: string
  shadow: string
  scrim: string
}

const dark: Palette = {
  win: '#1b1b1f',
  winTint:
    'radial-gradient(900px 520px at 0% 0%, rgba(10, 132, 255, 0.13), transparent 62%), radial-gradient(760px 520px at 0% 100%, rgba(191, 90, 242, 0.09), transparent 62%)',
  side: 'rgba(38, 38, 43, 0.55)',
  surface: '#141416',
  panel: '#242428',
  popover: '#2c2c31',
  input: 'rgba(255, 255, 255, 0.06)',
  hover: 'rgba(255, 255, 255, 0.07)',
  active: 'rgba(255, 255, 255, 0.11)',
  line: 'rgba(255, 255, 255, 0.08)',
  lineStrong: 'rgba(255, 255, 255, 0.14)',
  text: '#ececf1',
  muted: '#9a9aa3',
  faint: '#6b6b74',
  accent: '#0a84ff',
  accentHover: '#3d9dff',
  accentPressed: '#0070e0',
  accentSoft: 'rgba(10, 132, 255, 0.2)',
  ok: '#32d274',
  warn: '#f2c14e',
  danger: '#ff6b62',
  dangerHover: '#ff8880',
  dangerPressed: '#e5554c',
  shadow: '0 0 0 1px rgba(255, 255, 255, 0.07), 0 10px 30px rgba(0, 0, 0, 0.4), 0 30px 80px rgba(0, 0, 0, 0.45)',
  scrim: 'rgba(0, 0, 0, 0.5)',
}

const light: Palette = {
  win: '#e8e8ed',
  winTint:
    'radial-gradient(900px 520px at 0% 0%, rgba(0, 122, 255, 0.1), transparent 62%), radial-gradient(760px 520px at 0% 100%, rgba(175, 82, 222, 0.07), transparent 62%)',
  side: 'rgba(246, 246, 249, 0.6)',
  surface: '#ffffff',
  panel: '#ffffff',
  popover: '#ffffff',
  input: 'rgba(0, 0, 0, 0.04)',
  hover: 'rgba(0, 0, 0, 0.05)',
  active: 'rgba(0, 0, 0, 0.09)',
  line: 'rgba(0, 0, 0, 0.09)',
  lineStrong: 'rgba(0, 0, 0, 0.16)',
  text: '#1d1d1f',
  muted: '#6a6a70',
  faint: '#9c9ca3',
  accent: '#007aff',
  accentHover: '#2b90ff',
  accentPressed: '#0064d2',
  accentSoft: 'rgba(0, 122, 255, 0.13)',
  ok: '#1b8f45',
  warn: '#a86a00',
  danger: '#d6332b',
  dangerHover: '#e2534c',
  dangerPressed: '#b82720',
  shadow: '0 0 0 1px rgba(0, 0, 0, 0.06), 0 8px 24px rgba(0, 0, 0, 0.12), 0 28px 70px rgba(0, 0, 0, 0.18)',
  scrim: 'rgba(30, 30, 40, 0.28)',
}

const palette = computed(() => (isDark.value ? dark : light))

const SANS = "-apple-system, BlinkMacSystemFont, 'Segoe UI', 'PingFang SC', 'Microsoft YaHei', sans-serif"
export const MONO = "ui-monospace, 'SF Mono', Menlo, Consolas, 'Liberation Mono', monospace"

function kebab(s: string) {
  return s.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase())
}

// 把色板写到根元素上。入口处调用一次，之后主题变化时自动重写。
export function installTheme() {
  watchEffect(() => {
    const root = document.documentElement
    for (const [k, v] of Object.entries(palette.value)) root.style.setProperty('--' + kebab(k), v)
    root.style.setProperty('--sans', SANS)
    root.style.setProperty('--mono', MONO)
    root.style.colorScheme = isDark.value ? 'dark' : 'light'
    root.dataset.theme = isDark.value ? 'dark' : 'light'
  })
}

export const naiveOverrides = computed<GlobalThemeOverrides>(() => {
  const p = palette.value
  return {
    common: {
      fontFamily: SANS,
      fontFamilyMono: MONO,
      fontSize: '14px',
      fontSizeMedium: '14px',
      fontSizeSmall: '13px',
      borderRadius: '8px',
      borderRadiusSmall: '6px',
      primaryColor: p.accent,
      primaryColorHover: p.accentHover,
      primaryColorPressed: p.accentPressed,
      primaryColorSuppl: p.accent,
      infoColor: p.accent,
      infoColorHover: p.accentHover,
      infoColorPressed: p.accentPressed,
      infoColorSuppl: p.accent,
      successColor: p.ok,
      successColorHover: p.ok,
      successColorPressed: p.ok,
      successColorSuppl: p.ok,
      warningColor: p.warn,
      warningColorHover: p.warn,
      warningColorPressed: p.warn,
      warningColorSuppl: p.warn,
      errorColor: p.danger,
      errorColorHover: p.dangerHover,
      errorColorPressed: p.dangerPressed,
      errorColorSuppl: p.danger,
      bodyColor: p.surface,
      cardColor: p.panel,
      modalColor: p.panel,
      popoverColor: p.popover,
      inputColor: p.input,
      inputColorDisabled: p.hover,
      actionColor: p.hover,
      hoverColor: p.hover,
      pressedColor: p.active,
      borderColor: p.lineStrong,
      dividerColor: p.line,
      textColorBase: p.text,
      textColor1: p.text,
      textColor2: p.text,
      textColor3: p.muted,
      textColorDisabled: p.faint,
      placeholderColor: p.faint,
      placeholderColorDisabled: p.faint,
      iconColor: p.muted,
      closeIconColor: p.muted,
      clearColor: p.faint,
      scrollbarColor: p.lineStrong,
      scrollbarColorHover: p.faint,
    },
    Button: {
      fontWeight: '500',
      textColorPrimary: '#fff',
      textColorHoverPrimary: '#fff',
      textColorPressedPrimary: '#fff',
      textColorFocusPrimary: '#fff',
      textColorDisabledPrimary: '#fff',
      textColorError: '#fff',
      textColorHoverError: '#fff',
      textColorPressedError: '#fff',
      textColorFocusError: '#fff',
      textColorDisabledError: '#fff',
    },
    Dialog: {
      borderRadius: '14px',
      padding: '22px 22px 18px',
      titleFontSize: '15px',
      titleFontWeight: '600',
      fontSize: '13px',
      color: p.popover,
      textColor: p.muted,
    },
    Dropdown: {
      borderRadius: '10px',
      padding: '5px',
      optionHeightMedium: '30px',
      fontSizeMedium: '13px',
    },
    Tooltip: {
      borderRadius: '6px',
      padding: '4px 9px',
      color: isDark.value ? '#3a3a40' : '#2c2c30',
      textColor: '#f4f4f6',
    },
    Message: {
      borderRadius: '10px',
      padding: '10px 14px',
      fontSize: '13px',
    },
    Switch: {
      railColorActive: p.ok,
    },
  }
})

export const terminalTheme = computed<ITheme>(() => {
  const p = palette.value
  const base = { background: p.surface, cursor: p.accent, cursorAccent: p.surface }
  if (isDark.value) {
    return {
      ...base,
      foreground: '#e2e2e7',
      selectionBackground: 'rgba(10, 132, 255, 0.38)',
      black: '#2b2b30',
      red: '#ff6b62',
      green: '#32d274',
      yellow: '#f2c14e',
      blue: '#4aa3ff',
      magenta: '#c58bff',
      cyan: '#56c8d8',
      white: '#c9c9d1',
      brightBlack: '#6b6b74',
      brightRed: '#ff8f88',
      brightGreen: '#6be39a',
      brightYellow: '#ffd876',
      brightBlue: '#7dbcff',
      brightMagenta: '#d9aeff',
      brightCyan: '#86dde9',
      brightWhite: '#f5f5f7',
    }
  }
  return {
    ...base,
    foreground: '#1d1d1f',
    selectionBackground: 'rgba(0, 122, 255, 0.24)',
    black: '#1d1d1f',
    red: '#c4281f',
    green: '#17803d',
    yellow: '#946200',
    blue: '#0a5fd0',
    magenta: '#8443d6',
    cyan: '#12788a',
    white: '#6a6a70',
    brightBlack: '#56565c',
    brightRed: '#e0453c',
    brightGreen: '#1f9d4d',
    brightYellow: '#b27a00',
    brightBlue: '#2b7fee',
    brightMagenta: '#a060f0',
    brightCyan: '#1a93a8',
    brightWhite: '#8a8a91',
  }
})
