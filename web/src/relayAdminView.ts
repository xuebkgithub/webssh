// "Relay 管理"窗口的纯逻辑：把 Relay 管理端口给的数据整理成要显示的行和文字，
// 拼查询参数，写确认框和结果的文字，决定出错时显示什么。不取数、不碰界面，方便测试。
//
// 这里经手的字符串有一部分来自别的用户（邮箱、备注、节点 ID、版本号、来源地址）。
// 它们只会被原样放进返回的文字里，由界面当文本显示，这里不拼 HTML。

import type { RelayAdminAudit, RelayAdminOpResult, RelayAdminOverview, RelayAdminRelay, RelayAdminSession, RelayAdminUser, RelaySummary, Status } from './api'
import { fmtBytes } from './forwardsView'
import type { ConfirmOptions } from './ui'
import { activeVia, viaErrorView, type Via } from './relayAdminVia'

export const SHARED_TARGET = 'shared'
const SHARED_LABEL = '共享令牌'

// ---- 格式化 ----

// 来自 Relay 的文字在显示之前过一遍：去掉控制字符和改变书写方向的字符（它们能让一段文字
// 看起来是另一个样子），过长的截短。只用于显示；发回给接口的标识不经过这里。
export function cleanText(s: string | null | undefined, max = 300) {
  const chars = [...(s ?? '').replace(/[\p{Cc}\p{Cf}]/gu, '')]
  return chars.length > max ? `${chars.slice(0, max).join('')}…` : chars.join('')
}

// 保存连接设置时要不要重新填写令牌：没存过、被 Relay 拒绝了，或者换了节点或地址。
// 令牌只发给保存它时验证过的那个地方，Agent 一侧也这样要求。
export function tokenRequired(
  saved: { node: string; addr: string; tokenSet: boolean } | null,
  node: string,
  addr: string,
  rejected: boolean,
) {
  return !saved?.tokenSet || rejected || node !== saved.node || addr.trim() !== saved.addr
}

export function fmtDuration(seconds: number) {
  const s = Math.max(0, Math.floor(seconds))
  if (s < 60) return `${s} 秒`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m} 分钟`
  const h = Math.floor(m / 60)
  if (h < 24) return m % 60 ? `${h} 小时 ${m % 60} 分钟` : `${h} 小时`
  const d = Math.floor(h / 24)
  return h % 24 ? `${d} 天 ${h % 24} 小时` : `${d} 天`
}

// 多久以前。iso 为空或不是时间时是"从未"；一分钟以内，或者时间在未来（两台机器的钟差一点），是"刚刚"。
export function fmtAgo(iso: string | null | undefined, now: number) {
  const t = iso ? Date.parse(iso) : NaN
  if (Number.isNaN(t)) return '从未'
  const s = Math.floor((now - t) / 1000)
  if (s < 60) return '刚刚'
  if (s < 3600) return `${Math.floor(s / 60)} 分钟前`
  if (s < 86400) return `${Math.floor(s / 3600)} 小时前`
  return `${Math.floor(s / 86400)} 天前`
}

export function fmtTime(iso: string | null | undefined) {
  const t = iso ? Date.parse(iso) : NaN
  if (Number.isNaN(t)) return '—'
  return new Date(t).toLocaleString(undefined, { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit' })
}

// ---- 概览 ----

// 一次概览读数里和 CPU 有关的部分。at 是取到它的时刻（毫秒）。
export interface CpuSample {
  cpuSeconds?: number
  at: number
}

// CPU 占用率要相邻两次读数才算得出来：这段时间里多用掉的 CPU 时间除以这段时间。
// 算不出来时返回 null：还没有上一次、这个系统上取不到 CPU 时间、Relay 重启过（CPU 时间变小了）。
export function cpuPercent(prev: CpuSample | undefined, cur: CpuSample): number | null {
  if (!prev || prev.cpuSeconds === undefined || cur.cpuSeconds === undefined) return null
  const dt = (cur.at - prev.at) / 1000
  const used = cur.cpuSeconds - prev.cpuSeconds
  if (dt <= 0 || used < 0) return null
  return (used / dt) * 100
}

export interface OverviewCard {
  id: string
  label: string
  value: string
  sub?: string
}

const vaultModes: Record<string, string> = { pipe: '盲管道', http: '反向代理' }

export function overviewCards(o: RelayAdminOverview, cpu: number | null): OverviewCard[] {
  const version = o.latest && o.latest !== o.version ? `版本 ${o.version}（有新版本 ${o.latest}）` : `版本 ${o.version}`
  return [
    { id: 'users', label: '用户', value: String(o.users.total), sub: `在线 ${o.users.online} · 停用 ${o.users.disabled}` },
    { id: 'nodes', label: '在线节点', value: String(o.nodesOnline) },
    { id: 'relays', label: '活跃中转', value: String(o.relays.active), sub: `配对中 ${o.relays.pairing} · 上限 ${o.relays.max}` },
    sessionsCard(o),
    o.vault.mode
      ? { id: 'vault', label: '保险库中转', value: String(o.vault.active), sub: `${vaultModes[o.vault.mode] ?? o.vault.mode} · 上限 ${o.vault.max}` }
      : { id: 'vault', label: '保险库中转', value: '没有开启' },
    { id: 'up', label: '累计上行', value: fmtBytes(o.traffic.bytesUp) },
    { id: 'down', label: '累计下行', value: fmtBytes(o.traffic.bytesDown) },
    { id: 'uptime', label: '已运行', value: fmtDuration(o.uptimeSeconds), sub: version },
    { id: 'cpu', label: 'CPU', value: cpu === null ? '—' : `${cpu.toFixed(1)}%` },
    {
      id: 'memory',
      label: '内存',
      value: fmtBytes(o.resources.heapBytes),
      sub: `向系统申请 ${fmtBytes(o.resources.sysBytes)} · ${o.resources.goroutines} 个协程`,
    },
  ]
}

// 会话数是各台 Agent 自报的；没有上报的中转（对方的 Agent 版本较旧）里有多少会话不知道。
function sessionsCard(o: RelayAdminOverview): OverviewCard {
  const s = o.sessions
  if (!s) return { id: 'sessions', label: '活跃会话', value: '—', sub: '这台 Relay 的版本还不上报会话' }
  const parts: string[] = []
  if (s.reporting > 0) parts.push(`${s.reporting} 条中转在上报`)
  if (s.silent > 0) parts.push(`${s.silent} 条未上报`)
  return { id: 'sessions', label: '活跃会话', value: String(s.active), sub: parts.join(' · ') || '没有中转在上报' }
}

// 有中转没有上报会话时，会话页上的提示。
export function silentRelaysText(o: RelayAdminOverview | null) {
  const n = o?.sessions?.silent ?? 0
  return n > 0 ? `另有 ${n} 条中转没有上报会话（对方的 Agent 版本较旧），它们的会话不在这里。` : ''
}

// 有用户、同时还接受共享令牌：被停用的用户换回共享令牌仍然能连，要提醒。
export function sharedTokenWarning(o: RelayAdminOverview) {
  return o.sharedToken && o.users.total > 0
}

// ---- 用户 ----

export type UserAction = 'kick' | 'disable' | 'enable'

export interface UserRow {
  // target 是发给接口的那个标识：邮箱，"共享令牌"一组是 shared。
  target: string
  label: string
  shared: boolean
  state: 'online' | 'offline' | 'disabled'
  stateText: string
  nodes: number
  relays: number
  upText: string
  downText: string
  lastSeenText: string
  note: string
  actions: UserAction[]
}

export function userRows(items: RelayAdminUser[], now: number): UserRow[] {
  return items.map((u) => {
    const shared = !!u.shared
    const state = u.disabled ? 'disabled' : u.online ? 'online' : 'offline'
    return {
      target: shared ? SHARED_TARGET : u.email,
      label: shared ? SHARED_LABEL : cleanText(u.email),
      shared,
      state,
      stateText: { online: '在线', offline: '离线', disabled: '停用' }[state],
      nodes: u.nodes,
      relays: u.relays,
      upText: fmtBytes(u.bytesUp),
      downText: fmtBytes(u.bytesDown),
      lastSeenText: fmtAgo(u.lastSeen, now),
      note: cleanText(u.note),
      // "共享令牌"一组不是用户，只能断开；停用的可以启用，其余的可以停用。
      actions: shared ? ['kick'] : u.disabled ? ['kick', 'enable'] : ['kick', 'disable'],
    }
  })
}

// ---- 中转 ----

export interface RelayRow {
  id: string
  kindText: string
  userText: string
  nodeText: string
  source: string
  state: RelayAdminRelay['state']
  stateText: string
  sinceText: string
  lastActiveText: string
  upText: string
  downText: string
  // 会话数。没有上报的是"未上报"，不是 0；保险库中转和还在配对的没有会话可言。
  sessionsText: string
}

export function relayRows(items: RelayAdminRelay[], now: number): RelayRow[] {
  return items.map((r) => ({
    id: r.id,
    kindText: r.kind === 'vault' ? '保险库' : '隧道',
    userText: cleanText(r.user) || SHARED_LABEL,
    nodeText: cleanText(r.node) || '—',
    source: cleanText(r.source),
    state: r.state,
    stateText: r.state === 'active' ? '已连接' : '配对中',
    sinceText: fmtTime(r.since),
    lastActiveText: fmtAgo(r.lastActive, now),
    upText: fmtBytes(r.bytesUp),
    downText: fmtBytes(r.bytesDown),
    sessionsText: typeof r.sessions === 'number' ? String(r.sessions) : r.kind === 'vault' || r.state !== 'active' ? '—' : '未上报',
  }))
}

// ---- 会话 ----

const sessionKinds: [string, string][] = [
  ['ssh', 'SSH 终端'],
  ['shell', '本机终端'],
  ['attach', '接入会话'],
  ['files', '文件'],
  ['tcp', 'TCP 转发'],
  ['udp', 'UDP 转发'],
  ['other', '其他'],
]
const sessionKindTexts = new Map(sessionKinds)

export const sessionKindOptions = [{ value: '', label: '全部种类' }, ...sessionKinds.map(([value, label]) => ({ value, label }))]

export interface SessionRow {
  // 原样的编号，发回给接口用。
  id: string
  kind: string
  kindText: string
  nameText: string
  targetText: string
  userText: string
  nodeText: string
  sinceText: string
}

// 种类、名称、目标、开始时间是别的用户的 Agent 自报的：只当文本显示。
export function sessionRows(items: RelayAdminSession[]): SessionRow[] {
  return items.map((s) => ({
    id: s.id,
    kind: s.kind,
    kindText: sessionKindTexts.get(s.kind) ?? '其他',
    nameText: cleanText(s.name) || '—',
    targetText: cleanText(s.target) || '—',
    userText: cleanText(s.user) || SHARED_LABEL,
    nodeText: cleanText(s.node) || '—',
    sinceText: fmtTime(s.since),
  }))
}

// ---- 操作记录 ----

export interface AuditRow {
  timeText: string
  actionText: string
  targetText: string
  resultText: string
  ok: boolean
  source: string
  claimedByText: string
}

const actionTexts: Record<string, string> = {
  'relay.close': '关闭中转',
  'session.close': '断开会话',
  'user.kick': '断开连接',
  'user.disable': '停用用户',
  'user.enable': '启用用户',
}
const resultTexts: Record<string, string> = { ok: '成功', not_found: '目标不存在', bad_request: '请求无效', failed: '失败' }

export function auditRows(items: RelayAdminAudit[]): AuditRow[] {
  return items.map((e) => ({
    timeText: fmtTime(e.time),
    actionText: actionTexts[e.action] ?? cleanText(e.action),
    targetText: e.target === SHARED_TARGET ? SHARED_LABEL : e.target === '<invalid>' ? '（写法不对的目标）' : cleanText(e.target),
    resultText: resultTexts[e.result] ?? cleanText(e.result),
    ok: e.result === 'ok',
    source: cleanText(e.source) || '—',
    claimedByText: cleanText(e.claimedBy) || '—',
  }))
}

// ---- 查询参数和分页 ----

export interface ListFilter {
  q?: string
  user?: string
  kind?: string
  state?: string
  // 页码从 1 开始。
  page: number
  pageSize: number
}

// 搜索、筛选、分页都由 Relay 一侧做：这里只把条件拼成查询串。
export function listQuery(f: ListFilter) {
  const p = new URLSearchParams()
  const q = f.q?.trim()
  if (q) p.set('q', q)
  if (f.user) p.set('user', f.user)
  if (f.kind) p.set('kind', f.kind)
  if (f.state) p.set('state', f.state)
  p.set('offset', String(Math.max(0, f.page - 1) * f.pageSize))
  p.set('limit', String(f.pageSize))
  return `?${p.toString()}`
}

export interface PageInfo {
  from: number
  to: number
  pages: number
  hasPrev: boolean
  hasNext: boolean
  text: string
}

export function pageInfo(total: number, page: number, pageSize: number): PageInfo {
  const pages = Math.max(1, Math.ceil(total / pageSize))
  // 翻到后面之后数据少了，页码可能超出：按最后一页算。
  const cur = Math.min(Math.max(1, page), pages)
  const from = total === 0 ? 0 : (cur - 1) * pageSize + 1
  const to = Math.min(total, cur * pageSize)
  return {
    from,
    to,
    pages,
    hasPrev: page > 1,
    hasNext: cur < pages,
    text: total === 0 ? '共 0 个' : `第 ${from} 到 ${to} 个，共 ${total} 个`,
  }
}

// ---- 确认框和结果 ----

interface UserSubject {
  label: string
  nodes: number
  relays: number
  shared: boolean
}

function scope(u: UserSubject) {
  return `现在有 ${u.nodes} 个在线节点、${u.relays} 条中转。`
}

// ownLink 为真：管理连接自己经过的节点用的就是这个用户（或共享令牌）的令牌，
// 这次操作会把管理连接一起断开。
export function kickConfirm(u: UserSubject, ownLink = false): ConfirmOptions {
  let content = `${scope(u)}它们会立刻断开。这不是停用：Agent 会自己重连，用来清理卡住的连接。`
  if (ownLink) content += '注意：这个窗口的管理连接也在其中，它会一起断开再重连，这次操作可能显示“没有等到应答”，以刷新后的列表为准。'
  return {
    title: u.shared ? '断开所有用共享令牌的连接？' : `断开 ${u.label} 的全部连接？`,
    content,
    confirmText: '断开',
    danger: true,
  }
}

export function disableConfirm(u: UserSubject, sharedToken: boolean, ownLink = false): ConfirmOptions {
  let content = `${scope(u)}停用后这个用户的全部连接会立刻断开，在启用之前用这个令牌连不上。`
  if (sharedToken) content += '注意：这台 Relay 还接受共享令牌，这个用户要是知道共享令牌，换成它仍然可以连接。'
  if (ownLink)
    content +=
      '警告：这个窗口的管理连接用的就是这个用户的令牌。停用之后这里也连不上这台 Relay，没法在这里启用，只能到 Relay 那台机器上运行 webssh-relay user enable <邮箱>。'
  return { title: `停用 ${u.label}？`, content, confirmText: '停用', danger: true }
}

export function closeRelayConfirm(r: Pick<RelayRow, 'kindText' | 'userText' | 'nodeText'>): ConfirmOptions {
  const what = r.nodeText && r.nodeText !== '—' ? `${r.userText} 连到 ${r.nodeText} 的${r.kindText}` : `${r.userText} 的${r.kindText}中转`
  return {
    title: '关闭这条中转？',
    content: `${what}会立刻断开，它上面的会话一起断。这不会停用用户：对方可以马上重连。`,
    confirmText: '关闭',
    danger: true,
  }
}

// 断开一个会话。Relay 是请对方的 Agent 去断的；对方 5 秒内没有照做，它会关掉整条中转。
export function closeSessionConfirm(r: Pick<SessionRow, 'kind' | 'kindText' | 'nameText' | 'targetText' | 'userText' | 'nodeText'>): ConfirmOptions {
  // 名称和目标是对方的 Agent 自报的：截短，并和 Relay 自己知道的用户、节点分开写。
  const clip = (s: string) => ([...s].length > 40 ? `${[...s].slice(0, 40).join('')}…` : s)
  const what = r.nameText !== '—' ? `，自报的名称是"${clip(r.nameText)}"` : r.targetText !== '—' ? `，自报的目标是 ${clip(r.targetText)}` : ''
  const where = r.nodeText !== '—' ? `（经 ${r.nodeText}）` : ''
  let content = `${r.userText} 的${r.kindText}${where}会被断开${what}。`
  if (r.kind === 'tcp' || r.kind === 'udp') content += '断开的只是这一条连接，转发本身不会停，对方再连就是一条新的。'
  else content += '这个会话会结束，不会自己接回来；对方可以重新打开。'
  content += 'Relay 是请对方的 Agent 去断开的：它在 5 秒内没有照做的话，Relay 会关闭整条中转，这个用户到那个节点的其他会话会一起中断。'
  return { title: '断开这个会话？', content, confirmText: '断开', danger: true }
}

export function closeSessionResultText(r: RelayAdminOpResult) {
  let text = r.relayClosed
    ? '对方的 Agent 没有在 5 秒内照做，已关闭整条中转，它上面的其他会话一起中断了'
    : '已断开这个会话（对方的 Agent 报告它已经结束；要确保断开，请关闭整条中转或停用用户）'
  if (r.auditSaved === false) text += '（这次操作没有写进 Relay 的审计文件，只在它的日志里）'
  return text
}

export type AdminOp = UserAction | 'close' | 'session'

export function opResultText(op: AdminOp, label: string, r: RelayAdminOpResult) {
  const n = typeof r.closed === 'number' ? r.closed : 0
  let text: string
  switch (op) {
    case 'kick':
      text = n > 0 ? `已断开 ${label} 的 ${n} 条连接` : `${label} 现在没有连接`
      break
    case 'disable':
      text = n > 0 ? `已停用 ${label}，断开了 ${n} 条连接` : `已停用 ${label}`
      break
    case 'enable':
      text = `已启用 ${label}`
      break
    default:
      text = '这条中转已关闭'
  }
  if (r.auditSaved === false) text += '（这次操作没有写进 Relay 的审计文件，只在它的日志里）'
  return text
}

interface ErrLike {
  code?: string
  message?: string
  data?: Record<string, unknown>
}

export function opFailedText(op: AdminOp, e: ErrLike) {
  if (op === 'close' && e.code === 'NOT_FOUND') return '这条中转已经结束了'
  if (op === 'session' && e.code === 'NOT_FOUND') return '这个会话已经结束了'
  if (e.code === 'RATE_LIMITED') return '操作太频繁，请稍后再试'
  if (e.code === 'RELAY_ADMIN_RESULT_UNKNOWN')
    return '请求发出去之后连接断开了，没有等到应答。操作多半已经执行（它可能正好断开了管理连接自己），请以刷新后的列表为准。'
  return e.message || `操作没有成功（${e.code ?? '未知'}）`
}

// ---- 出错时显示什么 ----

export interface ErrorView {
  text: string
  // 要回到设置表单：还没有设置好，或者管理令牌不对。
  toSetup: boolean
  // 不是这个窗口能处理的：Agent 自己的登录失效了，或者保险库锁了。交给上层。
  fatal: boolean
  // 给出“改用经出口节点”的按钮：Relay 没有在中继端口上开管理接口。
  useNode?: boolean
}

// via 默认是窗口此刻用的方式：经 Relay 地址时，连不上、地址变了、证书不对有另外的说法。
export function errorView(e: ErrLike, nodeName = '', via: Via = activeVia()): ErrorView {
  const own = viaErrorView(e, via)
  if (own) return { ...own, fatal: false }
  const node = nodeName ? `"${nodeName}"` : '设置里的那台节点'
  switch (e.code) {
    case 'RELAY_ADMIN_NOT_CONFIGURED':
      return { text: '还没有设置到 Relay 管理端口的连接。', toSetup: true, fatal: false }
    case 'RELAY_ADMIN_UNAUTHORIZED':
      return { text: '管理令牌不对，或者 Relay 上的管理令牌已经换过了。请重新填写。', toSetup: true, fatal: false }
    case 'NODE_OFFLINE':
      return { text: `${node}不在线，Agent 没法经它连到 Relay 的管理端口。`, toSetup: false, fatal: false }
    case 'RELAY_ADMIN_UNREACHABLE': {
      // Agent 给的说明以"连不上 Relay 的管理端口："开头，这里已经说过一遍了，只留后面的原因。
      const why = (e.message ?? '').replace(/^连不上 Relay 的管理端口[：:]\s*/, '')
      return { text: `${node}在线，但没有连上管理端口${why ? `：${why}` : '。'}`, toSetup: false, fatal: false }
    }
    case 'UNAUTHORIZED':
    case 'VAULT_LOCKED':
      return { text: e.message ?? '', toSetup: false, fatal: true }
  }
  return { text: e.message || `请求没有成功（${e.code ?? '未知'}）`, toSetup: false, fatal: false }
}

// 会话页取不到数据时显示什么。旧版的 Relay 没有这个接口，答的是 404。
export function sessionsErrorText(e: ErrLike, nodeName = '') {
  if (e.code === 'NOT_FOUND') return '这台 Relay 的版本还不支持会话上报，升级到 v0.9.12 或更高之后这里才有内容。'
  return errorView(e, nodeName).text
}

// ---- 定时刷新 ----

// 得到这几种答复之后再问也是一样的：没有设置好、令牌不对，或者本机的登录失效了、保险库锁了。
// 经 Relay 地址时另有三种：Relay 没开、证书不对，再问也一样。
const finalCodes = ['RELAY_ADMIN_NOT_CONFIGURED', 'RELAY_ADMIN_UNAUTHORIZED', 'UNAUTHORIZED', 'VAULT_LOCKED', 'RELAY_ADMIN_NOT_ENABLED', 'RELAY_CERT_MISMATCH', 'RELAY_CERT_UNTRUSTED']

export function isFinalCode(code: string | undefined) {
  return finalCodes.includes(code ?? '')
}

export interface Poll {
  stop: () => void
  // 立刻再取一次（操作之后用）。有一次还没回来时，等它回来再取，它自己的结果作废。
  refresh: () => Promise<void>
}

// 马上取一次，之后每 5 秒一次。同一时刻只有一个请求在路上。和 forwardsView 的 pollForwards 是
// 同一个做法，认的错误码不同；管理数据每次都要经隧道，间隔比转发的 3 秒长。
export function poll<T>(
  fetch: () => Promise<T>,
  on: { onData: (data: T) => void; onError: (err: unknown, final: boolean) => void },
  intervalMs = 5000,
): Poll {
  let stopped = false
  let inflight: Promise<void> | undefined
  let again = false
  const timer = setInterval(() => tick(), intervalMs)
  const stop = () => {
    stopped = true
    clearInterval(timer)
  }
  // 回调里出了异常不能让轮询停摆：记下来，下一轮照常。
  const safely = (fn: () => void) => {
    try {
      fn()
    } catch (err) {
      console.error('relay admin poll callback failed', err)
    }
  }
  const once = async () => {
    let data: T
    try {
      data = await fetch()
    } catch (e) {
      if (stopped || again) return
      const final = isFinalCode((e as ErrLike).code)
      if (final) stop()
      safely(() => on.onError(e, final))
      return
    }
    if (!stopped && !again) safely(() => on.onData(data))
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
  function tick() {
    if (!stopped && !inflight) void run()
  }
  const refresh = (): Promise<void> => {
    if (stopped) return Promise.resolve()
    if (!inflight) return run()
    again = true
    return inflight
  }
  tick()
  return { stop, refresh }
}

// 与设置里"节点与中继 → Relay 管理"入口的显示条件一致；锁定时设置入口本来就进不去，所以这里也要求解锁。
export function showRelayAdminButton(s: Pick<Status, 'unlocked'> & { relay?: Pick<RelaySummary, 'transport' | 'configured'> }): boolean {
  return s.unlocked && s.relay?.transport === 'relay' && s.relay.configured === true
}
