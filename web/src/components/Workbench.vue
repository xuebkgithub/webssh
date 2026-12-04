<script setup lang="ts">
import { computed, h, nextTick, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch, type Component, type Ref } from 'vue'
import { NButton, NDropdown, NInput, NModal, NScrollbar, useMessage, type DropdownOption, type InputInst } from 'naive-ui'
import {
  ChevronRight,
  CircleArrowUp,
  CircleCheck,
  CircleX,
  FolderPlus,
  LoaderCircle,
  Lock,
  PanelLeft,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  Search,
  Server,
  Settings,
  SquareTerminal,
  Trash,
  X,
} from '@lucide/vue'
import { api, ApiError, type Asset, type ConnectStep, type Folder, type NodeInfo, type PathChoice, type RemoteTerminal, type Status } from '../api'
import { useConfirm } from '../ui'
import { noticeUpdate, resetUpdate, setUpdateAuthLost, updateOffline, updateTask } from '../updateTask'
import AppLogo from './AppLogo.vue'
import AssetDialog from './AssetDialog.vue'
import IconBtn from './IconBtn.vue'
import LoginForm from './LoginForm.vue'
import SettingsDialog, { type SettingsSection } from './SettingsDialog.vue'
import TerminalPane, { type PaneState } from './TerminalPane.vue'

const props = defineProps<{ status: Status; unreachable: boolean }>()
const emit = defineEmits<{ refresh: [] }>()
const message = useMessage()
const confirm = useConfirm()

interface Tab {
  id: string
  assetId: string
  title: string
  path: string
  pathName: string
  transport: string
  via: string
  state: PaneState
  detail: string
  // kind：空是 SSH 资产，local 是本机终端，remote 是另一台 Agent 的终端（path 是它的节点 ID）。
  kind?: string
  // 自动重连：已经连续试了几次、正在等的定时器、显示在横幅上的说明、这个会话是何时连上的。
  retries?: number
  retryTimer?: number
  autoNote?: string
  openedAt?: number
}

const assets = ref<Asset[]>([])
const folders = ref<Folder[]>([])
const unreadable = ref(0)
const search = ref('')
const collapsed = reactive(new Set<string>())
const tabs = ref<Tab[]>([])
const activeTab = ref('')
const panes = new Map<string, InstanceType<typeof TerminalPane>>()
const connecting = ref('') // 正在连接的资产 ID
const syncing = ref(false)
const stage = ref<HTMLElement>()

const editing = ref<Asset | null | undefined>(undefined) // undefined 关闭，null 新建
// 设置对话框：null 为关闭，否则是打开时显示的分类。
const settingsSection = ref<SettingsSection | null>(null)
const nodes = ref<NodeInfo[]>([])
const hostKeyPrompt = ref<{
  asset: Asset
  fingerprint: string
  path: string
  pathName: string
  choices: PathChoice[]
} | null>(null)
const failure = ref<{ asset: Asset; code: string; message: string; steps: ConnectStep[] } | null>(null)

// 对话框关闭时有一小段退场动效，这期间内容还要画着，所以留住最后一次的值。
function sticky<T>(src: Ref<T | null>) {
  const last = shallowRef(src.value) as Ref<T | null>
  watch(src, (v) => v && (last.value = v), { flush: 'sync' })
  return last
}
const hostKeyView = sticky(hostKeyPrompt)
// 首次连接时，看到的指纹和当前这条路径不一样的其他路径。
const otherHosts = computed(() => {
  const p = hostKeyView.value
  if (!p) return []
  return p.choices.filter((c) => c.path !== p.path && c.fingerprint && c.fingerprint !== p.fingerprint)
})
const failureView = sticky(failure)

// ---- 侧栏：宽屏可折叠、可拖拽调宽；窄屏变成盖在终端上的抽屉 ----

const SIDE_MIN = 220
const SIDE_MAX = 480
const SIDE_DEFAULT = 280

function readStore(key: string) {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}
function writeStore(key: string, value: string) {
  try {
    localStorage.setItem(key, value)
  } catch {
    /* 存不下就只在本次打开期间生效 */
  }
}

const narrowQuery = window.matchMedia('(max-width: 720px)')
const narrow = ref(narrowQuery.matches)
const onNarrow = (e: MediaQueryListEvent) => (narrow.value = e.matches)
narrowQuery.addEventListener('change', onNarrow)
onBeforeUnmount(() => narrowQuery.removeEventListener('change', onNarrow))

const storedWidth = Number(readStore('webssh.sideWidth'))
const sideWidth = ref(storedWidth >= SIDE_MIN && storedWidth <= SIDE_MAX ? storedWidth : SIDE_DEFAULT)
const sideOpen = ref(readStore('webssh.sideOpen') !== '0')
const drawerOpen = ref(true)
const dragging = ref(false)
const sideVisible = computed(() => (narrow.value ? drawerOpen.value : sideOpen.value))

function toggleSide() {
  if (narrow.value) drawerOpen.value = !drawerOpen.value
  else {
    sideOpen.value = !sideOpen.value
    writeStore('webssh.sideOpen', sideOpen.value ? '1' : '0')
  }
}

function startResize(ev: PointerEvent) {
  const handle = ev.currentTarget as HTMLElement
  handle.setPointerCapture(ev.pointerId)
  dragging.value = true
  const move = (e: PointerEvent) => {
    sideWidth.value = Math.min(SIDE_MAX, Math.max(SIDE_MIN, Math.round(e.clientX)))
  }
  const stop = () => {
    dragging.value = false
    handle.removeEventListener('pointermove', move)
    handle.removeEventListener('pointerup', stop)
    handle.removeEventListener('pointercancel', stop)
    writeStore('webssh.sideWidth', String(sideWidth.value))
  }
  handle.addEventListener('pointermove', move)
  handle.addEventListener('pointerup', stop)
  handle.addEventListener('pointercancel', stop)
}

function resetWidth() {
  sideWidth.value = SIDE_DEFAULT
  writeStore('webssh.sideWidth', String(SIDE_DEFAULT))
}

// ---- 右键菜单 ----

interface MenuItem {
  key: string
  label: string
  icon: Component
  action: () => void
  disabled?: boolean
  danger?: boolean
}
const menu = reactive({ show: false, x: 0, y: 0 })
const menuOptions = shallowRef<DropdownOption[]>([])
let menuActions: Record<string, () => void> = {}

function openMenu(ev: MouseEvent, items: MenuItem[]) {
  ev.preventDefault()
  menu.show = false
  menuActions = Object.fromEntries(items.map((i) => [i.key, i.action]))
  menuOptions.value = items.map((i) => ({
    key: i.key,
    label: i.label,
    disabled: i.disabled,
    icon: () => h(i.icon, { size: 14 }),
    props: i.danger && !i.disabled ? { style: 'color: var(--danger)' } : undefined,
  }))
  nextTick(() => {
    menu.x = ev.clientX
    menu.y = ev.clientY
    menu.show = true
  })
}

function onMenuSelect(key: string) {
  menu.show = false
  menuActions[key]?.()
}

function assetMenu(ev: MouseEvent, a: Asset) {
  openMenu(ev, [
    { key: 'connect', label: '连接', icon: Play, action: () => connect(a), disabled: !!connecting.value },
    { key: 'edit', label: '编辑', icon: Pencil, action: () => (editing.value = a) },
    { key: 'delete', label: '删除', icon: Trash, action: () => removeAsset(a), disabled: !props.status.online, danger: true },
  ])
}

function groupMenu(ev: MouseEvent, g: { id: string; name: string }) {
  if (!g.id) return
  const off = !props.status.online
  openMenu(ev, [
    { key: 'rename', label: '重命名', icon: Pencil, action: () => renameFolder(g.id, g.name), disabled: off },
    { key: 'delete', label: '删除分组', icon: Trash, action: () => removeFolder(g.id, g.name), disabled: off, danger: true },
  ])
}

// ---- 更新任务 ----

// 任务在 Agent 后台执行。设置对话框关着的时候（最小化），进度显示在状态栏，点一下回到更新页面。
watch(() => props.status.update, noticeUpdate, { immediate: true })
setUpdateAuthLost(() => emit('refresh'))
onBeforeUnmount(() => {
  setUpdateAuthLost(null)
  resetUpdate()
})

const SEEN_KEY = 'webssh.updateTaskSeen'
const seenTask = ref(readStore(SEEN_KEY) ?? '')
// 安装任务的结果要让用户看到一次：之后打开过设置就算看过。
watch([settingsSection, () => updateTask.value?.id, () => updateTask.value?.state], () => {
  const t = updateTask.value
  if (settingsSection.value && t && t.state !== 'running' && seenTask.value !== t.id) {
    seenTask.value = t.id
    writeStore(SEEN_KEY, t.id)
  }
})

const taskChip = computed<{ text: string; cls: string; busy: boolean; title: string } | null>(() => {
  const t = updateTask.value
  if (!t) return null
  if (t.state === 'running') {
    const title = '更新任务在后台执行，点击查看进度和日志'
    if (updateOffline.value) return { text: 'Agent 正在重启…', cls: 'upd', busy: true, title }
    if (t.percent !== undefined) return { text: `正在下载 ${t.to ?? ''} ${Math.floor(t.percent)}%`, cls: 'upd', busy: true, title }
    return { text: t.kind === 'install' ? `正在安装 ${t.to ?? ''}` : '正在检查更新', cls: 'upd', busy: true, title }
  }
  if (t.kind !== 'install' || seenTask.value === t.id) return null
  if (t.state === 'succeeded') return { text: `已更新到 ${t.to}`, cls: 'ok', busy: false, title: '点击查看日志' }
  if (t.state === 'failed') return { text: '更新失败', cls: 'bad', busy: false, title: t.error ?? '' }
  return null
})

// ---- 数据 ----

function report(e: unknown) {
  const err = e as ApiError
  if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
  else message.error(err.message, { duration: 0, closable: true })
}

async function load() {
  if (!props.status.unlocked) return
  try {
    const [a, f] = await Promise.all([api.assets(), api.folders()])
    assets.value = a.assets
    unreadable.value = a.unreadable
    folders.value = f.folders
  } catch (e) {
    report(e)
  }
  loadNodes()
}

// 节点名单只用来显示名称和在线状态，取不到不影响别的功能。
async function loadNodes() {
  if (!props.status.unlocked) return
  try {
    nodes.value = (await api.nodes()).nodes
  } catch {
    /* 忽略 */
  }
}

async function loadSessions() {
  try {
    const { sessions } = await api.sessions()
    for (const s of sessions) {
      if (!tabs.value.some((t) => t.id === s.id)) {
        tabs.value.push({
          id: s.id,
          assetId: s.assetId ?? '',
          kind: s.kind ?? '',
          title: s.title,
          path: s.path,
          pathName: s.pathName ?? '',
          transport: s.transport ?? '',
          via: s.via ?? '',
          state: 'connecting',
          detail: '',
        })
      }
    }
    if (!activeTab.value && tabs.value.length) activeTab.value = tabs.value[0].id
  } catch (e) {
    report(e)
  }
}

// 经 Tailscale 的会话，Agent 之间的路径会变（刚连上常是 DERP，随后升级为直连），定时刷新标签上的显示。
async function refreshVia() {
  if (!tabs.value.some((t) => t.transport === 'tailscale' && t.state !== 'exited')) return
  try {
    const { sessions } = await api.sessions()
    for (const s of sessions) {
      const t = tabs.value.find((t) => t.id === s.id)
      if (t) t.via = s.via ?? ''
    }
  } catch {
    /* 只影响显示，忽略 */
  }
}
let viaTimer = 0

let lateLoads: number[] = []
onMounted(() => {
  load()
  loadSessions()
  // Agent 刚重启时，上次留下的会话进程要几秒才连回来，晚一点再取两次。
  lateLoads = [2500, 6000].map((ms) => window.setTimeout(loadSessions, ms))
  loadTerminals()
  terminalsTimer = window.setInterval(loadTerminals, 60_000)
  viaTimer = window.setInterval(refreshVia, 5000)
})
onBeforeUnmount(() => {
  window.clearInterval(viaTimer)
  window.clearInterval(terminalsTimer)
  lateLoads.forEach((t) => window.clearTimeout(t))
  tabs.value.forEach(cancelAuto)
})
// 解锁后（包括自动锁定后重新输入主密码）重新拉取资产。
watch(() => props.status.unlocked, (on) => on && load())
watch(() => props.status.unlocked, () => loadTerminals())
watch(() => props.status.lastSync, () => load())

const groups = computed(() => {
  const q = search.value.trim().toLowerCase()
  const match = (a: Asset) =>
    !q || [a.name, a.host, a.username, a.notes].some((s) => s.toLowerCase().includes(q))
  const byFolder = new Map<string, Asset[]>()
  for (const a of assets.value) {
    if (!match(a)) continue
    const key = folders.value.some((f) => f.id === a.folderId) ? a.folderId : ''
    byFolder.set(key, [...(byFolder.get(key) ?? []), a])
  }
  const out = folders.value
    .map((f) => ({ id: f.id, name: f.name, assets: byFolder.get(f.id) ?? [] }))
    .filter((g) => !q || g.assets.length)
  const loose = byFolder.get('') ?? []
  if (loose.length || !out.length) out.push({ id: '', name: '未分组', assets: loose })
  return out
})

function toggle(id: string) {
  if (collapsed.has(id)) collapsed.delete(id)
  else collapsed.add(id)
}

// 终端还没创建时先按显示区域估一个尺寸，附着后会按实际大小再调一次。
function estimateSize() {
  const el = stage.value
  if (!el || !el.clientWidth) return { cols: 120, rows: 32 }
  return {
    cols: Math.max(40, Math.floor((el.clientWidth - 16) / 7.85)),
    rows: Math.max(10, Math.floor((el.clientHeight - 8) / 17)),
  }
}

async function connect(asset: Asset, acceptHostKey?: string, path?: string) {
  if (connecting.value) return
  connecting.value = asset.id
  failure.value = null
  try {
    const { cols, rows } = estimateSize()
    const { session, warning } = await api.openSession(asset.id, cols, rows, acceptHostKey, path)
    tabs.value.push({
      id: session.id,
      assetId: asset.id,
      title: session.title,
      path: session.path,
      pathName: session.pathName ?? '',
      transport: session.transport ?? '',
      via: session.via ?? '',
      state: 'connecting',
      detail: '',
    })
    activeTab.value = session.id
    // 隧道刚建好，稍等一下就能拿到实际路径。
    if (session.transport === 'tailscale') window.setTimeout(refreshVia, 1500)
    if (warning) message.warning(warning, { duration: 8000, closable: true })
    if (narrow.value) drawerOpen.value = false
    // 主机公钥或自动找到的出口节点可能刚写回条目。
    if (acceptHostKey || (session.path !== 'direct' && !asset.exitNode)) load()
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'HOST_KEY_UNKNOWN') {
      hostKeyPrompt.value = {
        asset,
        fingerprint: String(err.data.fingerprint),
        path: String(err.data.path ?? 'direct'),
        pathName: String(err.data.pathName ?? '直连'),
        // 改选路径后重新取指纹时，沿用第一次给出的可选路径。
        choices: (err.data.paths as PathChoice[] | undefined) ?? hostKeyPrompt.value?.choices ?? [],
      }
    } else if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') {
      emit('refresh')
    } else {
      hostKeyPrompt.value = null
      failure.value = { asset, code: err.code, message: err.message, steps: (err.data.steps as ConnectStep[] | undefined) ?? [] }
    }
  } finally {
    connecting.value = ''
  }
}

// 打开本机终端：Agent 所在机器自己的 shell，不经过保险库里的资产。
const LOCAL = 'local'
async function connectLocal() {
  if (connecting.value) return
  connecting.value = LOCAL
  failure.value = null
  try {
    const { cols, rows } = estimateSize()
    const { session } = await api.openLocalSession(cols, rows)
    tabs.value.push({ id: session.id, assetId: '', title: session.title, path: session.path, pathName: '', transport: '', via: '', state: 'connecting', detail: '' })
    activeTab.value = session.id
    if (narrow.value) drawerOpen.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED' || err.code === 'LOCAL_SHELL_DISABLED') emit('refresh')
    if (err.code !== 'UNAUTHORIZED' && err.code !== 'VAULT_LOCKED') message.error(err.message, { duration: 6000 })
  } finally {
    connecting.value = ''
  }
}

// 其他 Agent 的终端：在线并且在自己那边打开了开关的才列出来。
const remotes = ref<RemoteTerminal[]>([])
let terminalsTimer = 0
async function loadTerminals(refresh = false) {
  if (!props.status.unlocked) return void (remotes.value = [])
  try {
    remotes.value = (await api.terminals(refresh)).remotes
  } catch {
    /* 下一轮再试 */
  }
}

async function connectRemote(node: string) {
  if (connecting.value) return
  connecting.value = 'remote:' + node
  failure.value = null
  try {
    const { cols, rows } = estimateSize()
    const { session } = await api.openRemoteSession(node, cols, rows)
    tabs.value.push({ id: session.id, assetId: '', kind: 'remote', title: session.title, path: session.path, pathName: session.pathName ?? '', transport: session.transport ?? '', via: '', state: 'connecting', detail: '' })
    activeTab.value = session.id
    if (session.transport === 'tailscale') window.setTimeout(refreshVia, 1500)
    if (narrow.value) drawerOpen.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
    else message.error(err.message, { duration: 8000, closable: true })
    if (err.code === 'REMOTE_SHELL_DISABLED') loadTerminals(true)
  } finally {
    connecting.value = ''
  }
}

function acceptHostKey() {
  const p = hostKeyPrompt.value
  if (!p) return
  hostKeyPrompt.value = null
  connect(p.asset, p.fingerprint, p.path)
}

// 首次连接时改选路径：按新路径重新取一次指纹，不发送凭据。
function choosePath(path: string) {
  const p = hostKeyPrompt.value
  if (!p || path === p.path) return
  connect(p.asset, undefined, path)
}

function retry() {
  const f = failure.value
  if (f) connect(f.asset)
}

async function closeTab(tab: Tab) {
  if (
    tab.state === 'open' &&
    !(await confirm({ title: `关闭"${tab.title}"？`, content: '这会结束这个 SSH 会话。', confirmText: '关闭会话', danger: true }))
  )
    return
  cancelAuto(tab)
  try {
    await api.closeSession(tab.id)
  } catch {
    /* 会话已不存在 */
  }
  const i = tabs.value.indexOf(tab)
  tabs.value.splice(i, 1)
  panes.delete(tab.id)
  if (activeTab.value === tab.id) activeTab.value = tabs.value[Math.min(i, tabs.value.length - 1)]?.id ?? ''
}

function reconnect(tab: Tab) {
  const asset = assets.value.find((a) => a.id === tab.assetId)
  if (!asset && tab.path !== LOCAL && tab.kind !== 'remote') return void message.error('这条资产已不存在')
  cancelAuto(tab)
  const i = tabs.value.indexOf(tab)
  tabs.value.splice(i, 1)
  api.closeSession(tab.id).catch(() => {})
  if (asset) connect(asset)
  else if (tab.kind === 'remote') connectRemote(tab.path)
  else connectLocal()
}

// ---- 断线自动重连 ----
// 会话因为连接中断而结束（不是远端正常退出）时，自动重新连接同一条资产。
// 重新连上的是一个新的 shell，原来终端里运行的程序不会回来。

const AUTO_MAX = 5
// 这些错误重试也没有用，或者需要用户处理。
const AUTO_STOP = new Set(['UNAUTHORIZED', 'VAULT_LOCKED', 'HOST_KEY_UNKNOWN', 'HOST_KEY_MISMATCH', 'AUTH_FAILED', 'NOT_FOUND', 'LOCAL_SHELL_DISABLED', 'REMOTE_SHELL_DISABLED'])

function cancelAuto(tab: Tab) {
  window.clearTimeout(tab.retryTimer)
  tab.retryTimer = undefined
  tab.autoNote = ''
}

function onPaneState(tab: Tab, state: PaneState, detail: string, abnormal?: boolean) {
  tab.state = state
  tab.detail = detail
  if (state === 'open' && !tab.openedAt) tab.openedAt = Date.now()
  if (state === 'exited' && abnormal) scheduleAuto(tab)
}

function scheduleAuto(tab: Tab) {
  if (tab.retryTimer) return
  // 连上超过一分钟才断的，算一次新的中断，重新计数。
  if (tab.openedAt && Date.now() - tab.openedAt > 60_000) tab.retries = 0
  const n = (tab.retries ?? 0) + 1
  if (n > AUTO_MAX) {
    tab.autoNote = `自动重连 ${AUTO_MAX} 次都没有成功，已停止。`
    return
  }
  if (!props.status.unlocked) {
    tab.autoNote = '保险库已锁定，解锁后可以手动重新连接。'
    return
  }
  tab.retries = n
  const wait = Math.min(1000 * 2 ** (n - 1), 15000)
  tab.autoNote = `${Math.round(wait / 1000)} 秒后自动重新连接（第 ${n}/${AUTO_MAX} 次）…`
  tab.retryTimer = window.setTimeout(() => autoReconnect(tab), wait)
}

async function autoReconnect(tab: Tab) {
  tab.retryTimer = undefined
  const i = tabs.value.indexOf(tab)
  const asset = assets.value.find((a) => a.id === tab.assetId)
  const local = tab.path === LOCAL
  const remote = tab.kind === 'remote'
  if (i < 0 || (!asset && !local && !remote)) return
  tab.autoNote = `正在重新连接（第 ${tab.retries}/${AUTO_MAX} 次）…`
  try {
    const { cols, rows } = estimateSize()
    // 沿用原来的路径：自动重连不该悄悄换一条路。
    const { session } = asset
      ? await api.openSession(asset.id, cols, rows, undefined, tab.path)
      : remote
        ? await api.openRemoteSession(tab.path, cols, rows)
        : await api.openLocalSession(cols, rows)
    const at = tabs.value.indexOf(tab)
    if (at < 0) {
      // 等待期间用户关掉了这个标签。
      api.closeSession(session.id).catch(() => {})
      return
    }
    const fresh: Tab = {
      id: session.id,
      assetId: asset?.id ?? '',
      kind: session.kind ?? '',
      title: session.title,
      path: session.path,
      pathName: session.pathName ?? '',
      transport: session.transport ?? '',
      via: session.via ?? '',
      state: 'connecting',
      detail: '',
      retries: tab.retries,
    }
    tabs.value.splice(at, 1, fresh)
    panes.delete(tab.id)
    if (activeTab.value === tab.id) activeTab.value = fresh.id
    api.closeSession(tab.id).catch(() => {})
    message.info(`"${fresh.title}" 的连接中断过，已重新连接。这是一个新的终端。`, { duration: 6000 })
  } catch (e) {
    const err = e as ApiError
    if (tabs.value.indexOf(tab) < 0) return
    if (AUTO_STOP.has(err.code)) {
      tab.autoNote = `自动重连已停止：${err.message}`
      if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
      return
    }
    scheduleAuto(tab)
  }
}

function pathLabel(t: Tab) {
  if (t.path === LOCAL) return '本机'
  if (t.kind === 'remote' && t.transport === 'relay') return '远程 · Relay'
  if (t.kind === 'remote' && t.transport !== 'tailscale') return '远程'
  if (t.path === 'direct') return '直连'
  const name = `经 ${t.pathName || nodes.value.find((n) => n.id === t.path)?.name || t.path}`
  if (t.transport === 'relay') return `${name} · Relay`
  if (t.transport !== 'tailscale') return name
  if (t.via === 'p2p') return `${name} · P2P`
  if (t.via === 'peer-relay') return `${name} · 节点中继`
  if (t.via.startsWith('derp:')) return `${name} · DERP(${t.via.slice(5)})`
  return name
}

function pathTitle(t: Tab) {
  if (t.transport !== 'tailscale') return ''
  if (t.via === 'p2p') return '两台 Agent 之间是点对点连接'
  if (t.via.startsWith('derp:')) return '两台 Agent 之间经 Tailscale 的中继服务器转发，延迟会高一些'
  if (t.via === 'peer-relay') return '两台 Agent 之间经 tailnet 里的另一台设备转发'
  return ''
}

const relayHint = computed(() => {
  const r = props.status.relay
  if (!r) return null
  if (r.transport === 'tailscale') {
    const tn = r.tailnet
    if (tn.state === 'needsLogin') return { cls: 'warn', text: 'Tailscale 等待登录', title: tn.error ?? '' }
    if (tn.state === 'starting') return { cls: '', text: 'Tailscale 连接中', title: tn.error ?? '' }
    if (r.exit?.needsReenroll) return { cls: 'warn', text: '本机出口需重新登记', title: '' }
    if (r.exit && !r.exit.connected) return { cls: 'warn', text: '本机出口未上线', title: r.exit.error ?? '' }
    if (tn.state === 'off') return null
    const exit = r.exit ? ` · 本机出口在线${r.exit.tunnels ? `（${r.exit.tunnels} 条隧道）` : ''}` : ''
    return { cls: 'ok', text: `Tailscale 已加入${exit}`, title: `${tn.name ?? ''} ${tn.addr ?? ''}`.trim() }
  }
  if (!r.configured) return null
  if (!r.connected) return { cls: 'warn', text: 'Relay 连不上', title: r.error ?? '' }
  if (r.exit?.needsReenroll) return { cls: 'warn', text: '本机出口需重新登记', title: '' }
  if (r.exit && !r.exit.connected) return { cls: 'warn', text: '本机出口未上线', title: r.exit.error ?? '' }
  const exit = r.exit ? ` · 本机出口在线${r.exit.tunnels ? `（${r.exit.tunnels} 条隧道）` : ''}` : ''
  return { cls: 'ok', text: `Relay 已连通${exit}`, title: `在线节点 ${r.nodesOnline ?? 0} 个` }
})

async function sync() {
  syncing.value = true
  try {
    await api.sync()
    await load()
    emit('refresh')
  } catch (e) {
    report(e)
  } finally {
    syncing.value = false
  }
}

async function lock() {
  if (!(await confirm({ title: '锁定保险库？', content: '锁定后所有浏览器都需要重新输入主密码。已打开的 SSH 会话会保留。', confirmText: '锁定' }))) return
  await api.lock().catch(() => {})
  emit('refresh')
}

// 新建分组和改名共用一个输入框对话框。id 为空表示新建。
const folderDlg = reactive({ show: false, id: '', name: '', original: '', busy: false })
const folderInput = ref<InputInst>()
function focusFolderInput() {
  folderInput.value?.focus()
  folderInput.value?.select()
}

// 对话框打开后把焦点放到该放的地方：输入框，或者不会造成后果的那个按钮。
const hostKeyCancel = ref<{ $el: HTMLElement }>()
const failureOk = ref<{ $el: HTMLElement }>()

function addFolder() {
  Object.assign(folderDlg, { show: true, id: '', name: '', original: '' })
}

function renameFolder(id: string, current: string) {
  Object.assign(folderDlg, { show: true, id, name: current, original: current })
}

async function submitFolder() {
  const name = folderDlg.name.trim()
  if (!name || folderDlg.busy) return
  if (folderDlg.id && name === folderDlg.original) {
    folderDlg.show = false
    return
  }
  folderDlg.busy = true
  try {
    if (folderDlg.id) await api.renameFolder(folderDlg.id, name)
    else await api.createFolder(name)
    folderDlg.show = false
    await load()
  } catch (e) {
    report(e)
  } finally {
    folderDlg.busy = false
  }
}

async function removeFolder(id: string, name: string) {
  if (!(await confirm({ title: `删除分组"${name}"？`, content: '其中的资产会变为未分组。', confirmText: '删除', danger: true }))) return
  try {
    await api.deleteFolder(id)
    await load()
  } catch (e) {
    report(e)
  }
}

async function removeAsset(a: Asset) {
  if (!(await confirm({ title: `删除"${a.name}"？`, content: '条目会移入 Vaultwarden 的回收站。', confirmText: '删除', danger: true }))) return
  try {
    await api.deleteAsset(a.id)
    await load()
  } catch (e) {
    report(e)
  }
}

function onSaved() {
  editing.value = undefined
  load()
}

const lastSync = computed(() => {
  if (!props.status.lastSync) return '尚未同步'
  return new Date(props.status.lastSync).toLocaleTimeString()
})

// 有会话在跑的资产，在列表里点亮。
const liveAssets = computed(() => new Set(tabs.value.filter((t) => t.state === 'open').map((t) => t.assetId)))
const liveRemotes = computed(() => new Set(tabs.value.filter((t) => t.state === 'open' && t.kind === 'remote').map((t) => t.path)))
const localLive = computed(() => tabs.value.some((t) => t.state === 'open' && t.path === LOCAL))
</script>

<template>
  <div class="bench" :class="{ closed: !sideVisible, narrow, dragging }" :style="{ '--side-w': sideWidth + 'px' }">
    <div v-if="narrow && sideVisible" class="scrim" @click="drawerOpen = false" />
    <aside class="side" :inert="!sideVisible">
      <div class="side-inner">
        <header>
          <AppLogo :size="22" />
          <strong>WebSSH</strong>
          <span class="spacer" />
          <IconBtn label="从 Vaultwarden 同步" :disabled="syncing || !status.unlocked" @click="sync">
            <RefreshCw :size="16" :class="{ spin: syncing }" />
          </IconBtn>
          <IconBtn label="设置" @click="settingsSection = 'appearance'"><Settings :size="16" /></IconBtn>
          <IconBtn label="锁定保险库" @click="lock"><Lock :size="16" /></IconBtn>
        </header>
        <div class="tools">
          <NInput v-model:value="search" size="small" round clearable placeholder="搜索名称、地址、用户名">
            <template #prefix><Search :size="14" /></template>
          </NInput>
          <IconBtn label="新建资产" accent :disabled="!status.unlocked" @click="editing = null"><Plus :size="16" /></IconBtn>
        </div>
        <NScrollbar class="tree">
          <nav>
            <section v-if="(status.localShell || remotes.length) && !search">
              <div class="group fixed"><span class="gname">终端</span></div>
              <ul>
                <li v-if="status.localShell" :class="{ busy: connecting === LOCAL }" tabindex="0" @dblclick="connectLocal()" @keydown.enter.self="connectLocal()">
                  <span class="avatar" :class="{ live: localLive }">
                    <LoaderCircle v-if="connecting === LOCAL" :size="15" class="spin" />
                    <SquareTerminal v-else :size="15" />
                  </span>
                  <div class="meta">
                    <div class="name">本机终端</div>
                    <div class="addr">Agent 所在机器的 shell</div>
                  </div>
                  <span class="row-actions" @dblclick.stop>
                    <IconBtn label="打开" small :disabled="!!connecting" @click="connectLocal()"><Play :size="13" /></IconBtn>
                  </span>
                </li>
                <li
                  v-for="r in remotes"
                  :key="r.node"
                  :class="{ busy: connecting === 'remote:' + r.node }"
                  tabindex="0"
                  @dblclick="connectRemote(r.node)"
                  @keydown.enter.self="connectRemote(r.node)"
                >
                  <span class="avatar" :class="{ live: liveRemotes.has(r.node) }">
                    <LoaderCircle v-if="connecting === 'remote:' + r.node" :size="15" class="spin" />
                    <SquareTerminal v-else :size="15" />
                  </span>
                  <div class="meta">
                    <div class="name">{{ r.name }}</div>
                    <div class="addr">另一台 Agent 所在机器的 shell</div>
                  </div>
                  <span class="row-actions" @dblclick.stop>
                    <IconBtn label="打开" small :disabled="!!connecting" @click="connectRemote(r.node)"><Play :size="13" /></IconBtn>
                  </span>
                </li>
              </ul>
            </section>
            <section v-for="g in groups" :key="g.id">
              <div
                class="group"
                role="button"
                tabindex="0"
                :aria-expanded="!collapsed.has(g.id)"
                @click="toggle(g.id)"
                @keydown.enter.self="toggle(g.id)"
                @contextmenu="groupMenu($event, g)"
              >
                <ChevronRight :size="14" class="caret" :class="{ open: !collapsed.has(g.id) }" />
                <span class="gname">{{ g.name }}</span>
                <span class="count">{{ g.assets.length }}</span>
                <span v-if="g.id" class="row-actions" @click.stop>
                  <IconBtn label="重命名" small :disabled="!status.online" @click="renameFolder(g.id, g.name)"><Pencil :size="13" /></IconBtn>
                  <IconBtn label="删除分组" small danger :disabled="!status.online" @click="removeFolder(g.id, g.name)">
                    <Trash :size="13" />
                  </IconBtn>
                </span>
              </div>
              <ul v-if="!collapsed.has(g.id)">
                <li
                  v-for="a in g.assets"
                  :key="a.id"
                  :class="{ busy: connecting === a.id }"
                  tabindex="0"
                  @dblclick="connect(a)"
                  @keydown.enter.self="connect(a)"
                  @contextmenu="assetMenu($event, a)"
                >
                  <span class="avatar" :class="{ live: liveAssets.has(a.id) }">
                    <LoaderCircle v-if="connecting === a.id" :size="15" class="spin" />
                    <Server v-else :size="15" />
                  </span>
                  <div class="meta">
                    <div class="name">{{ a.name }}</div>
                    <div class="addr">{{ a.username }}@{{ a.host }}<template v-if="a.port !== 22">:{{ a.port }}</template></div>
                  </div>
                  <span class="row-actions" @dblclick.stop>
                    <IconBtn label="编辑" small @click="editing = a"><Pencil :size="13" /></IconBtn>
                    <IconBtn label="连接" small :disabled="!!connecting" @click="connect(a)"><Play :size="13" /></IconBtn>
                  </span>
                </li>
                <li v-if="!g.assets.length" class="empty">{{ search ? '没有匹配的资产' : '还没有资产' }}</li>
              </ul>
            </section>
            <p v-if="unreadable" class="callout warn pad">有 {{ unreadable }} 条保险库条目无法读取（加密格式不受支持或密文损坏）。</p>
          </nav>
        </NScrollbar>
        <div class="side-foot">
          <button class="add-group" :disabled="!status.unlocked || !status.online" @click="addFolder">
            <FolderPlus :size="15" />
            新建分组
          </button>
        </div>
      </div>
      <div v-if="!narrow" class="resizer" title="拖拽调整宽度，双击复位" @pointerdown.prevent="startResize" @dblclick="resetWidth" />
    </aside>

    <main class="main">
      <div class="topbar">
        <IconBtn :label="sideVisible ? '收起侧栏' : '展开侧栏'" @click="toggleSide"><PanelLeft :size="16" /></IconBtn>
        <div class="tabs" role="tablist">
          <div
            v-for="t in tabs"
            :key="t.id"
            class="tab"
            role="tab"
            tabindex="0"
            :class="{ active: t.id === activeTab }"
            :aria-selected="t.id === activeTab"
            :title="t.detail"
            @click="activeTab = t.id"
            @keydown.enter.self="activeTab = t.id"
            @auxclick.middle="closeTab(t)"
          >
            <span class="dot" :class="{ ok: t.state === 'open', warn: t.state === 'connecting', bad: t.state === 'exited' || t.state === 'lost' }" />
            <span class="title">{{ t.title }}</span>
            <span class="path" :class="{ relay: t.path !== 'direct' }" :title="pathTitle(t)">{{ pathLabel(t) }}</span>
            <button class="icon-btn small close" aria-label="关闭会话" title="关闭会话" @click.stop="closeTab(t)"><X :size="13" /></button>
          </div>
        </div>
      </div>
      <div ref="stage" class="stage">
        <div v-for="t in tabs" v-show="t.id === activeTab" :key="t.id" class="layer">
          <TerminalPane
            :ref="(el) => el && panes.set(t.id, el as InstanceType<typeof TerminalPane>)"
            :session-id="t.id"
            :active="t.id === activeTab"
            @state="(s, d, abnormal) => onPaneState(t, s, d, abnormal)"
          >
            <template #banner-actions>
              <template v-if="t.state === 'exited' || t.state === 'lost'">
                <span v-if="t.autoNote" class="auto-note">{{ t.autoNote }}</span>
                <NButton v-if="t.retryTimer" size="small" quaternary @click="cancelAuto(t)">取消自动重连</NButton>
                <NButton size="small" type="primary" @click="reconnect(t)">{{ t.retryTimer ? '立即重连' : '重新连接' }}</NButton>
                <NButton size="small" quaternary @click="closeTab(t)">关闭标签</NButton>
              </template>
            </template>
          </TerminalPane>
        </div>
        <div v-if="!tabs.length" class="welcome">
          <span class="art"><SquareTerminal :size="34" :stroke-width="1.5" /></span>
          <template v-if="status.unlocked && !assets.length">
            <h2>还没有资产</h2>
            <p>添加第一台主机，凭据会保存在你的 Vaultwarden 保险库里。</p>
            <NButton type="primary" @click="editing = null">
              <template #icon><Plus :size="16" /></template>
              新建资产
            </NButton>
          </template>
          <template v-else>
            <h2>打开一个终端</h2>
            <p>双击左侧的资产，或选中后按回车。</p>
          </template>
          <p class="keys">
            复制 <kbd>Ctrl</kbd><kbd>Shift</kbd><kbd>C</kbd> · 粘贴 <kbd>Ctrl</kbd><kbd>Shift</kbd><kbd>V</kbd>
            <span class="muted">（macOS 用 ⌘C / ⌘V）</span>
          </p>
        </div>
      </div>
      <footer class="statusbar">
        <span class="item"><span class="dot" :class="status.online ? 'ok' : 'warn'" />{{ status.online ? '在线' : '离线（只读）' }}</span>
        <span class="item">上次同步 {{ lastSync }}</span>
        <a v-if="relayHint" href="#" class="item" :title="relayHint.title" @click.prevent="settingsSection = 'nodes'">
          <span class="dot" :class="relayHint.cls" />{{ relayHint.text }}
        </a>
        <a v-if="status.relay?.updateAvailable" href="#" class="item upd" @click.prevent="settingsSection = 'nodes'">
          <CircleArrowUp :size="13" />Relay 有新版本 {{ status.relay.latest }}
        </a>
        <span v-if="unreachable" class="item bad"><span class="dot bad" />连不上 Agent</span>
        <span class="spacer" />
        <span v-if="status.lan" class="item lan">局域网访问已打开</span>
        <a v-if="taskChip" href="#" class="item" :class="taskChip.cls" :title="taskChip.title" @click.prevent="settingsSection = 'update'">
          <LoaderCircle v-if="taskChip.busy" :size="13" class="spin" />
          <component :is="taskChip.cls === 'bad' ? CircleX : CircleCheck" v-else :size="13" />
          {{ taskChip.text }}
        </a>
        <a v-else-if="status.update?.available" href="#" class="item upd" @click.prevent="settingsSection = 'update'">
          <CircleArrowUp :size="13" />有新版本 {{ status.update.latest }}
        </a>
        <span class="item email">{{ status.email }}</span>
        <span class="item">v{{ status.version }}</span>
      </footer>
    </main>

    <NDropdown
      trigger="manual"
      placement="bottom-start"
      :show="menu.show"
      :x="menu.x"
      :y="menu.y"
      :options="menuOptions"
      @select="onMenuSelect"
      @clickoutside="menu.show = false"
    />

    <AssetDialog
      v-if="editing !== undefined"
      :asset="editing"
      :folders="folders"
      :online="status.online"
      :nodes="nodes"
      @close="editing = undefined"
      @saved="onSaved"
    />
    <SettingsDialog
      v-if="settingsSection"
      :status="status"
      :section="settingsSection"
      @close="((settingsSection = null), loadNodes())"
      @changed="emit('refresh')"
    />

    <NModal v-model:show="folderDlg.show" :auto-focus="false" @after-enter="focusFolderInput">
      <div class="dialog narrow" role="dialog" aria-modal="true"><form @submit.prevent="submitFolder">
        <header><h2>{{ folderDlg.id ? '重命名分组' : '新建分组' }}</h2></header>
        <div class="body">
          <NInput ref="folderInput" v-model:value="folderDlg.name" placeholder="分组名称" :maxlength="64" />
        </div>
        <footer>
          <NButton @click="folderDlg.show = false">取消</NButton>
          <NButton type="primary" attr-type="submit" :loading="folderDlg.busy" :disabled="!folderDlg.name.trim()">
            {{ folderDlg.id ? '保存' : '新建' }}
          </NButton>
        </footer>
      </form></div>
    </NModal>

    <NModal :show="!!hostKeyPrompt" :mask-closable="false" :auto-focus="false" @after-enter="hostKeyCancel?.$el.focus()" @update:show="(v: boolean) => v || (hostKeyPrompt = null)">
      <div v-if="hostKeyView" class="dialog" role="alertdialog" aria-modal="true">
        <header><h2>首次连接：确认主机指纹</h2></header>
        <div class="body">
          <p>
            还没有信任过 <strong>{{ hostKeyView.asset.name }}</strong>（{{ hostKeyView.asset.host }}:{{ hostKeyView.asset.port }}）。
            请核对下面的指纹与主机上的一致。确认前不会发送密码或私钥。
          </p>
          <p class="mono fp">{{ hostKeyView.fingerprint }}</p>
          <p class="route">
            <span>这是<strong>{{ hostKeyView.pathName }}</strong>看到的主机。</span>
            <template v-if="hostKeyView.choices.length > 1">
              <span class="muted">改用</span>
              <NButton
                v-for="c in hostKeyView.choices.filter((c) => c.path !== hostKeyView!.path)"
                :key="c.path"
                size="tiny"
                :disabled="!!connecting || c.unreachable"
                @click="choosePath(c.path)"
              >
                {{ c.name }}<template v-if="c.unreachable">（连不到）</template>
              </NButton>
            </template>
          </p>
          <div v-if="otherHosts.length" class="differs" role="alert">
            <p>别的路径上，这个地址是<strong>另一台主机</strong>（多半是不同网络里用了相同的地址）。先确认这条资产在哪个网络里，再选对应的路径：</p>
            <ul>
              <li v-for="c in otherHosts" :key="c.path"><strong>{{ c.name }}</strong> <span class="mono">{{ c.fingerprint }}</span></li>
            </ul>
          </div>
          <p class="hint">
            在主机上执行 <code>for f in /etc/ssh/ssh_host_*_key.pub; do ssh-keygen -lf $f; done</code>
            会列出它的几个指纹，其中一个应与上面相同。确认后公钥会保存到保险库。
          </p>
        </div>
        <footer>
          <NButton ref="hostKeyCancel" @click="hostKeyPrompt = null">取消</NButton>
          <NButton type="primary" :disabled="!!connecting" :loading="!!connecting" @click="acceptHostKey">指纹一致，信任并连接</NButton>
        </footer>
      </div>
    </NModal>

    <NModal :show="!!failure" :auto-focus="false" @after-enter="failureOk?.$el.focus()" @update:show="(v: boolean) => v || (failure = null)">
      <div v-if="failureView" class="dialog" role="alertdialog" aria-modal="true">
        <header><h2>连接 {{ failureView.asset.name }} 失败</h2></header>
        <div class="body">
          <p :class="failureView.code === 'HOST_KEY_MISMATCH' ? 'callout error' : ''">{{ failureView.message }}</p>
          <p v-if="failureView.code === 'HOST_KEY_MISMATCH'" class="hint">
            可能是主机重装过系统，也可能是当前网络里有另一台地址相同的机器，或有人在冒充这台主机。
            确认是主机自己换了密钥后，在资产的编辑界面里勾选"不再信任"，再重新连接。
          </p>
          <p class="hint mono">
            {{ failureView.asset.username }}@{{ failureView.asset.host }}:{{ failureView.asset.port }} · 错误码 {{ failureView.code }}
          </p>
          <ol v-if="failureView.steps.length" class="steps">
            <li v-for="(st, i) in failureView.steps" :key="i" :class="st.ok ? 'pass' : 'fail'">
              <CircleCheck v-if="st.ok" :size="15" />
              <CircleX v-else :size="15" />
              <span><strong>{{ st.name }}</strong>：{{ st.message }}</span>
            </li>
          </ol>
        </div>
        <footer>
          <NButton quaternary @click="((editing = failure!.asset), (failure = null))">编辑资产</NButton>
          <span class="spacer" />
          <NButton @click="retry">重试</NButton>
          <NButton ref="failureOk" type="primary" @click="failure = null">知道了</NButton>
        </footer>
      </div>
    </NModal>

    <NModal :show="!status.unlocked" :mask-closable="false" :close-on-esc="false">
      <div class="dialog narrow" role="dialog" aria-modal="true">
        <header>
          <Lock :size="16" class="muted" />
          <h2>保险库已锁定</h2>
        </header>
        <div class="body locked">
          <p class="hint">已打开的终端仍然可用。查看资产或打开新连接需要重新输入主密码。</p>
          <LoginForm submit-label="解锁" :retry-after="status.loginRetryAfter" @done="emit('refresh')" />
        </div>
      </div>
    </NModal>
  </div>
</template>

<style scoped>
.bench { position: relative; height: 100%; display: flex; }

/* 侧栏 */
.side {
  position: relative; flex: none; width: var(--side-w); overflow: hidden;
  background: var(--side);
  backdrop-filter: blur(24px) saturate(1.6);
  -webkit-backdrop-filter: blur(24px) saturate(1.6);
  transition: width 0.22s var(--ease);
}
.side-inner { width: var(--side-w); height: 100%; display: flex; flex-direction: column; }
.bench.closed .side { width: 0; }
.bench.dragging .side, .bench.dragging .main { transition: none; }
.bench.dragging { cursor: col-resize; user-select: none; }
.resizer { position: absolute; top: 0; right: 0; bottom: 0; width: 6px; cursor: col-resize; z-index: 2; }
.resizer::after { content: ''; position: absolute; top: 0; bottom: 0; right: 2px; width: 2px; border-radius: 2px; background: transparent; transition: background 0.15s; }
.resizer:hover::after, .bench.dragging .resizer::after { background: var(--accent); }

.side header { display: flex; align-items: center; gap: 2px; padding: 12px 8px 8px 14px; }
.side header strong { margin-left: 8px; font-size: 14px; font-weight: 600; letter-spacing: 0.01em; }
.tools { display: flex; align-items: center; gap: 8px; padding: 4px 10px 10px 12px; }
.tree { flex: 1; min-height: 0; }
.tree nav { padding: 0 8px 8px; }
.group {
  display: flex; align-items: center; gap: 4px; height: 28px; margin-top: 6px; padding: 0 4px 0 6px;
  border-radius: 7px; color: var(--muted); font-size: 12px; font-weight: 600;
  cursor: pointer; user-select: none;
}
.group:hover { color: var(--text); }
.group.fixed { cursor: default; padding-left: 26px; }
.group.fixed:hover { color: inherit; }
.group:focus-visible, li:focus-visible, .tab:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.gname { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.count { flex: 1; margin-left: 4px; color: var(--faint); font-weight: 500; font-variant-numeric: tabular-nums; }
.caret { flex: none; transition: transform 0.18s var(--ease); }
.caret.open { transform: rotate(90deg); }
.row-actions { display: flex; gap: 2px; opacity: 0; transition: opacity 0.12s; }
.group:hover .row-actions, .group:focus-within .row-actions, li:hover .row-actions, li:focus-within .row-actions { opacity: 1; }

ul { list-style: none; margin: 0; padding: 0; }
li {
  display: flex; align-items: center; gap: 10px; padding: 6px 6px 6px 8px;
  border-radius: 9px; cursor: default; outline: none;
  transition: background 0.12s var(--ease);
}
li:hover, li:focus-within { background: var(--hover); }
li:active { background: var(--active); }
li.busy { opacity: 0.7; }
.avatar {
  position: relative; flex: none; display: flex; align-items: center; justify-content: center;
  width: 30px; height: 30px; border-radius: 8px;
  background: var(--hover); color: var(--muted);
}
.avatar.live { background: var(--accent-soft); color: var(--accent); }
.avatar.live::after {
  content: ''; position: absolute; right: -2px; bottom: -2px; width: 8px; height: 8px; border-radius: 50%;
  background: var(--ok); box-shadow: 0 0 0 2px var(--win);
}
.meta { flex: 1; min-width: 0; }
.name { font-size: 13px; font-weight: 500; line-height: 1.35; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.addr { color: var(--muted); font: 11.5px/1.4 var(--mono); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
li.empty { padding: 6px 8px 6px 24px; color: var(--faint); font-size: 12px; }
li.empty:hover { background: none; }
.pad { margin: 12px 0 0; }
.side-foot { padding: 6px 10px 10px; }
.add-group {
  display: flex; align-items: center; gap: 8px; width: 100%; height: 30px; padding: 0 8px;
  border: 0; border-radius: 8px; background: transparent; color: var(--muted);
  font: inherit; font-size: 13px; cursor: pointer; transition: background 0.12s, color 0.12s;
}
.add-group:hover:not(:disabled) { background: var(--hover); color: var(--text); }
.add-group:disabled { opacity: 0.45; cursor: default; }
.add-group:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }

/* 主内容区：一张浮在窗口底色上的卡片 */
.main {
  flex: 1; min-width: 0; display: flex; flex-direction: column;
  margin: 8px 8px 8px 0; border-radius: 12px; overflow: hidden;
  background: var(--surface);
  box-shadow: 0 0 0 1px var(--line), 0 4px 18px rgba(0, 0, 0, 0.12);
  transition: margin 0.22s var(--ease);
}
.bench.closed .main { margin-left: 8px; }
.topbar { flex: none; display: flex; align-items: center; gap: 6px; height: 44px; padding: 0 8px; border-bottom: 1px solid var(--line); }
.tabs { flex: 1; min-width: 0; display: flex; gap: 4px; overflow-x: auto; scrollbar-width: none; }
.tabs::-webkit-scrollbar { display: none; }
.tab {
  flex: none; display: flex; align-items: center; gap: 8px; height: 30px; max-width: 260px; padding: 0 4px 0 10px;
  border-radius: 8px; color: var(--muted); font-size: 13px; white-space: nowrap; cursor: pointer; user-select: none;
  transition: background 0.15s var(--ease), color 0.15s var(--ease);
  animation: tab-in 0.2s var(--ease) both;
}
.tab:hover { background: var(--hover); }
.tab.active { background: var(--active); color: var(--text); }
.tab .title { overflow: hidden; text-overflow: ellipsis; font-weight: 500; }
.tab .path { flex: none; font-size: 11px; line-height: 17px; padding: 0 7px; border-radius: 999px; background: var(--hover); color: var(--muted); }
.tab .path.relay { background: var(--accent-soft); color: var(--accent); }
.tab .close { opacity: 0; }
.tab:hover .close, .tab.active .close, .tab .close:focus-visible { opacity: 1; }
@keyframes tab-in { from { opacity: 0; transform: translateY(3px); } }

.stage { flex: 1; min-height: 0; position: relative; }
.layer { position: absolute; inset: 0; }
.auto-note { font-size: 12px; opacity: 0.85; margin-right: 4px; }
.welcome { height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 6px; padding: 24px; text-align: center; color: var(--muted); }
.welcome .art {
  display: flex; align-items: center; justify-content: center; width: 72px; height: 72px; margin-bottom: 10px;
  border-radius: 20px; background: var(--hover); color: var(--faint);
}
.welcome h2 { margin: 0; font-size: 16px; font-weight: 600; color: var(--text); }
.welcome p { margin: 0 0 10px; font-size: 13px; }
.welcome .keys { margin-top: 18px; font-size: 12px; }
kbd {
  display: inline-block; min-width: 20px; margin: 0 2px; padding: 0 5px;
  border-radius: 5px; background: var(--hover); box-shadow: inset 0 -1px 0 var(--line-strong);
  font: 11px/18px var(--sans); color: var(--text);
}

.statusbar {
  flex: none; display: flex; align-items: center; gap: 16px; height: 28px; padding: 0 12px;
  border-top: 1px solid var(--line); font-size: 12px; color: var(--muted); white-space: nowrap; overflow: hidden;
}
.statusbar .item { display: inline-flex; align-items: center; gap: 6px; color: inherit; }
.statusbar .dot { width: 7px; height: 7px; box-shadow: none; }
.statusbar a.item:hover { color: var(--text); text-decoration: none; }
.statusbar .upd { color: var(--accent); }
.statusbar .bad { color: var(--danger); }
.statusbar .ok { color: var(--ok); font-size: inherit; }
.statusbar .lan { color: var(--warn); }
.statusbar .email { overflow: hidden; text-overflow: ellipsis; }

/* 对话框里的零件 */
.fp { padding: 12px 14px; border-radius: var(--radius); background: var(--hover); font-size: 13px; user-select: all; }
.route { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; font-size: 13px; }
.differs { padding: 10px 12px; border-radius: var(--radius); background: color-mix(in srgb, var(--warn) 12%, var(--panel)); box-shadow: 0 0 0 1px var(--line); font-size: 13px; }
.differs p { margin: 0 0 6px; color: var(--warn); }
.differs ul { list-style: none; margin: 0; padding: 0; }
.differs li { display: block; padding: 2px 0; cursor: auto; word-break: break-all; }
.differs li:hover, .differs li:active { background: none; }
.steps { list-style: none; margin: 4px 0 6px; padding: 10px 12px; border-radius: var(--radius); background: var(--hover); font-size: 13px; }
.steps li { display: flex; align-items: flex-start; gap: 8px; padding: 3px 0; border-radius: 0; cursor: auto; }
.steps li:hover, .steps li:active { background: none; }
.steps li svg { flex: none; margin-top: 2px; }
.steps .pass svg { color: var(--ok); }
.steps .fail { color: var(--warn); }
.locked { padding-bottom: 20px !important; }

.scrim { position: absolute; inset: 0; z-index: 9; background: var(--scrim); }
.bench.narrow .side {
  position: absolute; z-index: 10; top: 0; bottom: 0; left: 0; width: min(320px, 86vw);
  --side-w: min(320px, 86vw);
  background: var(--panel); box-shadow: var(--shadow);
  transition: transform 0.24s var(--ease);
}
.bench.narrow.closed .side { width: min(320px, 86vw); transform: translateX(-105%); box-shadow: none; }
.bench.narrow .main { margin: 0; border-radius: 0; box-shadow: none; }
.bench.narrow .statusbar .email, .bench.narrow .statusbar .lan { display: none; }
</style>
