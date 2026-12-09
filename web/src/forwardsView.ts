// 会话管理窗口里"端口转发"视图的纯逻辑：把 Agent 给的转发情况排好序、算好要显示的文字。
// 不取数、不碰界面，方便测试。

import type { ForwardInfo } from './api'

export function fmtBytes(v: number) {
  if (v < 1024) return `${Math.round(v)} B`
  if (v < 1024 * 1024) return `${(v / 1024).toFixed(v < 10240 ? 1 : 0)} KB`
  if (v < 1024 ** 3) return `${(v / 1024 / 1024).toFixed(1)} MB`
  return `${(v / 1024 ** 3).toFixed(2)} GB`
}

// Agent 之间的路径写成给人看的文字。
export function viaText(via: string) {
  if (via === 'p2p') return 'P2P'
  if (via === 'peer-relay') return '节点中继'
  if (via.startsWith('derp:')) return `DERP(${via.slice(5)})`
  return via
}

export interface ForwardRow {
  id: string
  name: string
  state: ForwardInfo['state']
  kindText: string
  // 监听中是实际的监听地址，否则只有端口（":5432"）。
  listenText: string
  targetText: string
  exitText: string
  stateText: string
  // 没能启动的原因，或监听中最近一次连接失败的原因；没有时为空。
  note: string
  lan: boolean
  conns: number
  total: number
  trafficText: string
  since?: string
  // 到出口节点的路径；不知道时为空。
  viaText: string
  canCopy: boolean
  canOpen: boolean
}

export interface RowOptions {
  // 浏览器和 Agent 是不是在同一台机器上：不在的话，只绑了 127.0.0.1 的转发这个浏览器连不到。
  onAgentMachine: boolean
}

const order: Record<ForwardInfo['state'], number> = { listening: 0, error: 1, stopped: 2 }
const stateTexts: Record<ForwardInfo['state'], string> = { listening: '监听中', error: '没能启动', stopped: '未运行' }

function pathText(via?: string) {
  if (!via) return ''
  if (via === 'local') return '本机直连'
  if (via === 'relay') return 'Relay'
  return viaText(via)
}

// 监听中的排在前面，其后是没能启动的，最后是没在运行的；同一状态内按名称。
export function forwardRows(list: ForwardInfo[], opts: RowOptions): ForwardRow[] {
  return [...list]
    .sort((a, b) => order[a.state] - order[b.state] || a.name.localeCompare(b.name) || a.id.localeCompare(b.id))
    .map((f) => {
      const on = f.state === 'listening'
      return {
        id: f.id,
        name: f.name,
        state: f.state,
        kindText: f.kind.toUpperCase(),
        listenText: on && f.listen ? f.listen : `:${f.port}`,
        targetText: f.kind === 'socks5' ? 'SOCKS5' : (f.target ?? ''),
        exitText: f.exitName || f.exitNode,
        stateText: stateTexts[f.state],
        note: f.state === 'error' ? (f.error ?? '没能启动') : on && f.lastError ? `最近一次失败：${f.lastError}` : '',
        lan: f.lan,
        conns: f.conns,
        total: f.total,
        trafficText: `↑ ${fmtBytes(f.bytesUp)} ↓ ${fmtBytes(f.bytesDown)}`,
        since: f.since,
        viaText: pathText(f.via),
        canCopy: on,
        canOpen: on && !!f.web && (opts.onAgentMachine || f.lan),
      }
    })
}

// 停止一条转发之前要不要先问：没有连接时不用问（返回 null），否则返回确认框里的文字。
export function stopConfirm(f: ForwardInfo): string | null {
  if (f.conns <= 0) return null
  let text = `现在有 ${f.conns} 个连接经过它，停止后都会断开。`
  if (f.auto) text += '它设了自动启动，手动停止后在保险库下次解锁之前不会自己再启动。'
  return text
}
