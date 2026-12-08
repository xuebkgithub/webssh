// 终端面板的角色：控制端还是旁观端。
//
// 一个终端会话同一时刻至多有一个控制端，只有它的键盘输入和窗口尺寸生效；其余附着的是旁观端，
// 只收输出，按控制端的终端尺寸显示。规则由 Agent 执行（internal/session），这里只是把数据流里
// 的帧折算成面板要知道的状态。帧格式见 docs/接口与协议.md 第 4 节。

export interface ControlState {
  // 这个面板是控制端。
  control: boolean
  // 会话有控制端（可能是别处）。
  held: boolean
  // 终端当前的尺寸，旁观端按它显示。0 表示还不知道。
  cols: number
  rows: number
}

// 附着完成之前当作控制端：这时什么都还没显示，不该闪一下旁观提示。
export const initialControl: ControlState = { control: true, held: true, cols: 0, rows: 0 }

const dim = (v: unknown) => (typeof v === 'number' && Number.isInteger(v) && v >= 1 && v <= 1000 ? v : 0)

// reduceControl 把一帧作用到状态上。taken 为真表示这个面板的控制权刚被另一处接管
// （本来是控制端，现在不是了，并且会话仍有控制端）。
export function reduceControl(state: ControlState, frame: Record<string, unknown>): { state: ControlState; taken: boolean } {
  switch (frame.t) {
    case 'status': {
      // 没有 control 字段的是旧版 Agent：那时每一端都能输入。
      const control = frame.control !== false
      const held = control || frame.controlled !== false
      return { state: { control, held, cols: dim(frame.cols) || state.cols, rows: dim(frame.rows) || state.rows }, taken: false }
    }
    case 'control': {
      const control = frame.you === true
      const held = control || frame.held === true
      return { state: { ...state, control, held }, taken: state.control && !control && held }
    }
    case 'size': {
      const cols = dim(frame.cols)
      const rows = dim(frame.rows)
      if (!cols || !rows) return { state, taken: false }
      return { state: { ...state, cols, rows }, taken: false }
    }
  }
  return { state, taken: false }
}

// ---- 标签页标识 ----
// 附着时带给 Agent：同一个浏览器标签页断线后重新连上来、或者刷新页面后，沿用原来的角色，
// 不会因为旧连接还没被 Agent 发现已断而变成自己的旁观端。它不是凭据。

const CLIENT_KEY = 'webssh.clientId'
type Store = Pick<Storage, 'getItem' | 'setItem'>

function randomId(): string {
  const b = new Uint8Array(16)
  crypto.getRandomValues(b)
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
}

// 存储用不了时（隐私模式等）落到这里：这次页面加载期间不变。
let fallback = ''

// clientId 从存储里取这个标签页的标识，没有就生成一个存下。传 sessionStorage：
// 它按浏览器标签页隔开，刷新页面后还在。
export function clientId(store: Store): string {
  try {
    const have = store.getItem(CLIENT_KEY)
    if (have && /^[0-9a-f]{32}$/.test(have)) return have
    const id = randomId()
    store.setItem(CLIENT_KEY, id)
    return id
  } catch {
    return (fallback ||= randomId())
  }
}
