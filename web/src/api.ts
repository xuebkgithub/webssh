// Agent 本地接口的封装。接口约定见 docs/接口与协议.md 第 3 节。

import type { StartupCommand } from './startupCommands'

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
  // 这条日志说的是哪台机器：资产 ID、出口节点 ID，或 local（本机）。和机器无关的日志没有。
  machine?: string
  machineName?: string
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
export interface PingResult {
  path?: string
  endpoint?: string
  latencyMs?: number
  // 经隧道发一次保活请求的往返时间：本机到出口节点，含途经的 Relay 或 Tailscale。
  tunnelMs?: number
  // 用的是已有的隧道；否则是为这次探测新建的，setupMs 是建立它用的时间。
  reused?: boolean
  setupMs?: number
  // Tailscale 通但隧道没建成时的原因。
  tunnelError?: string
}
// 经某个来源读一次版本清单并验签的结果。
export interface UpdateTestResult {
  ok: boolean
  source: string
  version?: string
  ms: number
  error?: string
}
// 终端数据流里的 stats 帧：这个会话的连接情况，Agent 每 2 秒发一次。
export interface ConnStats {
  // 经 Tailscale 时 Agent 之间的路径，其余为空。
  via: string
  // 本机到目标主机的往返时间（毫秒），含途经的出口节点；量不了或还没量过时没有。
  rttMs?: number
  // 本机到出口节点这一段；直连和本机终端没有。
  tunnelMs?: number
  // 最近 2 秒的平均速率，字节每秒。up 是发往主机，down 是从主机收到。
  up: number
  down: number
  bytesIn: number
  bytesOut: number
  // 会话建立的时间。
  since: string
  // 连接中断后自己接上的次数。
  reconnects: number
}
// 一次分段探测：各阶段的耗时（毫秒）和一句结论。
export interface Probe {
  url: string
  checked: string
  ok: boolean
  status?: number
  stage?: string
  error?: string
  dnsMs: number
  connectMs: number
  tlsMs: number
  firstByteMs: number
  totalMs: number
  addr?: string
  proxied?: boolean
  certExpires?: string
  // 连 Relay 时的证书问题和对方证书的指纹，见 relayCert.ts。
  certIssue?: 'mismatch' | 'untrusted'
  certPin?: string
  verdict: string
  kind: 'ok' | 'warn' | 'error'
}
// 到 Vaultwarden 的探测另外带着线路的情况。
export interface VaultProbe extends Probe {
  via?: 'direct' | 'relay'
  // 经 Relay 那条备用线路单独探的结果；本机不知道 Relay 的地址时没有。
  relay?: { ok: boolean; mode?: 'pipe' | 'http'; totalMs: number; error?: string; verdict: string; kind: 'ok' | 'warn' | 'error' }
}
export interface RelayProbe extends Probe {
  version?: string
  latest?: string
  proto?: number
  nodesOnline: number
}
export interface DiagPeer {
  id?: string
  name: string
  addr?: string
  online: boolean
  path?: string
  endpoint?: string
  note?: string
}
// 网络诊断页的全部内容。tailnet 和 relay 只有当前传输方式对应的那一个。
export interface Diag {
  transport: Transport
  vault: { url: string; unlocked: boolean; online: boolean; offlineReason?: string; lastSync?: string; lastSyncMs?: number; probe: VaultProbe | null }
  tailnet?: { status: TailnetStatus; diag: TailnetDiag | null }
  relay?: {
    configured: boolean
    url?: string
    headers: number
    probe: RelayProbe | null
    websocket: 'ok' | 'failed' | 'unknown'
    exit?: { name: string; connected: boolean; tunnels: number; error?: string }
  }
  nodes: DiagPeer[]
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
  // 固定的 Relay 证书公钥指纹，没有固定时是空串。
  pin: string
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
  // 最近一次成功的同步用了多少毫秒。
  lastSyncMs?: number
  // 保险库离线（只读）时的原因。
  offlineReason?: string
  sessions?: number
  // 本机正在运行的端口转发条数。
  forwards?: number
  // 保险库此刻走的线路。
  vaultVia?: 'direct' | 'relay'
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
  // kind 为空是 SSH 主机，其余是端口转发：host、port 是出口节点网络里的目标（socks5 没有），
  // exitNode 必填。
  kind: ForwardKind | ''
  // 默认的本机端口，0 表示按目标端口推出来。
  listenPort: number
  // 只对 tcp：http 或 https 表示这是一个网页，界面上多一个"在浏览器打开"。
  web: '' | 'http' | 'https'
  // 监听节点：节点 ID 到它上面的设置。
  listen?: Record<string, ListenNode>
  // SSH 资产的启动命令：新建终端会话后由 Agent 依次写入终端。没有时省略。
  commands?: StartupCommand[]
}

export type ForwardKind = 'tcp' | 'udp' | 'socks5'

export interface ListenNode {
  auto: boolean
  port?: number
  lan?: boolean
}

// 一条端口转发在这台 Agent 上的情况。
export interface ForwardInfo {
  id: string
  name: string
  kind: ForwardKind
  target?: string
  web?: string
  exitNode: string
  exitName?: string
  // error 表示没能启动起来（端口被占用等），原因在 error 里。
  state: 'stopped' | 'listening' | 'error'
  error?: string
  // 本机是不是它的监听节点；auto、port、lan 是本机生效的设置。
  listener: boolean
  auto: boolean
  port: number
  lan: boolean
  via?: string
  listen?: string
  conns: number
  total: number
  bytesUp: number
  bytesDown: number
  since?: string
  // 最近一次经出口节点的拨号成功了。
  ready: boolean
  lastError?: string
  lastErrorAt?: string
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
  // 端口转发。kind 只在新建时有效。
  kind?: ForwardKind
  listenPort?: number
  web?: string
  listen?: Record<string, ListenNode>
  // 启动命令：不带表示不改，空数组表示清空。
  commands?: StartupCommand[]
}

export interface Folder {
  id: string
  name: string
}

export interface SessionInfo {
  id: string
  assetId: string
  title: string
  // 空是 SSH 资产，local 是本机终端，remote 是另一台 Agent 的终端（此时 path 是它的节点 ID），
  // files 是文件会话：资产上的、本机磁盘的（path 是 local），或另一台 Agent 磁盘的（node 是它的节点 ID）。
  kind?: string
  node?: string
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
  // kind 为 peer 的会话都有，kind 为 remote 的在对方版本够新时也有：它接入的是另一台 Agent（path）上的哪个会话。
  peer?: string
  // 会话当前有没有控制端（终端会话同一时刻至多一个连接能输入）。
  controlled?: boolean
  // 只有另一台 Agent 经隧道打开的本机终端有：opener 是那台 Agent 自报的标识，openerName 是它的名称。
  opener?: string
  openerName?: string
}

// 目录里的一项。mode 是权限位（例如 0o644），mtime 是毫秒。
export interface FileEntry {
  name: string
  type: 'file' | 'dir' | 'link' | 'other'
  size: number
  mode: number
  mtime: number
  uid: number
  gid: number
  // 链接指向哪里、指向的是不是目录。
  target?: string
  targetDir?: boolean
}

export interface FileList {
  path: string
  home: string
  entries: FileEntry[]
  // 目录里的项太多，只给出了前一部分。
  truncated: boolean
}

// 传输任务。copy 是主机上的复制（数据由 Agent 搬，关掉页面也接着跑）；upload 是浏览器传上去的
// 一批文件（Agent 只记账，数据在浏览器手里）。
export type JobState = 'running' | 'paused' | 'conflict' | 'waiting' | 'done' | 'failed' | 'canceled' | 'interrupted'
export type ConflictChoice = 'overwrite' | 'skip' | 'rename'
export interface JobConflict {
  rel: string
  dst: string
  srcSize: number
  srcMtime: number
  dstSize: number
  dstMtime: number
}
export interface FileJob {
  id: string
  kind: 'copy' | 'upload'
  name: string
  sources?: string[]
  dest: string
  // 来源在别的机器上时：它是谁（'local' 或 'asset:<ID>'）和名称。
  from?: string
  fromName?: string
  policy: 'ask' | ConflictChoice
  state: JobState
  message?: string
  scanning?: boolean
  filesTotal: number
  filesDone: number
  filesSkipped: number
  filesFailed: number
  bytesTotal: number
  bytesDone: number
  speed: number
  current?: string
  conflicts: JobConflict[]
  conflictCount: number
  failures: { path: string; message: string }[]
  createdAt: number
  finishedAt?: number
}
export interface JobAction {
  action: 'pause' | 'resume' | 'retry' | 'cancel' | 'resolve' | 'finish'
  choice?: ConflictChoice
  rel?: string
  all?: boolean
  filesTotal?: number
  bytesTotal?: number
  filesSkipped?: number
  failures?: { path: string; message: string }[]
}

export interface RemoteTerminal {
  node: string
  name: string
  // 能在它上面新开一个终端（它打开了"允许其他 Agent 打开本机终端"）。
  shell?: boolean
  // 还能打开它的磁盘（它的版本够新）。
  files?: boolean
  // 能查看和接入它正在运行的终端会话。
  sessions?: boolean
  // 能查看和启停它的端口转发。
  forwards?: boolean
}

// 另一台 Agent 上的一个终端会话。
export interface PeerSession {
  id: string
  title: string
  kind?: string
  path: string
  pathName?: string
  createdAt: string
  attached: number
  controlled: boolean
  exited: boolean
}

// auto：先直连，不通换 Relay；direct：只直连；relay：只经 Relay。
export type VaultRoute = 'auto' | 'direct' | 'relay'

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
  // 允许本账号的其他 Agent 查看和接入这台机器上正在运行的终端会话。默认允许。
  peerSessions: boolean
  // 允许本账号的其他 Agent 查看和启停这台机器上的端口转发。默认允许。
  peerForwards: boolean
  // 更新的下载方式。updateProxy 里的密码是打过码的（***），原样交回去表示没改。
  updateUrl: string
  updateMirrors: string[]
  updateProxy: string
  // 访问 Vaultwarden 的几个参数。
  vaultConnectSeconds: number
  vaultTimeoutSeconds: number
  vaultRetries: number
  vaultSyncMinutes: number
  vaultRetrySeconds: number
  // 到 Vaultwarden 走哪条线路，以及此刻实际走的线路、本机知不知道 Relay 的地址。
  vaultRoute: VaultRoute
  vaultRouteInfo?: { mode: VaultRoute; via: 'direct' | 'relay'; relayKnown: boolean; relayHost?: string }
  // 本机在局域网里的 IPv4 地址。
  lanAddrs?: string[]
  // 本机终端的两个开关只能在 Agent 所在机器自己的浏览器里改。
  localShellEditable: boolean
}

// ---- Relay 管理 ----
// 这些类型对应 Relay 管理端口的应答，由 Agent 原样带回（见 docs/接口与协议.md 第 5.1 节）。
// 里面的字符串有一部分来自别的用户（邮箱、备注、节点 ID、版本号、来源地址），只能当文本显示。

export interface RelayAdminConfig {
  // relay：经 Relay 地址；node：经出口节点。旧版 Agent 的设置没有这一项，Agent 按 node 返回。
  via: 'relay' | 'node'
  node: string
  addr: string
  tokenSet: boolean
  // 经 Relay 地址时：保存令牌之后 Relay 设置的地址或证书指纹变了，令牌不能再用。
  relayChanged?: boolean
}

export interface RelayAdminOverview {
  version: string
  latest: string
  started: string
  uptimeSeconds: number
  users: { total: number; online: number; disabled: number }
  nodesOnline: number
  relays: { active: number; pairing: number; max: number }
  // 各条中转报上来的会话（v0.9.12 起，旧版的 Relay 没有）：active 是会话数，reporting 是在上报的
  // 中转数，silent 是已经连上但没有上报的中转数（对方的 Agent 版本较旧）。
  sessions?: { active: number; reporting: number; silent: number }
  vault: { mode: string; active: number; max: number }
  traffic: { bytesUp: number; bytesDown: number }
  sharedToken: boolean
  // cpuSeconds 是进程累计用掉的 CPU 时间，有的系统上没有。
  resources: { goroutines: number; heapBytes: number; sysBytes: number; cpuSeconds?: number }
}

export interface RelayAdminUser {
  email: string
  // shared 为真的是"共享令牌"这一组，不是用户。
  shared?: boolean
  disabled: boolean
  created: string | null
  note: string
  online: boolean
  nodes: number
  relays: number
  bytesUp: number
  bytesDown: number
  firstSeen: string | null
  lastSeen: string | null
}

export interface RelayAdminNode {
  id: string
  since: string
  version: string
  ip: string
}

export interface RelayAdminRelay {
  id: string
  kind: 'tunnel' | 'vault'
  user: string
  node: string
  source: string
  state: 'pairing' | 'active'
  since: string
  lastActive: string
  bytesUp: number
  bytesDown: number
  // 最近一次上报的会话数。null 是没有上报过（不知道，不是 0）；旧版的 Relay 没有这一项。
  sessions?: number | null
}

// 一条中转里的一个会话。kind、target、name、since 是那台 Agent 自报的，Relay 不验证。
export interface RelayAdminSession {
  // 中转的 id、一个点和这个会话在上报里的编号。
  id: string
  relay: string
  user: string
  node: string
  source: string
  // ssh、shell、attach、files、tcp、udp、other。
  kind: string
  target: string
  name: string
  since: string
}

export interface RelayAdminUserDetail extends RelayAdminUser {
  nodeList: RelayAdminNode[]
  relayList: RelayAdminRelay[]
}

export interface RelayAdminAudit {
  time: string
  action: string
  target: string
  result: string
  source: string
  // 请求自报的邮箱，Relay 没有验证过。
  claimedBy: string
}

export interface RelayAdminPage<T> {
  items: T[]
  total: number
}

// 管理操作的应答。closed 在断开和停用时是断开的连接数，在关闭中转时是 true。
export interface RelayAdminOpResult {
  closed?: number | boolean
  sharedToken?: boolean
  auditSaved?: boolean
  // 断开会话时：对方的 Agent 没有照做，Relay 关闭了整条中转。
  relayClosed?: boolean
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
  // relay 是这台机器直连不上 Vaultwarden 时用来中转的 Relay。
  setup: (serverUrl: string, email: string, relay?: { url: string; token: string }) =>
    call<{ ok: boolean; via?: 'direct' | 'relay' }>('POST', '/setup', { serverUrl, email, relayUrl: relay?.url, relayToken: relay?.token }),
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
  // node 是本机的节点 ID（没登记时为空）；locked 为真时保险库锁着，只列得出正在运行的。
  forwards: () => call<{ forwards: ForwardInfo[]; node: string; locked: boolean }>('GET', '/forwards'),
  startForward: (id: string) => call<{ listen: string }>('POST', `/forwards/${encodeURIComponent(id)}/start`),
  stopForward: (id: string) => call('POST', `/forwards/${encodeURIComponent(id)}/stop`),
  // 路径里的节点 ID 和转发 ID 都转义：转发 ID 是另一台 Agent 给的，不能让它改写请求的路径。
  // 另一台 Agent 上的端口转发：每一项和它自己的 /forwards 给的一样，状态和监听地址是那台机器上的。
  // locked 表示它的保险库锁着，这时只有正在运行的。
  nodeForwards: (node: string) => call<{ node: string; name: string; forwards: ForwardInfo[]; locked: boolean }>('GET', `/nodes/${encodeURIComponent(node)}/forwards`),
  startNodeForward: (node: string, id: string) => call<{ listen: string }>('POST', `/nodes/${encodeURIComponent(node)}/forwards/${encodeURIComponent(id)}/start`),
  stopNodeForward: (node: string, id: string) => call<{ stopped: boolean }>('POST', `/nodes/${encodeURIComponent(node)}/forwards/${encodeURIComponent(id)}/stop`),
  nodes: () => call<{ nodes: NodeInfo[]; relay: RelaySummary }>('GET', '/nodes'),
  enrollNode: (name: string) => call<{ node: { id: string; name: string } }>('POST', '/nodes/enroll', { name }),
  deleteNode: (id: string) => call('DELETE', `/nodes/${id}`),
  tailnet: () => call<TailnetStatus>('GET', '/tailnet'),
  joinTailnet: () => call<TailnetStatus>('POST', '/tailnet/join'),
  leaveTailnet: () => call<TailnetStatus>('POST', '/tailnet/leave'),
  updateTest: (mirror: string, proxy: string) => call<UpdateTestResult>('POST', '/update/test', { mirror, proxy }),
  diag: () => call<Diag>('GET', '/diag'),
  diagVault: () => call<VaultProbe>('POST', '/diag/vault'),
  diagRelay: () => call<RelayProbe>('POST', '/diag/relay'),
  diagPing: (n: { id?: string; addr?: string }) => call<PingResult>('POST', '/diag/ping', { id: n.id ?? '', addr: n.addr ?? '' }),
  // after 是已经拿到的最大序号，只取它之后的。
  // source 为 files 时取文件操作日志（另一个文件，序号各算各的）。
  logs: (after = 0, source = '') => call<LogBatch>('GET', `/logs?after=${after}${source ? `&source=${source}` : ''}`),
  setLogsVerbose: (on: boolean) => call<{ verbose: boolean }>('PUT', '/logs/verbose', { on }),
  setTransport: (transport: Transport) => call<{ relay: RelaySummary }>('PUT', '/transport', { transport }),
  relay: () => call<RelaySettings>('GET', '/relay'),
  // token、headers、pin 为 null 表示不改；地址变了时 pin 为 null 表示不再固定指纹。
  saveRelay: (url: string, token: string | null, headers: Record<string, string> | null, pin: string | null = null) =>
    call<{ relay: RelaySummary }>('PUT', '/relay', { url, token, headers, pin }),
  // Relay 管理。query 是 relayAdminView 的 listQuery 拼好的查询串（带问号）。
  relayAdminConfig: () => call<RelayAdminConfig>('GET', '/relay-admin/config'),
  // token 为 null 表示不改。保存之前 Agent 会实际连一次管理端口。
  saveRelayAdminConfig: (via: 'relay' | 'node', node: string, addr: string, token: string | null) =>
    call<RelayAdminConfig>('PUT', '/relay-admin/config', { via, node, addr, token }),
  relayAdminLogout: () => call<{ ok: boolean }>('DELETE', '/relay-admin/config/token'),
  relayAdminOverview: () => call<RelayAdminOverview>('GET', '/relay-admin/overview'),
  relayAdminUsers: (query: string) => call<RelayAdminPage<RelayAdminUser>>('GET', `/relay-admin/users${query}`),
  relayAdminUser: (target: string) => call<RelayAdminUserDetail>('GET', `/relay-admin/users/${encodeURIComponent(target)}`),
  relayAdminRelays: (query: string) => call<RelayAdminPage<RelayAdminRelay>>('GET', `/relay-admin/relays${query}`),
  relayAdminAudit: (query: string) => call<RelayAdminPage<RelayAdminAudit>>('GET', `/relay-admin/audit${query}`),
  relayAdminCloseRelay: (id: string) => call<RelayAdminOpResult>('POST', `/relay-admin/relays/${encodeURIComponent(id)}/close`),
  relayAdminSessions: (query: string) => call<RelayAdminPage<RelayAdminSession>>('GET', `/relay-admin/sessions${query}`),
  // 要等 Relay 有了结果才应答：对方的 Agent 照做了，或者 5 秒到了、Relay 关闭了整条中转。
  relayAdminCloseSession: (id: string) => call<RelayAdminOpResult>('POST', `/relay-admin/sessions/${encodeURIComponent(id)}/close`),
  relayAdminUserOp: (target: string, op: 'kick' | 'disable' | 'enable') =>
    call<RelayAdminOpResult>('POST', `/relay-admin/users/${encodeURIComponent(target)}/${op}`),
  // 这个浏览器能打开的终端：本机的，以及在线并且允许了的其他 Agent。
  terminals: (refresh = false) =>
    call<{ local: boolean; remotes: RemoteTerminal[] }>('GET', `/terminals${refresh ? '?refresh=1' : ''}`),
  openRemoteSession: (node: string, cols: number, rows: number) =>
    call<{ session: SessionInfo }>('POST', '/sessions', { kind: 'remote', node, cols, rows }),
  openLocalSession: (cols: number, rows: number) =>
    call<{ session: SessionInfo }>('POST', '/sessions', { kind: 'local', cols, rows }),
  closeSession: (id: string) => call('DELETE', `/sessions/${id}`),
  // 另一台 Agent 上正在运行的终端会话。attachedAs 是其中已经在本机接入着的：对方的会话 ID 到本机的会话 ID。
  nodeSessions: (node: string) =>
    call<{ node: string; name: string; sessions: PeerSession[]; attachedAs: Record<string, string> }>('GET', `/nodes/${node}/sessions`),
  // 接入其中一个。已经接入着时返回已有的那个，existing 为真。
  openPeerSession: (node: string, session: string, cols: number, rows: number) =>
    call<{ session: SessionInfo; existing?: boolean }>('POST', '/sessions', { kind: 'peer', node, session, cols, rows }),
  // 结束对方的会话。和关闭本机接入的标签不是一回事。
  endNodeSession: (node: string, session: string) => call('DELETE', `/nodes/${node}/sessions/${session}`),
  // 打开一条资产上的文件。连接过程和打开终端一样（选路、首次确认指纹），得到的是 kind 为 files 的会话。
  openFiles: (assetId: string, acceptHostKey?: string, path?: string) =>
    call<{ session: SessionInfo; warning?: string; steps?: ConnectStep[] }>('POST', '/files', { assetId, acceptHostKey, path }),
  // Agent 所在机器的磁盘。权限跟着"本机终端"的开关。
  openLocalFiles: () => call<{ session: SessionInfo }>('POST', '/files', { local: true }),
  // 本账号另一台 Agent 所在机器的磁盘。那台机器要自己打开"允许其他 Agent 打开本机终端"。
  openNodeFiles: (node: string) => call<{ session: SessionInfo }>('POST', '/files', { node }),
  settings: () => call<Settings>('GET', '/settings'),
  saveSettings: (s: Partial<Settings>) => call<Settings>('PUT', '/settings', s),
  // 更新任务在 Agent 后台执行：下面三个只是开始或取消，进度和日志用 update(after) 取，
  // after 是已经拿到的最后一条日志的序号。
  update: (after = 0) => call<UpdateInfo>('GET', `/update?after=${after}`),
  checkUpdate: () => call<UpdateInfo>('POST', '/update/check'),
  applyUpdate: () => call<UpdateInfo>('POST', '/update/apply'),
  cancelUpdate: () => call<UpdateInfo>('POST', '/update/cancel'),
}

// client 是这个浏览器标签页的标识（见 control.ts），Agent 用它让重新连上来的页面沿用原来的角色。
export function streamURL(sessionId: string, client = ''): string {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${proto}//${location.host}/api/v1/sessions/${sessionId}/stream${client ? `?client=${encodeURIComponent(client)}` : ''}`
}

// 一个文件会话上的操作。slot 是哪一栏：现在只有 0（那条资产）。接口见 docs/接口与协议.md 第 10 节。
export function fileApi(sessionId: string, slot = 0) {
  const base = `/files/${sessionId}/slots/${slot}`
  const q = (path: string) => `?path=${encodeURIComponent(path)}`
  return {
    // path 为空时列主目录。
    list: (path = '') => call<FileList>('GET', `${base}/list${q(path)}`),
    stat: (path: string) => call<{ path: string; entry: FileEntry }>('GET', `${base}/stat${q(path)}`),
    usage: (path: string) => call<{ total: number; free: number }>('GET', `${base}/usage${q(path)}`),
    mkdir: (path: string) => call<{ path: string }>('POST', `${base}/mkdir`, { path }),
    rename: (from: string, to: string, overwrite = false) => call<{ path: string }>('POST', `${base}/rename`, { from, to, overwrite }),
    remove: (path: string, recursive: boolean) => call('POST', `${base}/remove`, { path, recursive }),
    chmod: (path: string, mode: number) => call('POST', `${base}/chmod`, { path, mode }),
    chown: (path: string, uid: number, gid: number) => call('POST', `${base}/chown`, { path, uid, gid }),
    // 这个文件传到哪了：exists 是正式的文件在不在，partSize 是可以从哪接着传，done 是这个任务里它已经传完了。
    // 续传的位置由任务记着，来源的大小或修改时间变了就是 0。
    uploadProbe: (path: string, job: string, size: number, mtime: number) =>
      call<{ path: string; partSize: number; exists: boolean; isDir?: boolean; size?: number; mtime?: number; done?: boolean }>(
        'GET',
        `${base}/upload${q(path)}&job=${job}&size=${size}&mtime=${Math.round(mtime)}`,
      ),
    downloadURL: (path: string) => `/api/v1${base}/download${q(path)}`,
    // 把几个文件或目录打成一个 zip 下载。
    archiveURL: (paths: string[], name: string) =>
      `/api/v1${base}/archive?${paths.map((p) => 'path=' + encodeURIComponent(p)).join('&')}&name=${encodeURIComponent(name)}`,
    // 给一个路径找个还没被占用的名字：a.txt → a (1).txt。
    freeName: (path: string) => call<{ path: string }>('GET', `${base}/freename${q(path)}`),
    jobs: () => call<{ jobs: FileJob[] }>('GET', `/files/${sessionId}/jobs`),
    createJob: (job: { kind: 'copy' | 'upload'; name?: string; from?: string; sources?: string[]; dest: string; policy?: string; filesTotal?: number; bytesTotal?: number }) =>
      call<{ job: FileJob }>('POST', `/files/${sessionId}/jobs`, job),
    jobAction: (id: string, a: JobAction) => call<{ job: FileJob }>('PATCH', `/files/${sessionId}/jobs/${id}`, a),
    removeJob: (id: string) => call('DELETE', `/files/${sessionId}/jobs/${id}`),
    // 上传文件的一段。用 XMLHttpRequest 是为了拿到发送进度；abort 之后以 FILE_CANCELED 结束。
    uploadChunk(
      path: string,
      chunk: Blob,
      offset: number,
      total: number,
      opts: { job: string; mtime?: number; overwrite?: boolean; onProgress?: (sent: number) => void; signal?: AbortSignal },
    ): Promise<{ path: string; size: number; done: boolean }> {
      return new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest()
        let url = `/api/v1${base}/upload${q(path)}&offset=${offset}&total=${total}`
        if (opts.mtime) url += `&mtime=${Math.round(opts.mtime)}`
        if (opts.overwrite) url += '&overwrite=1'
        url += `&job=${opts.job}`
        xhr.open('PUT', url)
        xhr.setRequestHeader('Content-Type', 'application/octet-stream')
        xhr.upload.onprogress = (ev) => opts.onProgress?.(ev.loaded)
        xhr.onerror = () => reject(new ApiError(0, { code: 'AGENT_UNREACHABLE', message: '连不上 Agent，它可能已退出或正在重启' }))
        xhr.onabort = () => reject(new ApiError(0, { code: 'FILE_CANCELED', message: '已取消' }))
        xhr.onload = () => {
          let data: Record<string, unknown> = {}
          try {
            data = JSON.parse(xhr.responseText)
          } catch {
            /* 没有响应体 */
          }
          if (xhr.status >= 200 && xhr.status < 300) resolve(data as { path: string; size: number; done: boolean })
          else reject(new ApiError(xhr.status, data))
        }
        if (opts.signal?.aborted) return void reject(new ApiError(0, { code: 'FILE_CANCELED', message: '已取消' }))
        opts.signal?.addEventListener('abort', () => xhr.abort(), { once: true })
        xhr.send(chunk)
      })
    },
  }
}
