// 另一台 Agent 打开的本机终端：它是这台 Agent 的会话，但不是这里的人打开的，所以浏览器
// 不自动为它开标签（不然光是开着界面就算"这边有人在用"，对方关掉标签时终端也结束不了）。
// 用户从会话列表里点开之后，这个浏览器标签页记住它，刷新页面后还开着。

export interface OpenedStore {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
}

const KEY = 'webssh.hostedOpened'

// autoOpens 判断加载会话列表时要不要为这个会话开标签。opened 是这个标签页主动打开过的。
export function autoOpens(s: { id: string; opener?: string }, opened: Set<string>): boolean {
  return !s.opener || opened.has(s.id)
}

// readOpened 读出这个标签页主动打开过的会话。传 sessionStorage：它按浏览器标签页隔开。
export function readOpened(store: OpenedStore): Set<string> {
  try {
    const v: unknown = JSON.parse(store.getItem(KEY) ?? '[]')
    return new Set(Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [])
  } catch {
    return new Set()
  }
}

// rememberOpened 记下主动打开了会话 id，返回记下之后的全部。live 是现在还存在的会话，
// 不在里面的顺手清掉。
export function rememberOpened(store: OpenedStore, id: string, live: string[]): Set<string> {
  const keep = new Set(live)
  const out = new Set([...readOpened(store)].filter((x) => keep.has(x)))
  out.add(id)
  try {
    store.setItem(KEY, JSON.stringify([...out]))
  } catch {
    /* 存不下就只在这次页面加载期间有效 */
  }
  return out
}
