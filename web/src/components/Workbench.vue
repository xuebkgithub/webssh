<script setup lang="ts">
import { computed, h, nextTick, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch, type Component, type Ref } from 'vue'
import { NButton, NDropdown, NInput, NModal, NPopover, NScrollbar, useMessage, type DropdownOption, type InputInst } from 'naive-ui'
import {
  ArrowLeftRight,
  ChevronRight,
  CircleArrowUp,
  CircleCheck,
  CircleX,
  Columns2,
  Copy,
  ExternalLink,
  FolderOpen,
  FolderPlus,
  List,
  LoaderCircle,
  Lock,
  PanelLeft,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  Replace,
  Search,
  Server,
  Settings,
  Square,
  SquareTerminal,
  Trash,
  X,
} from '@lucide/vue'
import { api, type ConnStats, ApiError, type Asset, type ConnectStep, type Folder, type ForwardInfo, type NodeInfo, type PathChoice, type RemoteTerminal, type SessionInfo, type Status } from '../api'
import { autoOpens, readOpened, rememberOpened } from '../hostedSession'
import { useConfirm } from '../ui'
import { noticeUpdate, resetUpdate, setUpdateAuthLost, updateOffline, updateTask } from '../updateTask'
import AppLogo from './AppLogo.vue'
import AssetDialog from './AssetDialog.vue'
import EndpointPicker from './EndpointPicker.vue'
import type { FileClip } from '../fileClip'
import { adopt, applyStored, canAdd, detach, hostOf, keepUnseen, membersOf, swapIn, toStored, type StoredPanes } from '../paneGroup'
import FilePane from './FilePane.vue'
import IconBtn from './IconBtn.vue'
import LoginForm from './LoginForm.vue'
import { copyText } from '../clipboard'
import { LOCAL_TARGET } from '../sessionsNav'
import { showRelayAdminButton } from '../relayAdminView'
import { fmtBytes, forwardRows, remoteStartConfirm, remoteStopConfirm, stopConfirm, viaText } from '../forwardsView'
import SessionsDialog, { type SessionsViewTab } from './SessionsDialog.vue'
import RelayAdminDialog from './RelayAdminDialog.vue'
import type { LocalView } from './SessionsPanel.vue'
import SettingsDialog, { type SettingsSection } from './SettingsDialog.vue'
import TerminalPane, { type PaneState } from './TerminalPane.vue'

const props = defineProps<{ status: Status; unreachable: boolean }>()
const emit = defineEmits<{ refresh: [] }>()
const message = useMessage()
const confirm = useConfirm()

interface Tab {
  // uid 是标签在界面上的身份，不随会话变；id 是它现在对应的会话。文件标签重新连接后
  // 换了会话，但面板要留着（正在上传的文件在面板手里）。
  uid?: number
  id: string
  assetId: string
  title: string
  path: string
  pathName: string
  transport: string
  via: string
  state: PaneState
  detail: string
  // kind：空是 SSH 资产，local 是本机终端，remote 是另一台 Agent 的终端（path 是它的节点 ID），
  // files 是资产上的文件（没有终端）。
  kind?: string
  // 文件标签开在另一台 Agent 的磁盘上时，是那台 Agent 的节点 ID。
  node?: string
  // 文件标签当前所在的目录：重新连接后回到这里。
  dir?: string
  // 双栏：split 表示这个文件标签分成了左右两栏。右边那一栏是另一个文件会话，在这里也是
  // 一个"标签"，只是不出现在标签栏里：mateOf 是它依附的那个标签的 uid。
  split?: boolean
  mateOf?: number
  // 终端标签可以左右并排几个终端（规则在 paneGroup.ts）：第一个是主，其余的 mateOf 指向它。
  // 主上的 split 表示最右边正开着"选一个终端"的那一栏；focus 是有焦点的那个面板的会话 ID
  // （空就是主自己）；layer 是这个标签在界面上那一层的身份，主换了人（关掉、重连）也不变，
  // 其余面板才不会跟着重新挂载。
  focus?: string
  layer?: number
  // kind 为 peer 的标签：它接入的是另一台 Agent（path）上的哪个会话。
  peer?: string
  // 这个终端面板在会话上的角色：控制端的键盘输入才生效，旁观端只看。还没附着上时为空。
  role?: 'control' | 'view'
  // 另一台 Agent 打开的本机终端：打开它的那台 Agent 自报的标识。
  opener?: string
  // 从会话列表里点"接管"开出来的标签：附着上之后接管一次。
  takeOnAttach?: boolean
  // 自动重连：已经连续试了几次、正在等的定时器、显示在横幅上的说明、这个会话是何时连上的。
  retries?: number
  retryTimer?: number
  autoNote?: string
  openedAt?: number
}

const assets = ref<Asset[]>([])
// 能开终端和文件的只有 SSH 主机；端口转发也是资产，但走另一套操作。
const sshAssets = computed(() => assets.value.filter((a) => !a.kind))
// 各条端口转发在这台 Agent 上的情况，按资产 ID。
const forwards = ref<Record<string, ForwardInfo>>({})
const forwardBusy = ref('')
const folders = ref<Folder[]>([])
const unreadable = ref(0)
const search = ref('')
const collapsed = reactive(new Set<string>())
const tabs = ref<Tab[]>([])
let tabSeq = 0
const tabKey = (t: Tab) => (t.uid ??= ++tabSeq)
const activeTab = ref('')
const panes = new Map<string, InstanceType<typeof TerminalPane>>()
const filePanes = new Map<number, InstanceType<typeof FilePane>>()
const FILES = 'files'
// 标签栏上的标签：双栏右边的那一栏不单独出现。
const shownTabs = computed(() => tabs.value.filter((t) => !t.mateOf))
const mateFor = (t: Tab) => tabs.value.find((x) => x.mateOf === tabKey(t))
const panesOf = (t: Tab) => {
  const mate = t.split ? mateFor(t) : undefined
  return mate ? [t, mate] : [t]
}
// ---- 终端并排 ----
const isTerm = (t: Tab) => t.kind !== FILES
const layerKey = (t: Tab) => t.layer ?? tabKey(t)
// 一个终端标签里的全部面板，从左到右。
const termsOf = (t: Tab) => membersOf(tabs.value, t)
// 标签里有焦点的那个面板。
const focusedOf = (t: Tab) => (t.focus && termsOf(t).find((p) => p.id === t.focus)) || t
// 当前标签，以及键盘现在对着的那个会话：终端标签是有焦点的面板，文件标签是它自己。
const activeHost = computed(() => shownTabs.value.find((t) => t.id === activeTab.value))
const activePane = computed(() => {
  const t = activeHost.value
  return t && isTerm(t) ? focusedOf(t) : t
})
// 这个文件标签看的是哪里的文件，复制、拖放时说明来源用。
const endpointOf = (t: Tab) => (t.node ? 'node:' + t.node : t.path === 'local' ? 'local' : 'asset:' + t.assetId)
// 双栏时某一栏旁边的那一栏。
function otherOf(host: Tab, p: Tab) {
  const mate = mateFor(host)
  if (!host.split || !mate) return undefined
  return p === host ? { name: mate.title, side: 'right' as const } : { name: host.title, side: 'left' as const }
}
function sendAcross(host: Tab, p: Tab, clip: FileClip) {
  const target = p === host ? mateFor(host) : host
  if (target) filePanes.get(tabKey(target))?.receive(clip)
}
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
  // 这次要打开的是文件，不是终端。
  files: boolean
  // 打开在哪个标签里：文件是右边一栏，终端是并排的下一个面板。
  mateOf?: number
  // 连上之后在原位置替换掉的那个面板（并排的终端手动重新连接）。
  replace?: Tab
} | null>(null)
const failure = ref<{ asset: Asset; code: string; message: string; steps: ConnectStep[]; files?: boolean; mateOf?: number; replace?: Tab } | null>(null)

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
  if (a.kind) {
    const f = forwards.value[a.id]
    const on = f?.state === 'listening'
    openMenu(ev, [
      { key: 'toggle', label: on ? '停止转发' : '启动转发', icon: on ? Square : Play, action: () => toggleForward(a), disabled: !!forwardBusy.value },
      { key: 'open', label: '在浏览器打开', icon: ExternalLink, action: () => openForward(a), disabled: !forwardURL(a) },
      { key: 'copy', label: '复制本机地址', icon: Copy, action: () => copyForward(a) },
      { key: 'edit', label: '编辑', icon: Pencil, action: () => (editing.value = a) },
      { key: 'delete', label: '删除', icon: Trash, action: () => removeAsset(a), disabled: !props.status.online, danger: true },
    ])
    return
  }
  openMenu(ev, [
    { key: 'connect', label: '连接', icon: Play, action: () => connect(a), disabled: !!connecting.value },
    { key: 'files', label: '打开文件', icon: FolderOpen, action: () => connect(a, undefined, undefined, true), disabled: !!connecting.value },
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
  loadForwards()
}

// ---- 端口转发 ----

async function loadForwards() {
  try {
    const { forwards: list } = await api.forwards()
    forwards.value = Object.fromEntries(list.map((f) => [f.id, f]))
  } catch {
    /* 取不到就留着上一次的 */
  }
}
// 会话管理窗口正在看谁的会话：LOCAL_TARGET 是本机，否则是另一台 Agent 的节点 ID；null 是窗口关着。
const sessionsTarget = ref<string | null>(null)
const sessionsViewTab = ref<SessionsViewTab>('terminals')
const forwardsShown = computed(() => !!sessionsTarget.value && sessionsViewTab.value === 'forwards')
// 有转发资产或有转发在运行时才定时取状态；会话管理窗口正显示着端口转发时也取。
const hasForwards = computed(() => assets.value.some((a) => a.kind) || !!props.status.forwards || forwardsShown.value)
// 浏览器和 Agent 是不是在同一台机器上：不在的话，只绑了 127.0.0.1 的转发这个浏览器连不到。
const onAgentMachine = ['127.0.0.1', 'localhost', '[::1]', '::1'].includes(location.hostname)
function forwardPort(a: Asset) {
  const f = forwards.value[a.id]
  if (f?.port) return f.port
  if (a.listenPort) return a.listenPort
  if (a.kind === 'socks5') return 1080
  return a.port >= 1024 ? a.port : a.port + 10000
}
// 这个浏览器该用哪个地址连这条转发。
function forwardAddr(a: Asset) {
  const host = onAgentMachine ? '127.0.0.1' : location.hostname
  return `${host}:${forwardPort(a)}`
}
function forwardURL(a: Asset) {
  const f = forwards.value[a.id]
  if (!a.web || f?.state !== 'listening') return ''
  if (!onAgentMachine && !f.lan) return ''
  return `${a.web}://${forwardAddr(a)}/`
}
function forwardLine(a: Asset) {
  const target = a.kind === 'socks5' ? 'SOCKS5' : `${a.kind} ${a.host}:${a.port}`
  return `:${forwardPort(a)} → ${target}`
}
// 列表里第二行的小字：没在运行时是出口节点，运行时是连接数和流量，出问题时是原因。
function forwardNote(a: Asset) {
  const f = forwards.value[a.id]
  const exit = f?.exitName || nodes.value.find((n) => n.id === a.exitNode)?.name || a.exitNode
  if (!f || f.state === 'stopped') return `经 ${exit}${f?.auto ? ' · 解锁后自动启动' : ''}`
  if (f.state === 'error') return f.error ?? '没能启动'
  if (f.lastError) return f.lastError
  const via = f.via === 'local' ? '本机直连' : f.via === 'relay' ? `经 ${exit} · Relay` : f.via ? `经 ${exit} · ${viaText(f.via)}` : `经 ${exit}`
  return `${f.conns} 个连接 · ↑ ${fmtBytes(f.bytesUp)} ↓ ${fmtBytes(f.bytesDown)} · ${via}`
}
function forwardTitle(a: Asset) {
  const f = forwards.value[a.id]
  const lines = [`${a.name}：本机 ${f?.listen ?? forwardAddr(a)} → ${a.kind === 'socks5' ? '由客户端指定的目标' : `${a.host}:${a.port}`}`]
  if (f?.state === 'listening') {
    lines.push(`累计 ${f.total} 个连接，发送 ${fmtBytes(f.bytesUp)}，接收 ${fmtBytes(f.bytesDown)}`)
    if (f.lan) lines.push('已开给局域网：这台机器所在网络里的设备都能连')
    if (!f.listener) lines.push('本机不是它的监听节点，这是手动启动的')
    if (!onAgentMachine && !f.lan) lines.push('只开给 Agent 那台机器自己，这个浏览器所在的设备连不到')
  }
  if (f?.lastError) lines.push(`最近一次失败：${f.lastError}`)
  return lines.join('\n')
}
async function toggleForward(a: Asset) {
  if (forwardBusy.value) return
  forwardBusy.value = a.id
  try {
    if (forwards.value[a.id]?.state === 'listening') await api.stopForward(a.id)
    else {
      const { listen } = await api.startForward(a.id)
      message.success(`${a.name} 已启动，本机地址 ${listen}`)
    }
  } catch (e) {
    report(e)
  } finally {
    forwardBusy.value = ''
    await loadForwards()
    emit('refresh')
  }
}
function openForward(a: Asset) {
  const url = forwardURL(a)
  if (url) window.open(url, '_blank', 'noopener')
}
// 标签栏上的复制按钮：复制当前终端里选中的文字。
function copyTermSelection() {
  const outcome = panes.get(activePane.value?.id ?? '')?.copySelection()
  if (outcome === 'copied') message.success('已复制')
  else if (outcome === 'empty') message.info('先在终端里选中要复制的文字')
  else if (outcome === 'failed') message.warning('复制失败，浏览器拒绝了写入剪贴板')
}

function copyForward(a: Asset) {
  const text = forwardAddr(a)
  if (copyText(text)) message.success(`已复制 ${text}`)
  else message.info(text)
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

const tabOf = (s: SessionInfo): Tab => ({
  id: s.id,
  assetId: s.assetId ?? '',
  kind: s.kind ?? '',
  node: s.node,
  peer: s.peer,
  opener: s.opener,
  title: s.title,
  path: s.path,
  pathName: s.pathName ?? '',
  transport: s.transport ?? '',
  via: s.via ?? '',
  state: 'connecting',
  detail: '',
})
// 这个浏览器标签页从会话列表里主动打开过的、另一台 Agent 打开的本机终端。别的不自动开标签。
let hostedOpened = readOpened(sessionStorage)
async function loadSessions() {
  try {
    const { sessions } = await api.sessions()
    for (const s of sessions) {
      if (!tabs.value.some((t) => t.id === s.id) && autoOpens(s, hostedOpened)) tabs.value.push(tabOf(s))
    }
    applyMates()
    applyStored(tabs.value, storedPanes(), isTerm, tabKey)
    const cur = tabs.value.find((t) => t.id === activeTab.value)
    if (cur?.mateOf) activeTab.value = hostOf(tabs.value, cur).id
    if (!activeTab.value && shownTabs.value.length) activeTab.value = shownTabs.value[0].id
  } catch (e) {
    report(e)
  }
}

// 哪两个文件会话是并排的一对，记在浏览器里：刷新之后还是双栏。
const MATES_KEY = 'webssh.fileMates'
function storedMates(): Record<string, string> {
  try {
    return JSON.parse(readStore(MATES_KEY) ?? '{}') ?? {}
  } catch {
    return {}
  }
}
// Agent 刚重启时会话要过几秒才陆续回来：这段时间里还没见到的那些对子先留着。
let keepUnseenMates = true
function saveMates() {
  const out: Record<string, string> = {}
  if (keepUnseenMates) {
    for (const [host, mate] of Object.entries(storedMates())) if (!tabs.value.some((t) => t.id === host || t.id === mate)) out[host] = mate
  }
  for (const t of tabs.value) {
    const host = t.mateOf && t.kind === FILES ? tabs.value.find((h) => h.uid === t.mateOf) : undefined
    if (host) out[host.id] = t.id
  }
  writeStore(MATES_KEY, JSON.stringify(out))
}
function applyMates() {
  for (const [hostId, mateId] of Object.entries(storedMates())) {
    const host = tabs.value.find((t) => t.id === hostId && t.kind === FILES && !t.mateOf)
    const mate = tabs.value.find((t) => t.id === mateId && t.kind === FILES && !t.mateOf)
    if (!host || !mate || host === mate || mateFor(host) || mateFor(mate)) continue
    mate.mateOf = tabKey(host)
    host.split = true
    if (activeTab.value === mate.id) activeTab.value = host.id
  }
}
// 哪些终端并排在一个标签里，也记在浏览器里。
const PANES_KEY = 'webssh.termPanes'
function storedPanes(): StoredPanes {
  try {
    return JSON.parse(readStore(PANES_KEY) ?? '{}') ?? {}
  } catch {
    return {}
  }
}
function savePanes() {
  const cur = toStored(tabs.value, isTerm)
  const out = keepUnseenMates ? keepUnseen(storedPanes(), cur, new Set(tabs.value.map((t) => t.id))) : cur
  writeStore(PANES_KEY, JSON.stringify(out))
}
watch(
  () => tabs.value.map((t) => `${t.id}:${t.mateOf ?? ''}`).join(),
  () => {
    saveMates()
    savePanes()
  },
)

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

// ---- 终端的连接情况 ----
// 每个终端的数据流里，Agent 每 2 秒发来一帧 stats。状态栏显示当前标签的那一份。
// 约定见 docs/网络诊断与连接状态方案.md 第 4 节。
interface TabNet {
  last: ConnStats
  at: number // 收到最近一帧的时间
  rttMax: number
  upPeak: number
  downPeak: number
  // 路径变化的记录，最近的在后，最多留 8 条。
  vias: { at: number; via: string }[]
}
const nets = reactive<Record<string, TabNet>>({})
function onNet(t: Tab, s: ConnStats) {
  let n = nets[t.id]
  if (!n) n = nets[t.id] = { last: s, at: 0, rttMax: 0, upPeak: 0, downPeak: 0, vias: [] }
  n.last = s
  n.at = Date.now()
  n.rttMax = Math.max(n.rttMax, s.rttMs ?? 0)
  n.upPeak = Math.max(n.upPeak, s.up)
  n.downPeak = Math.max(n.downPeak, s.down)
  if (s.via && n.vias[n.vias.length - 1]?.via !== s.via) {
    n.vias.push({ at: Date.now(), via: s.via })
    if (n.vias.length > 8) n.vias.shift()
  }
  // 标签上的路径文字跟着这里走，不用等下一次轮询。
  if (t.transport === 'tailscale') t.via = s.via
}
watch(
  () => tabs.value.map((t) => t.id).join(),
  () => {
    const live = new Set(tabs.value.map((t) => t.id))
    for (const id of Object.keys(nets)) if (!live.has(id)) delete nets[id]
  },
)

const fmtMs = (v: number) => (v >= 1000 ? `${(v / 1000).toFixed(1)} s` : `${v < 10 ? v.toFixed(1) : Math.round(v)} ms`)
const fmtRate = (v: number) => `${fmtBytes(v)}/s`
function fmtDuration(ms: number) {
  const s = Math.max(0, Math.floor(ms / 1000))
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  if (h) return `${h} 小时 ${m} 分`
  if (m) return `${m} 分 ${s % 60} 秒`
  return `${s} 秒`
}
const clock = (at: number) => new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' })

// 每秒走一下，"已连接多久"和"数据是不是过时了"靠它更新。
const nowTick = ref(Date.now())
const nowTimer = window.setInterval(() => (nowTick.value = Date.now()), 1000)
onBeforeUnmount(() => window.clearInterval(nowTimer))

// 状态栏上的连接情况：只有当前标签是开着的终端时才有。本机终端没有网络，只显示流量。
const activeNet = computed(() => {
  const t = activePane.value
  if (!t || t.kind === FILES || t.state !== 'open') return null
  const n = nets[t.id]
  if (!n) return null
  const s = n.last
  const local = t.path === LOCAL
  const viaNode = !local && t.path !== 'direct'
  // 10 秒没有新的一帧（Agent 连不上、页面刚从后台回来）：数字不可信，标出来。
  const stale = nowTick.value - n.at > 10_000
  let level: 'ok' | 'warn' | 'bad' | '' = ''
  if (s.rttMs != null) level = s.rttMs >= 300 ? 'bad' : s.rttMs >= 100 ? 'warn' : 'ok'
  // 出口节点到主机这一段是两个测量值相减，不是直接量的；两次测量不同时，差可能略小于 0。
  const far = viaNode && t.kind !== 'remote' && s.rttMs != null && s.tunnelMs != null ? Math.max(0, s.rttMs - s.tunnelMs) : null
  const nodeName = t.pathName || nodes.value.find((x) => x.id === t.path)?.name || t.path
  let route = '本机'
  if (!local) {
    const hop = viaNode ? ` → ${nodeName}${t.transport === 'relay' ? '（经 Relay）' : s.via ? `（${viaText(s.via)}）` : ''}` : ''
    route = t.kind === 'remote' || t.kind === PEER ? `本机${hop}` : `本机${hop} → ${t.title}`
  }
  return { tab: t, n, s, local, viaNode, stale, level, far, nodeName, route, label: pathLabel(t), elapsed: fmtDuration(nowTick.value - new Date(s.since).getTime()) }
})

let lateLoads: number[] = []
let forwardTimer = 0
onMounted(() => {
  load()
  loadSessions()
  // Agent 刚重启时，上次留下的会话进程要几秒才连回来，晚一点再取两次。
  lateLoads = [2500, 6000].map((ms) => window.setTimeout(loadSessions, ms))
  lateLoads.push(
    window.setTimeout(() => {
      keepUnseenMates = false
      saveMates()
      // 到这时还没回来的会话不会回来了：第一个面板没了的那些组，让剩下的仍并排。
      applyStored(tabs.value, storedPanes(), isTerm, tabKey, undefined, true)
      const cur = tabs.value.find((t) => t.id === activeTab.value)
      if (cur?.mateOf) activeTab.value = hostOf(tabs.value, cur).id
      savePanes()
    }, 10_000),
  )
  loadTerminals()
  terminalsTimer = window.setInterval(loadTerminals, 60_000)
  viaTimer = window.setInterval(refreshVia, 5000)
  forwardTimer = window.setInterval(() => hasForwards.value && loadForwards(), 3000)
})
onBeforeUnmount(() => {
  window.clearInterval(forwardTimer)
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

// 新开的会话放在哪。mateOf 指的那个标签还放得下，就放进它里面：文件是"开着双栏并且右边空着"，
// 终端是"并排的还不到上限"。否则是一个新标签。
// mateOf 是那个标签的 layerKey：终端标签的主换了人（关掉、重连）它也不变；文件标签的就是 uid。
function place(tab: Tab, mateOf?: number) {
  const host = mateOf ? tabs.value.find((t) => !t.mateOf && layerKey(t) === mateOf) : undefined
  if (tab.kind === FILES) {
    const ok = !!host && host.kind === FILES && !!host.split && !mateFor(host)
    if (ok) tab.mateOf = tabKey(host)
    tabs.value.push(tab)
    if (!ok) activeTab.value = tab.id
    return
  }
  tabs.value.push(tab)
  const added = tabs.value[tabs.value.length - 1]
  if (host && isTerm(host) && adopt(tabs.value, host, added, tabKey)) {
    host.split = false
    host.focus = added.id
  } else activeTab.value = tab.id
}

// 重新连接后换了会话：在原位置用 fresh 替换 old，旧会话结束掉。并排的其他面板不动。
function swapTerm(old: Tab, fresh: Tab) {
  // 旧面板已经不在了（等连接的时候被关掉，或已被另一次重连换掉）：什么都不动。
  if (!tabs.value.includes(old)) return false
  const host = hostOf(tabs.value, old)
  const wasHost = host === old
  if (wasHost) {
    // fresh 还没放进数组，这些要先设好。
    fresh.layer = layerKey(old)
    fresh.split = old.split
    fresh.focus = !old.focus || old.focus === old.id ? undefined : old.focus
  }
  if (!swapIn(tabs.value, old, fresh, tabKey)) return false
  cancelAuto(old)
  panes.delete(old.id)
  if (!wasHost && host.focus === old.id) host.focus = fresh.id
  if (activeTab.value === old.id) activeTab.value = fresh.id
  api.closeSession(old.id).catch(() => {})
  return true
}
// 新会话落到界面上：没有要替换的面板，就按 mateOf 放；有的话原位替换。要替换的面板已经不在
// 了（等连接的时候被用户关掉，或自动重连先一步换掉了它），这个新会话没人要，直接结束，
// 不让它冒成一个新标签。
function land(tab: Tab, mateOf?: number, replace?: Tab) {
  if (!replace) place(tab, mateOf)
  else if (!swapTerm(replace, tab)) api.closeSession(tab.id).catch(() => {})
}

// files 为真时打开的是文件：连接过程一样，连上之后开的是文件面板。dir 是文件面板一开始显示的目录。
// mateOf 不为空时，开在那个标签里（文件是右边一栏，终端是并排的下一个面板）。
// replace 不为空时，连上之后在原位置替换它（并排的终端手动重新连接）。
async function connect(asset: Asset, acceptHostKey?: string, path?: string, files = false, dir?: string, mateOf?: number, replace?: Tab) {
  if (connecting.value) return
  connecting.value = asset.id
  failure.value = null
  try {
    const { cols, rows } = estimateSize()
    const { session, warning } = files
      ? await api.openFiles(asset.id, acceptHostKey, path)
      : await api.openSession(asset.id, cols, rows, acceptHostKey, path)
    land(
      {
        id: session.id,
        assetId: asset.id,
        kind: session.kind ?? '',
        dir,
        title: session.title,
        path: session.path,
        pathName: session.pathName ?? '',
        transport: session.transport ?? '',
        via: session.via ?? '',
        state: 'connecting',
        detail: '',
      },
      mateOf,
      replace,
    )
    // 隧道刚建好，稍等一下就能拿到实际路径。
    if (session.transport === 'tailscale') window.setTimeout(refreshVia, 1500)
    if (warning) message.warning(warning, { duration: 8000, closable: true })
    if (narrow.value && !mateOf && !replace) drawerOpen.value = false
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
        files,
        mateOf,
        replace,
      }
    } else if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') {
      emit('refresh')
    } else {
      hostKeyPrompt.value = null
      failure.value = { asset, code: err.code, message: err.message, steps: (err.data.steps as ConnectStep[] | undefined) ?? [], files, mateOf, replace }
    }
  } finally {
    connecting.value = ''
  }
}

// 打开本机终端：Agent 所在机器自己的 shell，不经过保险库里的资产。
const LOCAL = 'local'
async function connectLocal(mateOf?: number, replace?: Tab) {
  if (connecting.value) return
  connecting.value = LOCAL
  failure.value = null
  try {
    const { cols, rows } = estimateSize()
    const { session } = await api.openLocalSession(cols, rows)
    land({ id: session.id, assetId: '', title: session.title, path: session.path, pathName: '', transport: '', via: '', state: 'connecting', detail: '' }, mateOf, replace)
    if (narrow.value && !mateOf && !replace) drawerOpen.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED' || err.code === 'LOCAL_SHELL_DISABLED') emit('refresh')
    if (err.code !== 'UNAUTHORIZED' && err.code !== 'VAULT_LOCKED') message.error(err.message, { duration: 6000 })
  } finally {
    connecting.value = ''
  }
}

// 打开 Agent 所在机器的磁盘。权限跟着本机终端的开关。
const LOCAL_FILES = 'local-files'
async function connectLocalFiles(mateOf?: number) {
  if (connecting.value) return
  connecting.value = LOCAL_FILES
  failure.value = null
  try {
    const { session } = await api.openLocalFiles()
    place({ id: session.id, assetId: '', kind: FILES, title: session.title, path: session.path, pathName: '', transport: '', via: '', state: 'connecting', detail: '' }, mateOf)
    if (narrow.value && !mateOf) drawerOpen.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED' || err.code === 'LOCAL_SHELL_DISABLED') emit('refresh')
    if (err.code !== 'UNAUTHORIZED' && err.code !== 'VAULT_LOCKED') message.error(err.message, { duration: 6000 })
  } finally {
    connecting.value = ''
  }
}

// 打开另一台 Agent 所在机器的磁盘。那台机器自己的开关管着。
async function connectNodeFiles(node: string, mateOf?: number) {
  if (connecting.value) return
  connecting.value = 'node-files:' + node
  failure.value = null
  try {
    const { session } = await api.openNodeFiles(node)
    place({ id: session.id, assetId: '', kind: FILES, node, title: session.title, path: session.path, pathName: session.pathName ?? '', transport: session.transport ?? '', via: '', state: 'connecting', detail: '' }, mateOf)
    if (session.transport === 'tailscale') window.setTimeout(refreshVia, 1500)
    if (narrow.value && !mateOf) drawerOpen.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
    else message.error(err.message, { duration: 8000, closable: true })
    if (err.code === 'REMOTE_SHELL_DISABLED' || err.code === 'NODE_OFFLINE') loadTerminals(true)
  } finally {
    connecting.value = ''
  }
}

// ---- 双栏 ----

function toggleSplit(t: Tab) {
  if (t.split) closeSplit(t)
  else t.split = true
}
async function closeSplit(t: Tab) {
  const mate = mateFor(t)
  if (mate) await closeTab(mate)
  if (!mateFor(t)) t.split = false
}
function openMate(t: Tab, target: Asset | RemoteTerminal | 'local' | { tab: string }) {
  if (target === 'local') connectLocalFiles(tabKey(t))
  else if ('tab' in target) return // 只有终端分屏的选择栏会给出这一种
  else if ('node' in target) connectNodeFiles(target.node, tabKey(t))
  else connect(target, undefined, undefined, true, undefined, tabKey(t))
}

// ---- 另一台 Agent 上的会话 ----
// 列出本账号另一台 Agent 上正在运行的终端会话，接入其中一个（成为本机的一个 peer 标签），或者结束它。
// 接入之后的断线重连在 Agent 里做（对方重启、网络中断都自己接上），这里不用管。

const PEER = 'peer'
const sessionsView = sticky(sessionsTarget)
const sessionsDlg = ref<InstanceType<typeof SessionsDialog>>()
// 窗口右侧看的是终端会话还是端口转发。每次打开窗口都由入口决定，不记上一次的。
function openSessions(target: string, view: SessionsViewTab = 'terminals') {
  sessionsViewTab.value = view
  sessionsTarget.value = target
  // 窄屏下按钮在抽屉里：抽屉收起来，免得窗口关掉之后它还盖着终端。
  if (narrow.value) drawerOpen.value = false
  if (view === 'forwards') loadForwards()
}
// 在导航里换选另一项时回到终端。
function selectSessionsTarget(id: string) {
  if (!sessionsTarget.value) return
  if (id !== sessionsTarget.value) sessionsViewTab.value = 'terminals'
  sessionsTarget.value = id
}
// 锁定之后窗口不留着：它列的东西都要解锁了才看得全。
watch(
  () => props.status.unlocked,
  (unlocked) => !unlocked && ((sessionsTarget.value = null), (relayAdminOpen.value = false)),
)
// Relay 管理窗口。入口在设置的"节点与中继"里，侧栏顶部也有快捷按钮：点了之后关掉设置、打开它，不在一个窗口上再叠一个。
const relayAdminOpen = ref(false)
function openRelayAdmin() {
  settingsSection.value = null
  loadNodes()
  relayAdminOpen.value = true
}
// 端口转发视图里的行：就是侧栏在用的那一份数据，所以两处的状态总是一致的。
const forwardRowsView = computed(() => forwardRows(Object.values(forwards.value), { onAgentMachine }))
// 视图里的操作都按转发的 ID 做，用的是 Agent 刚给的那份情况：别的浏览器刚建的转发，
// 这边的资产列表里可能还没有它。
async function setForward(id: string, on: boolean) {
  if (forwardBusy.value) return void message.info('上一个操作还没做完，稍等一下')
  forwardBusy.value = id
  const name = forwards.value[id]?.name ?? '这条转发'
  try {
    if (on) {
      const { listen } = await api.startForward(id)
      message.success(`${name} 已启动，本机地址 ${listen}`)
    } else await api.stopForward(id)
  } catch (e) {
    report(e)
  } finally {
    forwardBusy.value = ''
    await loadForwards()
    emit('refresh')
  }
}
const startForwardRow = (id: string) => setForward(id, true)
// 停止一条还有连接的转发先问一声；侧栏里的停止不问，和原来一样。
async function stopForwardRow(id: string) {
  // 先取一次最新的：连接数是几秒前的话，可能把刚连上来的漏掉。
  await loadForwards()
  const f = forwards.value[id]
  if (f?.state !== 'listening') return
  const ask = stopConfirm(f)
  if (ask && !(await confirm({ title: `停止"${f.name}"？`, content: ask, confirmText: '停止转发', danger: true }))) return
  await setForward(id, false)
}
function copyForwardRow(id: string) {
  const f = forwards.value[id]
  if (!f) return
  const text = `${onAgentMachine ? '127.0.0.1' : location.hostname}:${f.port}`
  if (copyText(text)) message.success(`已复制 ${text}`)
  else message.info(text)
}
// 另一台 Agent 上的转发。停止总是先问；启动一条在那边开给局域网的也先问。
let remoteAsking = false
async function setRemoteForward(node: string, nodeName: string, f: ForwardInfo, on: boolean) {
  if (forwardBusy.value) return void message.info('上一个操作还没做完，稍等一下')
  // 确认框开着的时候再点一次不叠第二个确认框。
  if (remoteAsking) return
  const ask = on ? remoteStartConfirm(f, nodeName) : remoteStopConfirm(f, nodeName)
  if (ask) {
    remoteAsking = true
    const yes = await confirm({ title: `${on ? '启动' : '停止'}"${f.name}"？`, content: ask, confirmText: on ? '启动转发' : '停止转发', danger: !on }).finally(() => (remoteAsking = false))
    if (!yes || forwardBusy.value) return
  }
  forwardBusy.value = f.id
  try {
    if (on) {
      const { listen } = await api.startNodeForward(node, f.id)
      message.success(`${f.name} 已在"${nodeName}"上启动，监听 ${listen}`)
    } else await api.stopNodeForward(node, f.id)
  } catch (e) {
    message.error((e as ApiError).message, { duration: 8000, closable: true })
  } finally {
    forwardBusy.value = ''
    sessionsDlg.value?.load()
  }
}
function openForwardRow(id: string) {
  const f = forwards.value[id]
  if (!f?.web || f.state !== 'listening') return
  window.open(`${f.web}://${onAgentMachine ? '127.0.0.1' : location.hostname}:${f.port}/`, '_blank', 'noopener')
}
async function attachPeer(node: string, sessionId: string) {
  if (connecting.value) return
  connecting.value = 'peer:' + sessionId
  try {
    const { cols, rows } = estimateSize()
    const { session, existing } = await api.openPeerSession(node, sessionId, cols, rows)
    if (existing || tabs.value.some((t) => t.id === session.id)) {
      // 已经接入着：切过去。别的浏览器接入的，这里可能还没有它的标签。
      if (!tabs.value.some((t) => t.id === session.id)) await loadSessions()
      gotoSession(session.id)
    } else {
      tabs.value.push({ id: session.id, assetId: '', kind: PEER, peer: session.peer, title: session.title, path: session.path, pathName: session.pathName ?? '', transport: session.transport ?? '', via: '', state: 'connecting', detail: '' })
      activeTab.value = session.id
      if (session.transport === 'tailscale') window.setTimeout(refreshVia, 1500)
    }
    sessionsTarget.value = null
    if (narrow.value) drawerOpen.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
    else message.error(err.message, { duration: 8000, closable: true })
    sessionsDlg.value?.load()
  } finally {
    connecting.value = ''
  }
}
async function endPeer(node: string, sessionId: string, title: string) {
  if (!(await confirm({ title: `结束"${title}"？`, content: '这会结束那台 Agent 上的这个会话，里面正在运行的程序会中断。只是不想再接入的话，关闭本机的标签就行。', confirmText: '结束会话', danger: true })))
    return
  try {
    await api.endNodeSession(node, sessionId)
  } catch (e) {
    message.error((e as ApiError).message, { duration: 8000, closable: true })
  }
  sessionsDlg.value?.load()
}

// ---- 会话列表 ----

// 列表里每个会话在这个浏览器里的情况：角色和路径文字。
const localViews = computed(() => {
  const out: Record<string, LocalView> = {}
  for (const t of tabs.value) if (isTerm(t)) out[t.id] = { role: t.role, path: pathLabel(t) }
  return out
})
const termTab = (id: string) => tabs.value.find((t) => t.id === id && isTerm(t))
// 另一台 Agent 打开的本机终端没有自动开标签：从列表里点它的时候现开。take 为真时附着上
// 之后马上接管。返回有没有开出来。
async function openHosted(id: string, take: boolean): Promise<boolean> {
  try {
    const { sessions } = await api.sessions()
    const s = sessions.find((x) => x.id === id && x.opener && x.kind !== FILES)
    if (!s) return false
    hostedOpened = rememberOpened(sessionStorage, id, sessions.map((x) => x.id))
    if (!tabs.value.some((t) => t.id === id)) tabs.value.push({ ...tabOf(s), takeOnAttach: take })
    return true
  } catch (e) {
    report(e)
    return false
  }
}
async function gotoSession(id: string) {
  let t = termTab(id)
  if (!t && (await openHosted(id, false))) t = termTab(id)
  if (!t) return void message.info('这个会话还没有在这个浏览器里打开，稍等一下再试')
  const host = hostOf(tabs.value, t)
  activeTab.value = host.id
  focusPane(host, t)
  sessionsTarget.value = null
}
async function takeSession(id: string) {
  if (termTab(id)) return void panes.get(id)?.take()
  // 还没有标签（另一台 Agent 打开的本机终端）：开出来，附着上之后接管。
  if (await openHosted(id, true)) gotoSession(id)
}
// 面板得知自己的角色。从列表里点"接管"开出来的标签，附着上是旁观端时接管一次。
function onRole(p: Tab, control: boolean) {
  p.role = control ? 'control' : 'view'
  if (p.takeOnAttach) {
    p.takeOnAttach = false
    if (!control) panes.get(p.id)?.take()
  }
}
async function closeSession(id: string) {
  const t = termTab(id)
  if (t) return void closeTab(t)
  // 这个浏览器里没有它的标签。只有另一台 Agent 打开的本机终端会这样（它不自动开标签）：
  // 问过之后直接结束会话。别的会话没有标签时不动，和原来一样。
  try {
    if (!(await api.sessions()).sessions.some((s) => s.id === id && s.opener)) return
  } catch (e) {
    return void report(e)
  }
  if (!(await confirm({ title: '关闭这个会话？', content: '这会结束这个终端，里面正在运行的程序会中断。打开它的那台 Agent 上的标签会显示会话已结束。', confirmText: '关闭会话', danger: true }))) return
  try {
    await api.closeSession(id)
  } catch (e) {
    report(e)
  }
}

// ---- 终端分屏 ----

// 顶栏上的分屏按钮：在当前终端标签的右边开一栏，先让用户选要打开什么。
function splitTerm() {
  const t = activeHost.value
  if (!t || !isTerm(t)) return
  if (!canAdd(tabs.value, t)) return void message.info('一个标签最多并排 4 个终端')
  t.split = true
}
// 可以移进来的：别的只有一个面板的终端标签。
const adoptable = (t: Tab) => shownTabs.value.filter((x) => x !== t && isTerm(x) && termsOf(x).length === 1).map((x) => ({ id: x.id, title: x.title, note: pathLabel(x) }))
function openPane(t: Tab, target: Asset | RemoteTerminal | 'local' | { tab: string }) {
  if (target === 'local') connectLocal(layerKey(t))
  else if ('tab' in target) {
    // 已经开着的终端：只是挪个地方，会话不动。
    const x = tabs.value.find((x) => x.id === target.tab)
    if (!x || !adopt(tabs.value, t, x, tabKey)) return
    x.split = false
    x.focus = undefined
    t.split = false
    t.focus = x.id
  } else if ('node' in target) connectRemote(target.node, layerKey(t))
  else connect(target, undefined, undefined, false, undefined, layerKey(t))
}
// 把键盘焦点交给标签里的某个面板。焦点记录没变时属性不会变，所以直接叫面板取焦点。
function focusPane(t: Tab, p: Tab) {
  t.focus = p.id
  nextTick(() => panes.get(p.id)?.focus())
}
function closePicker(t: Tab) {
  t.split = false
  focusPane(t, focusedOf(t))
}

// 其他 Agent 的终端：在线并且在自己那边打开了开关的才列出来。
const remotes = ref<RemoteTerminal[]>([])
// 侧栏"终端"一组只列能开终端或能看会话的；只允许管理转发的那些只出现在会话管理窗口的导航里。
const termRemotes = computed(() => remotes.value.filter((r) => r.shell || r.sessions))
let terminalsTimer = 0
async function loadTerminals(refresh = false) {
  if (!props.status.unlocked) return void (remotes.value = [])
  try {
    remotes.value = (await api.terminals(refresh)).remotes
  } catch {
    /* 下一轮再试 */
  }
}

async function connectRemote(node: string, mateOf?: number, replace?: Tab) {
  if (connecting.value) return
  connecting.value = 'remote:' + node
  failure.value = null
  try {
    const { cols, rows } = estimateSize()
    const { session } = await api.openRemoteSession(node, cols, rows)
    land({ id: session.id, assetId: '', kind: 'remote', peer: session.peer, title: session.title, path: session.path, pathName: session.pathName ?? '', transport: session.transport ?? '', via: '', state: 'connecting', detail: '' }, mateOf, replace)
    if (session.transport === 'tailscale') window.setTimeout(refreshVia, 1500)
    if (narrow.value && !mateOf && !replace) drawerOpen.value = false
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
  connect(p.asset, p.fingerprint, p.path, p.files, undefined, p.mateOf, p.replace)
}

// 首次连接时改选路径：按新路径重新取一次指纹，不发送凭据。
function choosePath(path: string) {
  const p = hostKeyPrompt.value
  if (!p || path === p.path) return
  connect(p.asset, undefined, path, p.files, undefined, p.mateOf, p.replace)
}

function retry() {
  const f = failure.value
  if (f) connect(f.asset, undefined, undefined, f.files, undefined, f.mateOf, f.replace)
}

async function closeTab(tab: Tab) {
  // 双栏的标签连右边那一栏一起关。
  const mate = tab.kind === FILES ? mateFor(tab) : undefined
  if (tab.kind === FILES) {
    // 文件标签没有会丢的东西，只有正在上传时才问。
    if (
      (filePanes.get(tabKey(tab))?.busy() || (mate && filePanes.get(tabKey(mate))?.busy())) &&
      !(await confirm({ title: `关闭"${tab.title}"的文件？`, content: '还有传输任务没完成，关闭后会中断。下次打开这台主机的文件时可以接着传。', confirmText: '关闭', danger: true }))
    )
      return
  } else if (
    // 接入着另一台 Agent 上的会话：关掉只是不再接入，那边的会话继续，不用问。
    tab.kind !== PEER &&
    tab.state === 'open' &&
    !(await confirm({
      title: `关闭"${tab.title}"？`,
      // 另一台 Agent 的终端（新方式）是那台机器自己的会话：那边有人在用时关掉这里只是离开。
      content:
        tab.kind === 'remote' && tab.peer
          ? '那台机器上没有别人在用这个终端时，它会随之结束；有人在用时留给那边继续使用。'
          : tab.opener
            ? '这会结束这个终端。它是另一台 Agent 打开的，那台 Agent 上的标签也会显示会话已结束。'
            : '这会结束这个 SSH 会话。',
      confirmText: '关闭会话',
      danger: true,
    }))
  )
    return
  const at = shownTabs.value.indexOf(tab)
  for (const t of mate ? [mate, tab] : [tab]) {
    cancelAuto(t)
    try {
      await api.closeSession(t.id)
    } catch {
      /* 会话已不存在 */
    }
    if (isTerm(t)) dropTerm(t)
    else {
      const i = tabs.value.indexOf(t)
      if (i >= 0) tabs.value.splice(i, 1)
    }
    panes.delete(t.id)
    filePanes.delete(tabKey(t))
  }
  // at 是关之前量的：那时它还是并排里的依附者（不在标签栏上）的话是 -1，按 0 算。
  if (activeTab.value === tab.id) activeTab.value = shownTabs.value[Math.max(0, Math.min(at, shownTabs.value.length - 1))]?.id ?? ''
}

// 从界面上拿掉一个终端面板。并排时其余面板留在原标签里：拿掉的是主，下一个面板接替它；
// 拿掉的面板有焦点，焦点交给相邻的面板。
function dropTerm(t: Tab) {
  const host = hostOf(tabs.value, t)
  const members = termsOf(host)
  const i = members.indexOf(t)
  const next = members[i + 1] ?? members[i - 1]
  const hadFocus = focusedOf(host) === t
  const heir = detach(tabs.value, t, tabKey)
  if (heir) {
    heir.layer = layerKey(t)
    heir.split = t.split
    heir.focus = hadFocus ? heir.id : t.focus
    if (activeTab.value === t.id) activeTab.value = heir.id
  } else if (host !== t && hadFocus) host.focus = next?.id
}

// 关闭标签栏上的一个标签。里面并排着几个终端时一起关，只问一次。
async function closeGroup(t: Tab) {
  const members = isTerm(t) ? termsOf(t) : [t]
  if (members.length < 2) return closeTab(t)
  const key = layerKey(t)
  const live = members.filter((p) => p.state === 'open').length
  if (
    live &&
    !(await confirm({
      title: `关闭这 ${members.length} 个终端？`,
      content: live === members.length ? `这会结束这个标签里的 ${live} 个会话。` : `这会结束这个标签里还在运行的 ${live} 个会话。`,
      confirmText: '全部关闭',
      danger: true,
    }))
  )
    return
  // 等确认的时候标签里可能变了（新面板连上了、有面板自动重连换了会话、主换了人）：按现在的算。
  const host = shownTabs.value.find((x) => layerKey(x) === key)
  if (!host) return
  const now = termsOf(host)
  const at = shownTabs.value.indexOf(host)
  const wasActive = activeTab.value === host.id
  // 先一次从界面上拿掉，再去结束会话：中间不留"主没了、依附者还挂着"的状态。
  // 这之后才连上的面板找不到这个标签，会各自成为新标签，不会看不见。
  for (const p of now) {
    cancelAuto(p)
    const i = tabs.value.indexOf(p)
    if (i >= 0) tabs.value.splice(i, 1)
    panes.delete(p.id)
  }
  if (wasActive) activeTab.value = shownTabs.value[Math.max(0, Math.min(at, shownTabs.value.length - 1))]?.id ?? ''
  await Promise.all(now.map((p) => api.closeSession(p.id).catch(() => {})))
}

function reconnect(tab: Tab) {
  const asset = assets.value.find((a) => a.id === tab.assetId)
  if (!asset && tab.path !== LOCAL && tab.kind !== 'remote' && !tab.node) return void message.error('这条资产已不存在')
  cancelAuto(tab)
  if (tab.kind === FILES) {
    // 文件标签原地换一个会话：面板留着，没传完的任务接着传。
    tab.retries = 0
    return void autoReconnect(tab)
  }
  if (tab.kind === PEER) {
    // 接入的会话：重新接入对方的同一个会话，不是新开一个 shell。旧的那次接入先收掉。
    const i = tabs.value.indexOf(tab)
    if (i >= 0) dropTerm(tab)
    panes.delete(tab.id)
    api.closeSession(tab.id).catch(() => {})
    if (tab.peer) attachPeer(tab.path, tab.peer)
    return
  }
  if (tab.mateOf || termsOf(tab).length > 1) {
    // 并排着的面板：先连上再原位替换，位置不变，别的面板不受影响。
    // 单独一个面板的标签还是下面的老办法（先关掉再连），不改它的行为。
    if (asset) connect(asset, undefined, undefined, false, undefined, undefined, tab)
    else if (tab.kind === 'remote') connectRemote(tab.path, undefined, tab)
    else connectLocal(undefined, tab)
    return
  }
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
const AUTO_STOP = new Set(['UNAUTHORIZED', 'VAULT_LOCKED', 'HOST_KEY_UNKNOWN', 'HOST_KEY_MISMATCH', 'AUTH_FAILED', 'NOT_FOUND', 'LOCAL_SHELL_DISABLED', 'REMOTE_SHELL_DISABLED', 'FILE_NO_SFTP'])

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
  // 接入着另一台 Agent 上的会话：断线后的重新接上在 Agent 里做。到了这里说明它确实结束了
  // （对方的会话没了、对方不再允许），不能替用户新开一个 shell。
  if (tab.kind === PEER) return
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
  if (i < 0 || (!asset && !local && !remote && !tab.node)) return
  tab.autoNote = tab.retries ? `正在重新连接（第 ${tab.retries}/${AUTO_MAX} 次）…` : '正在重新连接…'
  try {
    const { cols, rows } = estimateSize()
    // 文件会话：先关掉旧的再开新的，旧会话留下的没完成的任务才会交给新的。
    if (tab.kind === FILES) await api.closeSession(tab.id).catch(() => {})
    // 沿用原来的路径：自动重连不该悄悄换一条路。
    const { session } = asset
      ? tab.kind === FILES
        ? await api.openFiles(asset.id, undefined, tab.path)
        : await api.openSession(asset.id, cols, rows, undefined, tab.path)
      : remote
        ? await api.openRemoteSession(tab.path, cols, rows)
        : tab.node
          ? await api.openNodeFiles(tab.node)
          : tab.kind === FILES
          ? await api.openLocalFiles()
          : await api.openLocalSession(cols, rows)
    const at = tabs.value.indexOf(tab)
    if (at < 0) {
      // 等待期间用户关掉了这个标签。
      api.closeSession(session.id).catch(() => {})
      return
    }
    if (tab.kind === FILES) {
      // 原地换成新的会话。上一个会话留下的没完成的任务，Agent 会交给新的会话。
      const old = tab.id
      Object.assign(tab, { id: session.id, path: session.path, pathName: session.pathName ?? '', transport: session.transport ?? '', via: session.via ?? '', state: 'connecting', detail: '', autoNote: '', openedAt: undefined })
      if (activeTab.value === old) activeTab.value = session.id
      return
    }
    const fresh: Tab = {
      id: session.id,
      assetId: asset?.id ?? '',
      kind: session.kind ?? '',
      dir: tab.dir,
      title: session.title,
      path: session.path,
      pathName: session.pathName ?? '',
      transport: session.transport ?? '',
      via: session.via ?? '',
      state: 'connecting',
      detail: '',
      retries: tab.retries,
    }
    swapTerm(tab, fresh)
    message.info(`"${fresh.title}" 的连接中断过，已重新连接。这是一个新的终端。`, { duration: 6000 })
  } catch (e) {
    const err = e as ApiError
    if (tabs.value.indexOf(tab) < 0) return
    if (tab.kind === FILES && !tab.retries) {
      // 用户手动点的重新连接。
      tab.autoNote = `重新连接失败：${err.message}`
      if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
      return
    }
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
  const far = t.kind === 'remote' || t.kind === PEER || !!t.node
  if (far && t.transport === 'relay') return '远程 · Relay'
  if (far && t.transport !== 'tailscale') return '远程'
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

// 顶栏"Relay 管理"按钮：保险库已解锁、Relay 已配置且不是 Tailscale 时才显示。
const showRelayAdminBtn = computed(() => showRelayAdminButton(props.status))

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
const liveAssets = computed(() => new Set(tabs.value.filter((t) => t.state === 'open' && t.kind !== FILES).map((t) => t.assetId)))

// 当前终端标签对应的资产：顶栏上的"文件"按钮打开它的文件，走和终端相同的路径。
const activeAsset = computed(() => {
  const t = activePane.value
  if (!t || t.kind || !t.assetId) return null
  const asset = assets.value.find((a) => a.id === t.assetId)
  return asset ? { asset, path: t.path } : null
})
// 当前标签是不是终端（SSH、本机或远程终端）：是的话顶栏显示复制按钮。文件标签没有终端。
const activeTerminal = computed(() => !!activeHost.value && isTerm(activeHost.value))
const liveRemotes = computed(() => new Set(tabs.value.filter((t) => t.state === 'open' && t.kind === 'remote').map((t) => t.path)))
const localLive = computed(() => tabs.value.some((t) => t.state === 'open' && t.path === LOCAL && t.kind !== FILES))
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
          <IconBtn v-if="status.unlocked" label="会话管理" :accent="!!sessionsTarget" @click="openSessions(LOCAL_TARGET)"><List :size="16" /></IconBtn>
          <IconBtn label="设置" @click="settingsSection = 'appearance'"><Settings :size="16" /></IconBtn>
          <IconBtn v-if="showRelayAdminBtn" label="Relay 管理" :accent="relayAdminOpen" @click="openRelayAdmin"><Server :size="16" /></IconBtn>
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
            <section v-if="(status.localShell || termRemotes.length) && !search">
              <div class="group fixed"><span class="gname">终端</span></div>
              <ul>
                <li v-if="status.localShell" :class="{ busy: connecting === LOCAL }" tabindex="0" @dblclick="connectLocal()" @keydown.enter.self="connectLocal()">
                  <span class="avatar" :class="{ live: localLive }">
                    <LoaderCircle v-if="connecting === LOCAL" :size="15" class="spin" />
                    <SquareTerminal v-else :size="15" />
                  </span>
                  <div class="meta">
                    <div class="name">本机终端</div>
                    <div class="addr">Agent 所在机器的 shell 和文件</div>
                  </div>
                  <span class="row-actions" @dblclick.stop>
                    <IconBtn label="打开本机的文件" small :disabled="!!connecting" @click="connectLocalFiles()"><FolderOpen :size="13" /></IconBtn>
                    <IconBtn label="打开" small :disabled="!!connecting" @click="connectLocal()"><Play :size="13" /></IconBtn>
                  </span>
                </li>
                <li
                  v-for="r in termRemotes"
                  :key="r.node"
                  :class="{ busy: connecting === 'remote:' + r.node }"
                  tabindex="0"
                  @dblclick="r.shell ? connectRemote(r.node) : openSessions(r.node)"
                  @keydown.enter.self="r.shell ? connectRemote(r.node) : openSessions(r.node)"
                >
                  <span class="avatar" :class="{ live: liveRemotes.has(r.node) }">
                    <LoaderCircle v-if="connecting === 'remote:' + r.node" :size="15" class="spin" />
                    <SquareTerminal v-else :size="15" />
                  </span>
                  <div class="meta">
                    <div class="name">{{ r.name }}</div>
                    <div class="addr">{{ r.shell ? `另一台 Agent 所在机器的 shell${r.files ? '和文件' : ''}` : '另一台 Agent，可以查看和接入它的会话' }}</div>
                  </div>
                  <span class="row-actions" @dblclick.stop>
                    <IconBtn label="查看这台 Agent 的会话" small @click="openSessions(r.node)"><List :size="13" /></IconBtn>
                    <IconBtn v-if="r.shell && r.files" label="打开这台机器的文件" small :disabled="!!connecting" @click="connectNodeFiles(r.node)"><FolderOpen :size="13" /></IconBtn>
                    <IconBtn v-if="r.shell" label="打开" small :disabled="!!connecting" @click="connectRemote(r.node)"><Play :size="13" /></IconBtn>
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
                <template v-for="a in g.assets" :key="a.id">
                <li
                  v-if="a.kind"
                  :class="{ busy: forwardBusy === a.id }"
                  tabindex="0"
                  :title="forwardTitle(a)"
                  @dblclick="toggleForward(a)"
                  @keydown.enter.self="toggleForward(a)"
                  @contextmenu="assetMenu($event, a)"
                >
                  <span class="avatar" :class="{ live: forwards[a.id]?.state === 'listening', bad: forwards[a.id]?.state === 'error' }">
                    <LoaderCircle v-if="forwardBusy === a.id" :size="15" class="spin" />
                    <ArrowLeftRight v-else :size="15" />
                  </span>
                  <div class="meta">
                    <div class="name">{{ a.name }}<span v-if="forwards[a.id]?.lan" class="tag lan" title="已开给局域网">局域网</span></div>
                    <div class="addr">{{ forwardLine(a) }}</div>
                    <div class="addr note" :class="{ bad: forwards[a.id]?.state === 'error' || !!forwards[a.id]?.lastError }">{{ forwardNote(a) }}</div>
                  </div>
                  <span class="row-actions" @dblclick.stop>
                    <IconBtn label="编辑" small @click="editing = a"><Pencil :size="13" /></IconBtn>
                    <IconBtn v-if="forwardURL(a)" label="在浏览器打开" small @click="openForward(a)"><ExternalLink :size="13" /></IconBtn>
                    <IconBtn label="复制本机地址" small @click="copyForward(a)"><Copy :size="13" /></IconBtn>
                    <IconBtn :label="forwards[a.id]?.state === 'listening' ? '停止转发' : '启动转发'" small :disabled="!!forwardBusy" @click="toggleForward(a)">
                      <Square v-if="forwards[a.id]?.state === 'listening'" :size="13" />
                      <Play v-else :size="13" />
                    </IconBtn>
                  </span>
                </li>
                <li
                  v-else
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
                    <IconBtn label="打开文件" small :disabled="!!connecting" @click="connect(a, undefined, undefined, true)"><FolderOpen :size="13" /></IconBtn>
                    <IconBtn label="连接" small :disabled="!!connecting" @click="connect(a)"><Play :size="13" /></IconBtn>
                  </span>
                </li>
                </template>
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
            v-for="t in shownTabs"
            :key="layerKey(t)"
            class="tab"
            role="tab"
            tabindex="0"
            :class="{ active: t.id === activeTab }"
            :aria-selected="t.id === activeTab"
            :title="t.detail"
            @click="activeTab = t.id"
            @keydown.enter.self="activeTab = t.id"
            @auxclick.middle="closeGroup(t)"
          >
            <span class="dot" :class="{ ok: t.state === 'open', warn: t.state === 'connecting', bad: t.state === 'exited' || t.state === 'lost' }" />
            <FolderOpen v-if="t.kind === FILES" :size="13" class="kind" aria-label="文件" />
            <span class="title">{{ t.title }}<template v-if="t.kind === FILES && t.split && mateFor(t)"> ⇄ {{ mateFor(t)!.title }}</template><template v-else-if="isTerm(t) && termsOf(t).length > 1"> +{{ termsOf(t).length - 1 }}</template></span>
            <span class="path" :class="{ relay: t.path !== 'direct' }" :title="pathTitle(t)">{{ pathLabel(t) }}</span>
            <button class="icon-btn small close" aria-label="关闭会话" title="关闭会话" @click.stop="closeGroup(t)"><X :size="13" /></button>
          </div>
        </div>
        <IconBtn v-if="activeTerminal" label="复制选中内容" @click="copyTermSelection"><Copy :size="16" /></IconBtn>
        <IconBtn v-if="activeTerminal" label="分屏：在右边再开一个终端" :accent="!!activeHost?.split" @click="splitTerm"><Columns2 :size="16" /></IconBtn>
        <IconBtn v-if="activeAsset" label="打开这台主机的文件" :disabled="!!connecting" @click="connect(activeAsset.asset, undefined, activeAsset.path, true)">
          <LoaderCircle v-if="connecting === activeAsset.asset.id" :size="16" class="spin" />
          <FolderOpen v-else :size="16" />
        </IconBtn>
      </div>
      <div ref="stage" class="stage">
        <div v-for="t in shownTabs" v-show="t.id === activeTab" :key="layerKey(t)" class="layer">
          <div v-if="t.kind === FILES" class="duo" :class="{ split: t.split }">
            <div v-for="p in panesOf(t)" :key="tabKey(p)" class="half">
              <FilePane
                :ref="(el) => el && filePanes.set(tabKey(p), el as InstanceType<typeof FilePane>)"
                :session-id="p.id"
                :active="t.id === activeTab && p === t"
                :start-dir="p.dir"
                :endpoint="endpointOf(p)"
                :endpoint-name="p.title"
                :other="otherOf(t, p)"
                @state="(s, d, abnormal) => onPaneState(p, s, d, abnormal)"
                @dir="(d) => (p.dir = d)"
                @auth="emit('refresh')"
                @send="(clip) => sendAcross(t, p, clip)"
              >
                <template #bar-extra>
                  <IconBtn v-if="p === t" :label="t.split ? '收起右边一栏' : '双栏：在右边再打开一个地方，两边互相传文件'" :accent="t.split" @click="toggleSplit(t)">
                    <Columns2 :size="16" />
                  </IconBtn>
                  <template v-else>
                    <IconBtn label="这一栏换一个地方" @click="closeTab(p)"><Replace :size="16" /></IconBtn>
                    <IconBtn label="收起这一栏" @click="closeSplit(t)"><X :size="16" /></IconBtn>
                  </template>
                </template>
                <template #banner-actions>
                  <template v-if="p.state === 'exited' || p.state === 'lost'">
                    <span v-if="p.autoNote" class="auto-note">{{ p.autoNote }}</span>
                    <NButton v-if="p.retryTimer" size="small" quaternary @click="cancelAuto(p)">取消自动重连</NButton>
                    <NButton size="small" type="primary" @click="reconnect(p)">{{ p.retryTimer ? '立即重连' : '重新连接' }}</NButton>
                    <NButton size="small" quaternary @click="closeTab(p)">{{ p === t ? '关闭标签' : '关闭这一栏' }}</NButton>
                  </template>
                </template>
              </FilePane>
            </div>
            <div v-if="t.split && !mateFor(t)" class="half">
              <EndpointPicker :assets="sshAssets" :local="!!status.localShell" :remotes="remotes.filter((r) => r.shell && r.files)" :busy="connecting" @pick="(x) => openMate(t, x)" @close="t.split = false" />
            </div>
          </div>
          <div v-else class="term-row">
            <div v-for="p in termsOf(t)" :key="tabKey(p)" class="cell" :class="{ focused: termsOf(t).length > 1 && focusedOf(t) === p }">
              <!-- 标题行不抢键盘焦点：点它只是把焦点交给这个终端。 -->
              <div v-if="termsOf(t).length > 1" class="cell-head" @mousedown.prevent="focusPane(t, p)">
                <span class="dot" :class="{ ok: p.state === 'open', warn: p.state === 'connecting', bad: p.state === 'exited' || p.state === 'lost' }" />
                <span class="title" :title="p.detail">{{ p.title }}</span>
                <span v-if="p.role === 'view'" class="viewing" title="这个终端正由另一处控制，这里只能看">旁观</span>
                <span class="path" :class="{ relay: p.path !== 'direct' }" :title="pathTitle(p)">{{ pathLabel(p) }}</span>
                <button class="icon-btn small" aria-label="关闭这个终端" title="关闭这个终端" @click.stop="closeTab(p)"><X :size="13" /></button>
              </div>
              <div class="cell-body">
                <TerminalPane
                  :ref="(el) => el && panes.set(p.id, el as InstanceType<typeof TerminalPane>)"
                  :session-id="p.id"
                  :active="t.id === activeTab"
                  :focused="t.id === activeTab && focusedOf(t) === p"
                  @focus="t.focus = p.id"
                  @role="(control) => onRole(p, control)"
                  @state="(s, d, abnormal) => onPaneState(p, s, d, abnormal)"
                  @net="(s) => onNet(p, s)"
                >
                  <template #banner-actions>
                    <template v-if="p.state === 'exited' || p.state === 'lost'">
                      <span v-if="p.autoNote" class="auto-note">{{ p.autoNote }}</span>
                      <NButton v-if="p.retryTimer" size="small" quaternary @click="cancelAuto(p)">取消自动重连</NButton>
                      <NButton size="small" type="primary" @click="reconnect(p)">{{ p.retryTimer ? '立即重连' : '重新连接' }}</NButton>
                      <NButton size="small" quaternary @click="closeTab(p)">{{ termsOf(t).length > 1 ? '关闭这个终端' : '关闭标签' }}</NButton>
                    </template>
                  </template>
                </TerminalPane>
              </div>
            </div>
            <div v-if="t.split" class="cell">
              <EndpointPicker mode="terminal" :assets="sshAssets" :local="!!status.localShell" :remotes="remotes.filter((r) => r.shell)" :opened="adoptable(t)" :busy="connecting" @pick="(x) => openPane(t, x)" @close="closePicker(t)" />
            </div>
          </div>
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
            <p>双击左侧的资产，或选中后按回车。右键可以打开它的文件。</p>
          </template>
          <p class="keys">
            复制 <kbd>Ctrl</kbd><kbd>Shift</kbd><kbd>C</kbd> · 粘贴 <kbd>Ctrl</kbd><kbd>Shift</kbd><kbd>V</kbd>
            <span class="muted">（macOS 用 ⌘C / ⌘V）</span>
          </p>
        </div>
      </div>
      <footer class="statusbar">
        <span v-if="status.online && status.vaultVia === 'relay'" class="item" title="直连 Vaultwarden 不通，现在经 Relay 中转；直连恢复后自动换回"><span class="dot ok" />保险库在线（经 Relay）</span>
        <span v-else-if="status.online" class="item" title="本机连得上 Vaultwarden，可以修改资产"><span class="dot ok" />保险库在线</span>
        <a v-else href="#" class="item" :title="`${status.offlineReason || '本机连不上 Vaultwarden'}。只能用本地缓存，不能修改；点这里重试`" @click.prevent="sync">
          <span class="dot warn" />{{ syncing ? '正在重连…' : '保险库离线（只读）· 点此重试' }}
        </a>
        <span class="item">上次同步 {{ lastSync }}</span>
        <a v-if="status.forwards && status.unlocked" href="#" class="item" title="这台 Agent 上正在运行的端口转发，点开查看和启停。有转发在运行时不会自动更新重启" @click.prevent="openSessions(LOCAL_TARGET, 'forwards')"><ArrowLeftRight :size="12" />{{ status.forwards }} 条转发</a>
        <span v-else-if="status.forwards" class="item" title="这台 Agent 上正在运行的端口转发。有转发在运行时不会自动更新重启"><ArrowLeftRight :size="12" />{{ status.forwards }} 条转发</span>
        <NPopover v-if="activeNet" trigger="click" placement="top-start" :show-arrow="false" style="padding: 0">
          <template #trigger>
            <a href="#" class="item net" :class="{ stale: activeNet.stale }" title="这个终端的连接情况，点开看详情" @click.prevent>
              <span v-if="activeNet.level" class="dot" :class="activeNet.level" />
              <span class="net-path">{{ activeNet.label }}</span>
              <span v-if="activeNet.s.rttMs != null" class="num" :class="activeNet.level">{{ fmtMs(activeNet.s.rttMs) }}</span>
              <span class="num net-rate">↑ {{ fmtRate(activeNet.s.up) }}</span>
              <span class="num net-rate">↓ {{ fmtRate(activeNet.s.down) }}</span>
            </a>
          </template>
          <div class="net-pop">
            <div class="net-title">{{ activeNet.tab.title }} 的连接情况</div>
            <p v-if="activeNet.stale" class="callout warn">有一会儿没有收到 Agent 的数据了，下面是最后一次的数字。</p>
            <dl>
              <dt>路径</dt>
              <dd>{{ activeNet.route }}</dd>
              <template v-if="!activeNet.local">
                <dt>延迟</dt>
                <dd>
                  <template v-if="activeNet.s.rttMs != null">
                    到{{ activeNet.tab.kind === 'remote' ? '那台 Agent' : '主机' }}
                    <span class="num" :class="activeNet.level">{{ fmtMs(activeNet.s.rttMs) }}</span>
                    <span class="muted">（最大 {{ fmtMs(activeNet.n.rttMax) }}）</span>
                  </template>
                  <span v-else class="muted">还没有量到，连上后几秒内会有</span>
                  <template v-if="activeNet.viaNode && activeNet.tab.kind !== 'remote' && activeNet.s.tunnelMs != null">
                    <br />本机 ↔ {{ activeNet.nodeName }} <span class="num">{{ fmtMs(activeNet.s.tunnelMs) }}</span>
                    <template v-if="activeNet.far != null">
                      <br />{{ activeNet.nodeName }} ↔ 主机 约 <span class="num">{{ fmtMs(activeNet.far) }}</span>
                    </template>
                  </template>
                </dd>
              </template>
              <dt>速率</dt>
              <dd>
                <span class="num">↑ {{ fmtRate(activeNet.s.up) }}</span>
                <span class="num"> ↓ {{ fmtRate(activeNet.s.down) }}</span>
                <span class="muted">（最高 ↑ {{ fmtRate(activeNet.n.upPeak) }} ↓ {{ fmtRate(activeNet.n.downPeak) }}）</span>
              </dd>
              <dt>累计</dt>
              <dd>
                <span class="num">发送 {{ fmtBytes(activeNet.s.bytesIn) }}，接收 {{ fmtBytes(activeNet.s.bytesOut) }}</span>
              </dd>
              <dt>时长</dt>
              <dd>已连接 {{ activeNet.elapsed }}</dd>
              <template v-if="!activeNet.local">
                <dt>连接质量</dt>
                <dd>
                  {{ activeNet.s.reconnects ? `中断后自己接上 ${activeNet.s.reconnects} 次` : '没有中断过' }}
                  <template v-if="activeNet.n.vias.length > 1">
                    <br />路径变化：
                    <span v-for="(v, i) in activeNet.n.vias" :key="v.at" class="num">
                      <template v-if="i"> → </template>{{ clock(v.at) }} {{ viaText(v.via) }}
                    </span>
                  </template>
                </dd>
              </template>
            </dl>
            <p class="hint">
              延迟用 SSH 连接自己的保活请求来量，每 10 秒一次，不在主机上执行任何命令。<template v-if="activeNet.far != null">出口节点到主机这一段是两个数相减算出来的。</template>
              <a v-if="!activeNet.local" href="#" @click.prevent="settingsSection = 'diag'">打开网络诊断</a>
            </p>
          </div>
        </NPopover>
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
      :offline-reason="status.offlineReason"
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
      @relay-admin="openRelayAdmin"
    />
    <RelayAdminDialog :show="relayAdminOpen" @close="relayAdminOpen = false" @refresh="emit('refresh')" />

    <SessionsDialog
      ref="sessionsDlg"
      :show="!!sessionsTarget"
      :target="sessionsView ?? LOCAL_TARGET"
      :remotes="remotes"
      :local="localViews"
      :view="sessionsViewTab"
      :forwards="forwardRowsView"
      :forward-busy="forwardBusy"
      @update:view="(v) => (sessionsViewTab = v)"
      @start-forward="startForwardRow"
      @stop-forward="stopForwardRow"
      @copy-forward="copyForwardRow"
      @open-forward="openForwardRow"
      @start-remote-forward="(node, name, f) => setRemoteForward(node, name, f, true)"
      @stop-remote-forward="(node, name, f) => setRemoteForward(node, name, f, false)"
      @update:target="selectSessionsTarget"
      @close="sessionsTarget = null"
      @goto="gotoSession"
      @take="takeSession"
      @close-session="closeSession"
      @attach="attachPeer"
      @end="endPeer"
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
        <header><h2>{{ failureView.files ? '打开' : '连接' }} {{ failureView.asset.name }} {{ failureView.files ? '的文件失败' : '失败' }}</h2></header>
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
.side-inner { width: var(--side-w); height: 100%; display: flex; flex-direction: column; container-type: inline-size; }
.bench.closed .side { width: 0; }
.bench.dragging .side, .bench.dragging .main { transition: none; }
.bench.dragging { cursor: col-resize; user-select: none; }
.resizer { position: absolute; top: 0; right: 0; bottom: 0; width: 6px; cursor: col-resize; z-index: 2; }
.resizer::after { content: ''; position: absolute; top: 0; bottom: 0; right: 2px; width: 2px; border-radius: 2px; background: transparent; transition: background 0.15s; }
.resizer:hover::after, .bench.dragging .resizer::after { background: var(--accent); }

.side header { display: flex; align-items: center; gap: 2px; padding: 12px 8px 8px 14px; }
.side header strong { margin-left: 8px; font-size: 14px; font-weight: 600; letter-spacing: 0.01em; }
/* 顶部最多有五个按钮。侧栏拉到最窄时放不下名称：标志不许被挤扁，名称让出位置。 */
.side header > svg { flex: none; }
@container (max-width: 266px) {
  .side header strong { display: none; }
}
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
.addr.note { font-family: inherit; }
.addr.note.bad { color: var(--warn); }
.avatar.bad { color: var(--danger); }
.tag { margin-left: 6px; padding: 0 5px; border-radius: 4px; font-size: 10.5px; font-weight: 500; vertical-align: 1px; }
.tag.lan { color: var(--warn); box-shadow: inset 0 0 0 1px currentColor; }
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
.tab .kind { flex: none; margin: 0 -3px; color: var(--accent); }
.tab .close { opacity: 0; }
.tab:hover .close, .tab.active .close, .tab .close:focus-visible { opacity: 1; }
@keyframes tab-in { from { opacity: 0; transform: translateY(3px); } }

.stage { flex: 1; min-height: 0; position: relative; }
.layer { position: absolute; inset: 0; }
/* 文件标签：一栏或左右两栏。窄屏时两栏上下排。 */
.duo { position: absolute; inset: 0; display: flex; }
.duo .half { position: relative; flex: 1 1 0; min-width: 0; min-height: 0; }
.duo .half + .half { border-left: 1px solid var(--line); }
.narrow .duo { flex-direction: column; }
/* 终端并排：等宽的几格，每格上面一行标题（只有一格时没有）。 */
.term-row { position: absolute; inset: 0; display: flex; }
.term-row .cell { position: relative; flex: 1 1 0; min-width: 0; min-height: 0; display: flex; flex-direction: column; }
.term-row .cell + .cell { border-left: 1px solid var(--line); }
.term-row .cell-body { position: relative; flex: 1; min-height: 0; }
.cell-head {
  flex: none; display: flex; align-items: center; gap: 6px;
  height: 28px; padding: 0 6px 0 12px;
  border-bottom: 1px solid var(--line); background: var(--panel);
  color: var(--muted); font-size: 12px; cursor: default; user-select: none;
}
.cell-head .title { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 500; }
.cell-head .path { flex: none; font-size: 11px; line-height: 17px; padding: 0 7px; border-radius: 999px; background: var(--hover); color: var(--muted); }
.cell-head .path.relay { background: var(--accent-soft); color: var(--accent); }
.cell.focused .cell-head { color: var(--text); box-shadow: inset 0 -2px 0 var(--accent); }
.cell-head .viewing { flex: none; font-size: 11px; line-height: 17px; padding: 0 7px; border-radius: 999px; background: color-mix(in srgb, var(--warn) 16%, var(--panel)); color: var(--warn); }
.narrow .duo .half + .half { border-left: 0; border-top: 1px solid var(--line); }
.auto-note { flex: 1 1 16em; font-size: 12px; opacity: 0.85; margin-right: 4px; }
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
.statusbar .net { gap: 8px; }
.statusbar .net.stale { opacity: 0.55; }
.statusbar .num { font-variant-numeric: tabular-nums; }
.statusbar .num.warn { color: var(--warn); }
.statusbar .num.bad { color: var(--danger); }
.statusbar .dot.bad { background: var(--danger); }
.bench.narrow .statusbar .net-rate { display: none; }
.net-pop { width: 340px; max-width: 80vw; padding: 12px 14px; font-size: 13px; }
.net-pop .net-title { font-weight: 600; margin-bottom: 8px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.net-pop dl { display: grid; grid-template-columns: 64px 1fr; gap: 8px 12px; margin: 0; }
.net-pop dt { color: var(--muted); }
.net-pop dd { margin: 0; min-width: 0; overflow-wrap: anywhere; }
.net-pop .num { font-variant-numeric: tabular-nums; }
.net-pop .num.warn { color: var(--warn); }
.net-pop .num.bad { color: var(--danger); }
.net-pop .muted { color: var(--muted); }
.net-pop .hint { margin: 10px 0 0; }
.net-pop .callout { margin: 0 0 8px; }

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
