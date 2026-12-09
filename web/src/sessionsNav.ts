// 会话管理窗口左侧的导航：本机，加上本账号其他在线的 Agent。

// 选中"本机"时的标识。节点 ID 是一串十六进制，不会和它相同。
export const LOCAL_TARGET = 'local'

export interface NavAgent {
  node: string
  name: string
}
export interface NavItem {
  id: string
  label: string
}

export function navItems(remotes: NavAgent[]): NavItem[] {
  return [{ id: LOCAL_TARGET, label: '本机' }, ...remotes.map((r) => ({ id: r.node, label: r.name || r.node }))]
}

// 选中的 Agent 已经不在名单里（离线了）时回到本机。
export function resolveTarget(target: string, remotes: NavAgent[]): string {
  return target === LOCAL_TARGET || remotes.some((r) => r.node === target) ? target : LOCAL_TARGET
}
