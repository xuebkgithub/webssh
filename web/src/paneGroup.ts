// 终端标签里并排的面板：哪些会话在同一个标签里、谁排在谁后面。
//
// 每个会话是工作台里的一个"标签"对象。并排时第一个面板是"主"，出现在标签栏上；其余
// 面板的 mateOf 是主的 uid，不单独出现在标签栏。面板的左右顺序就是它们在数组里的先后。
// 这里只管这层关系，不碰界面和网络，所以能单独测试。

export interface PaneTab {
  uid?: number
  id: string
  mateOf?: number
}

// 一个标签里最多并排几个终端。
export const MAX_PANES = 4

// key 返回标签的 uid，没有时现分配一个（工作台里的 tabKey）。
type Key<T> = (t: T) => number

// matesOf 是依附于 host 的面板，按数组顺序。host 还没有 uid 时不可能有人依附它。
function matesOf<T extends PaneTab>(tabs: T[], host: T): T[] {
  return host.uid === undefined ? [] : tabs.filter((t) => t.mateOf === host.uid)
}

// membersOf 是一个标签里的全部面板：主在前，依附者按数组顺序。
export function membersOf<T extends PaneTab>(tabs: T[], host: T): T[] {
  return [host, ...matesOf(tabs, host)]
}

// hostOf 是一个面板所在标签的主；它自己就是主（或单独一个）时返回它自己。
export function hostOf<T extends PaneTab>(tabs: T[], tab: T): T {
  return (tab.mateOf !== undefined && tabs.find((t) => t.uid === tab.mateOf)) || tab
}

export function canAdd<T extends PaneTab>(tabs: T[], host: T, max = MAX_PANES): boolean {
  return membersOf(tabs, host).length < max
}

// adopt 把一个单独的标签移到 host 里，排在最后。只有两边都"干净"时才做：host 是主，
// tab 既不依附别人、也没有人依附它，并且 host 还没满。
export function adopt<T extends PaneTab>(tabs: T[], host: T, tab: T, key: Key<T>, max = MAX_PANES): boolean {
  if (tab === host || host.mateOf !== undefined || tab.mateOf !== undefined) return false
  if (matesOf(tabs, tab).length || !canAdd(tabs, host, max)) return false
  const from = tabs.indexOf(tab)
  if (from < 0 || !tabs.includes(host)) return false
  tabs.splice(from, 1)
  const members = membersOf(tabs, host)
  tab.mateOf = key(host)
  tabs.splice(tabs.indexOf(members[members.length - 1]) + 1, 0, tab)
  return true
}

// detach 从数组里拿掉一个面板。拿掉的是主并且还有依附者时，第一个依附者接替为主，
// 其余改为依附于它；返回接替者，没有时返回 undefined。
export function detach<T extends PaneTab>(tabs: T[], tab: T, key: Key<T>): T | undefined {
  const at = tabs.indexOf(tab)
  if (at < 0) return undefined
  tabs.splice(at, 1)
  if (tab.mateOf !== undefined) return undefined
  const [heir, ...rest] = matesOf(tabs, tab)
  if (!heir) return undefined
  heir.mateOf = undefined
  for (const t of rest) t.mateOf = key(heir)
  return heir
}

// swapIn 在数组原位置用 fresh 替换 old（重新连接后换了会话）。fresh 接过 old 的依附关系；
// old 是主时，依附者改为依附于 fresh。old 已不在数组里时什么也不做。
export function swapIn<T extends PaneTab>(tabs: T[], old: T, fresh: T, key: Key<T>): boolean {
  const at = tabs.indexOf(old)
  if (at < 0) return false
  fresh.mateOf = old.mateOf
  for (const t of matesOf(tabs, old)) t.mateOf = key(fresh)
  tabs.splice(at, 1, fresh)
  return true
}

// ---- 记在浏览器里 ----
// 形状是 { 主的会话 ID: [依附者的会话 ID…] }，顺序就是左右顺序。

export type StoredPanes = Record<string, string[]>

// toStored 取出当前的并排关系。只记 isTerm 认可的标签（文件双栏另有自己的记录）。
export function toStored<T extends PaneTab>(tabs: T[], isTerm: (t: T) => boolean): StoredPanes {
  const out: StoredPanes = {}
  for (const host of tabs) {
    if (host.mateOf !== undefined || !isTerm(host)) continue
    const mates = matesOf(tabs, host).filter(isTerm)
    if (mates.length) out[host.id] = mates.map((t) => t.id)
  }
  return out
}

// applyStored 按记录把单独的标签并排起来。会话已不存在的跳过；超过上限的不并进来。
// 可以重复执行：会话陆续回来时，后到的排回记录里的位置。
// 主不存在时：它可能只是还没回来（Agent 刚重启），所以默认整条先不生效；settled 为真表示
// 不会再有会话回来了，这时记录里第一个还在的接替它，其余仍并排。
export function applyStored<T extends PaneTab>(tabs: T[], stored: StoredPanes, isTerm: (t: T) => boolean, key: Key<T>, max = MAX_PANES, settled = false): void {
  const single = (id: string) => tabs.find((t) => t.id === id && t.mateOf === undefined && isTerm(t))
  for (const [hostId, value] of Object.entries(stored ?? {})) {
    let mateIds = Array.isArray(value) ? value.filter((v) => typeof v === 'string') : []
    let host = single(hostId)
    if (!host && settled && !tabs.some((t) => t.id === hostId)) {
      const heir = mateIds.find((id) => single(id))
      if (heir) {
        host = single(heir)
        mateIds = mateIds.filter((id) => id !== heir)
      }
    }
    if (!host || !mateIds.length) continue
    for (const id of mateIds) {
      const tab = tabs.find((t) => t.id === id)
      if (tab && isTerm(tab)) adopt(tabs, host, tab, key, max)
    }
    // 按记录里的顺序重排：不在记录里的（之后新并进来的）留在后面。
    const mates = matesOf(tabs, host)
    const rank = (t: T) => {
      const i = mateIds.indexOf(t.id)
      return i < 0 ? mateIds.length : i
    }
    const sorted = [...mates].sort((a, b) => rank(a) - rank(b))
    if (sorted.some((t, i) => t !== mates[i])) {
      for (const t of mates) tabs.splice(tabs.indexOf(t), 1)
      tabs.splice(tabs.indexOf(host) + 1, 0, ...sorted)
    }
  }
}

// keepUnseen 把上次的记录 prev 和现在的并排关系 cur 合起来：还没见到的会话（不在 live 里）
// 在记录里的位置先留着。Agent 刚重启、会话还在陆续回来的那几秒里用；之后直接用 cur。
export function keepUnseen(prev: StoredPanes, cur: StoredPanes, live: Set<string>): StoredPanes {
  const out: StoredPanes = { ...cur }
  for (const [hostId, value] of Object.entries(prev ?? {})) {
    const mates = Array.isArray(value) ? value.filter((v) => typeof v === 'string') : []
    if (!live.has(hostId)) {
      // 主还没回来：整条留着，等它回来再并。
      if (mates.length && !(hostId in out)) out[hostId] = mates
      continue
    }
    const now = cur[hostId] ?? []
    const merged = [...mates.filter((id) => !live.has(id) || now.includes(id)), ...now.filter((id) => !mates.includes(id))]
    if (merged.length) out[hostId] = merged
    else delete out[hostId]
  }
  return out
}
