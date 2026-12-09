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
  // 列的是另一台 Agent 上的转发：监听地址是那台机器上的，从这里一般连不到，所以不给复制和打开。
  remote?: boolean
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
        canCopy: on && !opts.remote,
        canOpen: on && !opts.remote && !!f.web && (opts.onAgentMachine || f.lan),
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

// 停止另一台 Agent 上的一条转发之前总是先问：那边的连接是别人在用的。
export function remoteStopConfirm(f: ForwardInfo, nodeName: string): string {
  let text = `这会停止"${nodeName}"上的这条转发。`
  if (f.conns > 0) text += `现在有 ${f.conns} 个连接经过它，停止后都会断开。`
  if (f.auto) text += '它在那台机器上设了自动启动，手动停止后在那台机器的保险库下次解锁之前不会自己再启动。'
  return text
}

// 启动另一台 Agent 上的一条转发之前要不要先问：它在那台机器上开给局域网时要问（返回确认框里的文字），
// 只绑那台机器自己时不用（返回 null）。
export function remoteStartConfirm(f: ForwardInfo, nodeName: string): string | null {
  if (!f.lan) return null
  return `这条转发在"${nodeName}"上设了"开给局域网"：启动后会在那台机器所在的网络上开放端口 ${f.port}，那个网络里的设备都能连。`
}

// 得到这几种答复之后再问也是一样的，不用每 3 秒问一次：对方不允许、对方版本不支持，
// 或者本机自己的登录失效了、保险库锁了。
const finalCodes = ['PEER_FORWARDS_DISABLED', 'PEER_FORWARDS_UNSUPPORTED', 'UNAUTHORIZED', 'VAULT_LOCKED']

export interface ForwardPoll {
  // 停止取数。已经发出去的那一次回来之后不再交出去。
  stop: () => void
  // 立刻再取一次（启动、停止之后用），不等下一轮。有一次还没回来时，等它回来再取：
  // 它是操作之前发出去的，结果可能是旧的，不交出去。
  refresh: () => Promise<void>
}

// 定时取另一台 Agent 的转发：马上取一次，之后每 3 秒一次。同一时刻只有一个请求在路上：
// 对方慢的时候不叠着发，回来的结果也就不会乱序。onError 的 final 为真表示已经停下，不会再取。
export function pollForwards<T>(
  fetch: () => Promise<T>,
  on: { onData: (data: T) => void; onError: (err: unknown, final: boolean) => void },
  intervalMs = 3000,
): ForwardPoll {
  let stopped = false
  let timer: ReturnType<typeof setInterval> | undefined
  // 正在路上的那一次；again 表示它回来之后要马上再取一次，并且它自己的结果作废。
  let inflight: Promise<void> | undefined
  let again = false
  const stop = () => {
    stopped = true
    if (timer !== undefined) clearInterval(timer)
  }
  const once = async () => {
    try {
      const data = await fetch()
      if (!stopped && !again) on.onData(data)
    } catch (e) {
      if (stopped || again) return
      const final = finalCodes.includes((e as { code?: string }).code ?? '')
      if (final) stop()
      on.onError(e, final)
    }
  }
  const run = (): Promise<void> => {
    inflight = once().then(() => {
      inflight = undefined
      if (again && !stopped) {
        again = false
        return run()
      }
      again = false
    })
    return inflight
  }
  const tick = () => {
    if (!stopped && !inflight) void run()
  }
  const refresh = (): Promise<void> => {
    if (stopped) return Promise.resolve()
    if (!inflight) return run()
    again = true
    return inflight
  }
  timer = setInterval(tick, intervalMs)
  tick()
  return { stop, refresh }
}
