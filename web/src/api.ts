// Agent 本地接口的封装。接口约定见 docs/接口与协议.md 第 3 节。

export interface UpdateInfo {
  current: string
  latest?: string
  available: boolean
  staged: boolean
  checkedAt?: string
  error?: string
  rolledBack?: string
  // 最近一次更新任务。GET /status 里不带日志，GET /update 里带。
  task?: UpdateTask
}

export interface UpdateLog {
  seq: number
  time: string
  level: 'info' | 'success' | 'warn' | 'error'
  msg: string
}

export type UpdatePhase = 'check' | 'download' | 'verify' | 'selftest' | 'backup' | 'swap' | 'restart' | 'confirm'

// 一次更新任务。所有数字都由 Agent 给出；percent 只在算得出来时才有。
export interface UpdateTask {
  id: string
  kind: 'check' | 'install'
  state: 'running' | 'succeeded' | 'failed' | 'canceled'
  phase: UpdatePhase
  from: string
  to?: string
  startedAt: string
  endedAt?: string
  elapsedMs: number
  percent?: number
  bytesDone?: number
  bytesTotal?: number
  speed?: number
  error?: string
  cancelable: boolean
  lastSeq: number
  logs?: UpdateLog[]
}

// 内嵌 Tailscale 节点的状态。
export interface TailnetStatus {
  state: 'off' | 'starting' | 'needsLogin' | 'running'
  loginUrl?: string
  name?: string
  addr?: string
  error?: string
}

export type Transport = 'tailscale' | 'relay'

// Agent 的一条日志。模块见 docs/日志与会话持久化方案.md 第 5 节。
export type LogLevel = 'debug' | 'info' | 'warn' | 'error'
export interface LogEntry {
  seq: number
  time: string
  level: LogLevel
  component: string
  msg: string
}
export interface LogBatch {
  entries: LogEntry[]
  // 当前最大的序号，下次读取时作为 after。
  last: number
  verbose: boolean
  file: string
}

// 内嵌 Tailscale 节点最近一次网络探测的结果。
export interface TailnetDiag {
  checked: string
  udp: boolean
  ipv4: boolean
  ipv6: boolean
  publicV4?: string
  publicV6?: string
  // easy：外部端口不随目的地址变化；hard：对称型，很难打洞。
  nat?: 'easy' | 'hard'
  // null 表示没探测过，空数组表示探测过但网关都不支持。
  portMap: string[] | null
  derp?: string
  regions: { code: string; name: string; latencyMs: number }[]
}
export interface DiagNode {
  id?: string
  name: string
  addr: string
  online: boolean
  path?: string
  endpoint?: string
}
export interface DiagReport {
  status: TailnetStatus
  diag: TailnetDiag | null
  nodes: DiagNode[]
}
export interface PingResult {
  path: string
  endpoint?: string
  latencyMs: number
}

export interface RelaySummary {
  // Agent 之间的传输方式，以及内嵌 Tailscale 节点的状态。
  transport: Transport
  tailnet: TailnetStatus
  // 以下是 Relay 的状态。
  configured: boolean
  connected: boolean
  version?: string
  latest?: string
  updateAvailable?: boolean
  nodesOnline?: number
  error?: string
  // 本机登记为出口节点时才有。
  exit?: { nodeId: string; name: string; connected: boolean; tunnels: number; error?: string; needsReenroll: boolean }
}

export interface NodeInfo {
  id: string
  name: string
  enrolledAt: string
  fingerprint: string
  online: boolean
  version?: string
  self: boolean
  // 用 Tailscale 传输时才有：节点在 tailnet 里的地址，和本机此刻到它的路径。
  tailnetAddr?: string
  via?: string
}

export interface RelaySettings {
  url: string
  tokenSet: boolean
  headerNames: string[]
}

// 连接过程中的一步，用于诊断。
export interface ConnectStep {
  path: string
  name: string
  ok: boolean
  code?: string
  message: string
}

export interface PathChoice {
  path: string
  name: string
  // 首次连接时这条路径看到的主机指纹；连不到主机时 unreachable 为 true；都没有表示没来得及看。
  fingerprint?: string
  unreachable?: boolean
}

export interface Status {
  relay?: RelaySummary
  configured: boolean
  authenticated: boolean
  unlocked: boolean
  online: boolean
  lan: boolean
  version: string
  email?: string
  serverUrl?: string
  lastSync?: string
  sessions?: number
  // 这个浏览器能不能用本机终端（开关打开，并且是本机，或允许了局域网设备）。
  localShell?: boolean
  loginRetryAfter?: number
  update?: UpdateInfo
}

export interface Asset {
  id: string
  name: string
  host: string
  port: number
  username: string
  folderId: string
  notes: string
  hostKey: string
  exitNode: string
  route: 'auto' | 'direct' | 'relay'
  hasPassword: boolean
  hasPrivateKey: boolean
  hasPassphrase: boolean
}

export interface AssetInput {
  name?: string
  host?: string
  port?: number
  username?: string
  folderId?: string
  notes?: string
  route?: string
  exitNode?: string
  password?: string | null
  privateKey?: string | null
  passphrase?: string | null
  hostKey?: string
}

export interface Folder {
  id: string
  name: string
}

export interface SessionInfo {
  id: string
  assetId: string
  title: string
  // 空是 SSH 资产，local 是本机终端，remote 是另一台 Agent 的终端（此时 path 是它的节点 ID）。
  kind?: string
  path: string
  pathName?: string
  // 经出口节点时 Agent 之间的传输方式；via 是经 Tailscale 时此刻的实际路径（"p2p"、"derp:<区域>"、"peer-relay"）。
  transport?: Transport
  via?: string
  cols: number
  rows: number
  createdAt: string
  attached: number
  exited: boolean
  exitCode: number
  exitError?: string
}

export interface RemoteTerminal {
  node: string
  name: string
}

export interface Settings {
  lan: boolean
  port: number
  autoLockMinutes: number
  sessionKeepMinutes: number
  autoUpdate: boolean
  serverUrl: string
  email: string
  dataDir: string
  localShell: boolean
  localShellLan: boolean
  // 允许本账号的其他 Agent 打开这台机器的终端。
  remoteShell: boolean
  // 本机在局域网里的 IPv4 地址。
  lanAddrs?: string[]
  // 本机终端的两个开关只能在 Agent 所在机器自己的浏览器里改。
  localShellEditable: boolean
}

export class ApiError extends Error {
  code: string
  status: number
  data: Record<string, unknown>
  constructor(status: number, data: Record<string, unknown>) {
    super(typeof data.message === 'string' ? data.message : `请求失败（${status}）`)
    this.status = status
    this.code = typeof data.code === 'string' ? data.code : 'UNKNOWN'
    this.data = data
  }
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  let resp: Response
  try {
    resp = await fetch('/api/v1' + path, {
      method,
      credentials: 'same-origin',
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch {
    throw new ApiError(0, { code: 'AGENT_UNREACHABLE', message: '连不上 Agent，它可能已退出或正在重启' })
  }
  let data: Record<string, unknown> = {}
  try {
    data = await resp.json()
  } catch {
    /* 没有响应体 */
  }
  if (!resp.ok) throw new ApiError(resp.status, data)
  return data as T
}

export const api = {
  status: () => call<Status>('GET', '/status'),
  setup: (serverUrl: string, email: string) => call('POST', '/setup', { serverUrl, email }),
  login: (password: string, totp: string) => call<{ online: boolean }>('POST', '/login', { password, totp }),
  logout: () => call('POST', '/logout'),
  lock: () => call('POST', '/lock'),
  sync: () => call('POST', '/sync'),
  assets: () => call<{ assets: Asset[]; unreadable: number }>('GET', '/assets'),
  createAsset: (a: AssetInput) => call<Asset>('POST', '/assets', a),
  updateAsset: (id: string, a: AssetInput) => call<Asset>('PATCH', `/assets/${id}`, a),
  deleteAsset: (id: string) => call('DELETE', `/assets/${id}`),
  folders: () => call<{ folders: Folder[] }>('GET', '/folders'),
  createFolder: (name: string) => call<Folder>('POST', '/folders', { name }),
  renameFolder: (id: string, name: string) => call<Folder>('PATCH', `/folders/${id}`, { name }),
  deleteFolder: (id: string) => call('DELETE', `/folders/${id}`),
  sessions: () => call<{ sessions: SessionInfo[] }>('GET', '/sessions'),
  openSession: (assetId: string, cols: number, rows: number, acceptHostKey?: string, path?: string) =>
    call<{ session: SessionInfo; warning?: string; steps?: ConnectStep[] }>('POST', '/sessions', {
      assetId,
      cols,
      rows,
      acceptHostKey,
      path,
    }),
  nodes: () => call<{ nodes: NodeInfo[]; relay: RelaySummary }>('GET', '/nodes'),
  enrollNode: (name: string) => call<{ node: { id: string; name: string } }>('POST', '/nodes/enroll', { name }),
  deleteNode: (id: string) => call('DELETE', `/nodes/${id}`),
  tailnet: () => call<TailnetStatus>('GET', '/tailnet'),
  joinTailnet: () => call<TailnetStatus>('POST', '/tailnet/join'),
  leaveTailnet: () => call<TailnetStatus>('POST', '/tailnet/leave'),
  tailnetDiag: () => call<DiagReport>('GET', '/tailnet/diag'),
  tailnetPing: (addr: string) => call<PingResult>('POST', '/tailnet/ping', { addr }),
  // after 是已经拿到的最大序号，只取它之后的。
  logs: (after = 0) => call<LogBatch>('GET', `/logs?after=${after}`),
  setLogsVerbose: (on: boolean) => call<{ verbose: boolean }>('PUT', '/logs/verbose', { on }),
  setTransport: (transport: Transport) => call<{ relay: RelaySummary }>('PUT', '/transport', { transport }),
  relay: () => call<RelaySettings>('GET', '/relay'),
  saveRelay: (url: string, token: string | null, headers: Record<string, string> | null) =>
    call<{ relay: RelaySummary }>('PUT', '/relay', { url, token, headers }),
  // 这个浏览器能打开的终端：本机的，以及在线并且允许了的其他 Agent。
  terminals: (refresh = false) =>
    call<{ local: boolean; remotes: RemoteTerminal[] }>('GET', `/terminals${refresh ? '?refresh=1' : ''}`),
  openRemoteSession: (node: string, cols: number, rows: number) =>
    call<{ session: SessionInfo }>('POST', '/sessions', { kind: 'remote', node, cols, rows }),
  openLocalSession: (cols: number, rows: number) =>
    call<{ session: SessionInfo }>('POST', '/sessions', { kind: 'local', cols, rows }),
  closeSession: (id: string) => call('DELETE', `/sessions/${id}`),
  settings: () => call<Settings>('GET', '/settings'),
  saveSettings: (s: Partial<Settings>) => call<Settings>('PUT', '/settings', s),
  // 更新任务在 Agent 后台执行：下面三个只是开始或取消，进度和日志用 update(after) 取，
  // after 是已经拿到的最后一条日志的序号。
  update: (after = 0) => call<UpdateInfo>('GET', `/update?after=${after}`),
  checkUpdate: () => call<UpdateInfo>('POST', '/update/check'),
  applyUpdate: () => call<UpdateInfo>('POST', '/update/apply'),
  cancelUpdate: () => call<UpdateInfo>('POST', '/update/cancel'),
}

export function streamURL(sessionId: string): string {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${proto}//${location.host}/api/v1/sessions/${sessionId}/stream`
}
