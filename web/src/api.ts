// Agent 本地接口的封装。接口约定见 docs/接口与协议.md 第 3 节。

export interface UpdateInfo {
  current: string
  latest?: string
  available: boolean
  staged: boolean
  checkedAt?: string
  error?: string
  rolledBack?: string
}

export interface Status {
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
  path: string
  cols: number
  rows: number
  createdAt: string
  attached: number
  exited: boolean
  exitCode: number
  exitError?: string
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
  openSession: (assetId: string, cols: number, rows: number, acceptHostKey?: string) =>
    call<{ session: SessionInfo; warning?: string }>('POST', '/sessions', { assetId, cols, rows, acceptHostKey }),
  closeSession: (id: string) => call('DELETE', `/sessions/${id}`),
  settings: () => call<Settings>('GET', '/settings'),
  saveSettings: (s: Partial<Settings>) => call<Settings>('PUT', '/settings', s),
  checkUpdate: () => call<UpdateInfo>('POST', '/update/check'),
  applyUpdate: () => call('POST', '/update/apply'),
}

export function streamURL(sessionId: string): string {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${proto}//${location.host}/api/v1/sessions/${sessionId}/stream`
}
