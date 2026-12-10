<script setup lang="ts">
import { computed, h, nextTick, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch, type Component } from 'vue'
import { NButton, NCheckbox, NDropdown, NInput, NInputNumber, NModal, useMessage, type DropdownOption, type InputInst } from 'naive-ui'
import {
  ArrowLeftToLine,
  ArrowRightToLine,
  ArrowUp,
  ClipboardPaste,
  Copy,
  Download,
  Eye,
  EyeOff,
  File as FileIcon,
  Folder,
  FolderPlus,
  FolderUp,
  House,
  Info,
  Link,
  LoaderCircle,
  Pause,
  Pencil,
  Play,
  RefreshCw,
  RotateCcw,
  Trash,
  Upload,
  X,
} from '@lucide/vue'
import { ApiError, fileApi, streamURL, type ConflictChoice, type FileEntry, type FileJob, type JobAction, type JobConflict } from '../api'
import { DRAG_TYPE, fileClip, fileDrag, type FileClip } from '../fileClip'
import { exitAbnormal } from '../exitState'
import { useConfirm } from '../ui'
import IconBtn from './IconBtn.vue'
import type { PaneState } from './TerminalPane.vue'

// 一个文件标签页：浏览一条资产上的文件，上传、下载、复制、改名、删除、改权限，以及传输任务。
// 文件会话在 Agent 里是一个 kind 为 files 的会话；这里附着它的数据流只为了
// 知道它还在不在（没有终端输出）。接口见 docs/接口与协议.md 第 10 节。

// endpoint 是这个面板看的是哪里的文件（'local' 或 'asset:<ID>'），复制、拖放时用它说明来源。
// other 是双栏时旁边的那一栏：有它才有"复制到另一栏"。
const props = defineProps<{
  sessionId: string
  active: boolean
  startDir?: string
  endpoint: string
  endpointName: string
  other?: { name: string; side: 'left' | 'right' }
}>()
const emit = defineEmits<{
  // 把选中的复制到另一栏的当前目录。
  send: [clip: FileClip]
  state: [state: PaneState, detail: string, abnormal?: boolean]
  // 当前目录变了。上层记着，重新连接后回到同一个目录。
  dir: [path: string]
  // 登录过期或保险库锁了。
  auth: []
}>()

const message = useMessage()
const confirm = useConfirm()
// 重新连接之后文件会话会换一个（sessionId 变），这个组件留着：正在上传的文件还在它手里。
let fs = fileApi(props.sessionId)

// ---- 会话在不在 ----

const banner = ref('')
const notice = ref('')
const alive = ref(false)
let ws: WebSocket | null = null
let disposed = false
let ended = false
let retries = 0
let retryTimer = 0

function attach() {
  if (disposed) return
  emit('state', 'connecting', '')
  const sock = new WebSocket(streamURL(props.sessionId))
  ws = sock
  sock.onopen = () => {
    retries = 0
    banner.value = ''
    notice.value = ''
  }
  sock.onmessage = (ev) => {
    if (typeof ev.data !== 'string') return
    const msg = JSON.parse(ev.data)
    if (msg.t === 'status') {
      alive.value = true
      emit('state', 'open', '')
      if (!loaded.value) go(props.startDir ?? '', true)
      loadJobs().then(scheduleJobs)
    } else if (msg.t === 'notice') {
      notice.value = msg.text ?? ''
    } else if (msg.t === 'exit') {
      ended = true
      alive.value = false
      notice.value = ''
      const detail = msg.error ? msg.error : '已关闭'
      banner.value = `文件会话已结束（${detail}）`
      emit('state', 'exited', detail, exitAbnormal(msg))
    }
  }
  sock.onclose = (ev) => {
    if (ws === sock) ws = null
    if (disposed || ended) return
    if (ev.code === 4404) {
      ended = true
      alive.value = false
      banner.value = '文件会话已不存在（Agent 重启过，或会话已被回收）'
      emit('state', 'lost', banner.value)
      return
    }
    retries += 1
    if (retries > 8) {
      alive.value = false
      banner.value = '与 Agent 的连接已断开'
      emit('state', 'lost', banner.value)
      return
    }
    banner.value = '连接中断，正在重新附着…'
    emit('state', 'connecting', '')
    retryTimer = window.setTimeout(attach, Math.min(500 * 2 ** (retries - 1), 8000))
  }
}

// 换了一个文件会话：接到新的上面，目录和任务重新取一遍。
watch(
  () => props.sessionId,
  (id) => {
    fs = fileApi(id)
    window.clearTimeout(retryTimer)
    const old = ws
    ws = null
    old?.close()
    ended = false
    retries = 0
    alive.value = false
    banner.value = ''
    // 断线之前正在跑的复制任务，换到新的会话上之后自动接着传。上传的由正在送数据的那部分自己接。
    for (const j of jobs.value) if (j.kind === 'copy' && (j.state === 'running' || j.state === 'conflict')) autoResume.add(j.id)
    jobs.value = []
    attach()
    if (loaded.value) go(cwd.value, true)
  },
)

function fail(e: unknown, prefix = '') {
  const err = e as ApiError
  if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') return void emit('auth')
  message.error(prefix + err.message, { duration: 6000, closable: true })
}

// ---- 目录 ----

const cwd = ref('')
const home = ref('')
const entries = shallowRef<FileEntry[]>([])
const truncated = ref(false)
const loading = ref(false)
const loaded = ref(false)
const listError = ref('')
const pathInput = ref('')
const usage = ref<{ total: number; free: number } | null>(null)
let listSeq = 0

function join(dir: string, name: string) {
  return dir.endsWith('/') ? dir + name : dir + '/' + name
}
function parentOf(p: string) {
  const i = p.replace(/\/+$/, '').lastIndexOf('/')
  return i <= 0 ? '/' : p.slice(0, i)
}

async function go(path: string, first = false) {
  const seq = ++listSeq
  loading.value = true
  try {
    const res = await fs.list(path)
    if (seq !== listSeq) return
    const moved = res.path !== cwd.value
    cwd.value = res.path
    home.value = res.home
    pathInput.value = res.path
    entries.value = res.entries ?? []
    truncated.value = res.truncated
    listError.value = ''
    loaded.value = true
    if (moved) {
      selected.clear()
      anchor = ''
      emit('dir', res.path)
      usage.value = null
      fs.usage(res.path).then((u) => seq === listSeq && (usage.value = u), () => {})
    } else {
      for (const n of [...selected]) if (!entries.value.some((e) => e.name === n)) selected.delete(n)
    }
  } catch (e) {
    if (seq !== listSeq) return
    const err = e as ApiError
    // 重新连接后原来的目录可能已经没有了：回到主目录。
    if (first && path) return void go('', true)
    if (!loaded.value) listError.value = err.message
    pathInput.value = cwd.value
    fail(e)
  } finally {
    if (seq === listSeq) loading.value = false
  }
}
const refresh = () => go(cwd.value)

// ---- 显示：隐藏文件、筛选、排序 ----

function readStore(key: string) {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}
const showHidden = ref(readStore('webssh.files.hidden') === '1')
watch(showHidden, (v) => {
  try {
    localStorage.setItem('webssh.files.hidden', v ? '1' : '0')
  } catch {
    /* 只在本次打开期间生效 */
  }
})
const filter = ref('')
type SortKey = 'name' | 'size' | 'mtime'
const sortKey = ref<SortKey>('name')
const sortAsc = ref(true)
function sortBy(k: SortKey) {
  if (sortKey.value === k) sortAsc.value = !sortAsc.value
  else {
    sortKey.value = k
    sortAsc.value = k === 'name'
  }
}

const isDir = (e: FileEntry) => e.type === 'dir' || (e.type === 'link' && !!e.targetDir)
const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' })
const matched = computed(() => {
  const kw = filter.value.trim().toLowerCase()
  const list = entries.value.filter((e) => (showHidden.value || !e.name.startsWith('.')) && (!kw || e.name.toLowerCase().includes(kw)))
  const dir = sortAsc.value ? 1 : -1
  const k = sortKey.value
  return list.sort((a, b) => {
    // 目录始终排在前面。
    const d = Number(isDir(b)) - Number(isDir(a))
    if (d) return d
    const c = k === 'name' ? 0 : k === 'size' ? a.size - b.size : a.mtime - b.mtime
    return (c || collator.compare(a.name, b.name)) * dir
  })
})
// 一次最多画这么多行，再多就让用户用筛选缩小范围。
const ROWS = 2000
const shown = computed(() => (matched.value.length > ROWS ? matched.value.slice(0, ROWS) : matched.value))
const hiddenCount = computed(() => (showHidden.value ? 0 : entries.value.filter((e) => e.name.startsWith('.')).length))

function fmtSize(n: number) {
  if (n < 1024) return `${n} B`
  const u = ['KB', 'MB', 'GB', 'TB', 'PB']
  let i = -1
  do {
    n /= 1024
    i++
  } while (n >= 1024 && i < u.length - 1)
  return `${n >= 100 ? n.toFixed(0) : n.toFixed(1)} ${u[i]}`
}
function fmtTime(ms: number) {
  if (!(ms > 0)) return ''
  const d = new Date(ms)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}
function fmtMode(e: FileEntry) {
  const t = e.type === 'dir' ? 'd' : e.type === 'link' ? 'l' : '-'
  let s = ''
  for (let i = 8; i >= 0; i--) s += e.mode & (1 << i) ? 'rwx'[(8 - i) % 3] : '-'
  return t + s
}

// ---- 选择 ----

const selected = reactive(new Set<string>())
let anchor = ''
const picked = computed(() => matched.value.filter((e) => selected.has(e.name)))

function pick(ev: MouseEvent, e: FileEntry) {
  if (ev.shiftKey && anchor) {
    const names = shown.value.map((x) => x.name)
    const a = names.indexOf(anchor)
    const b = names.indexOf(e.name)
    if (a >= 0 && b >= 0) {
      selected.clear()
      for (const n of names.slice(Math.min(a, b), Math.max(a, b) + 1)) selected.add(n)
      return
    }
  }
  if (ev.metaKey || ev.ctrlKey) {
    if (selected.has(e.name)) selected.delete(e.name)
    else selected.add(e.name)
  } else {
    selected.clear()
    selected.add(e.name)
  }
  anchor = e.name
}

function open(e: FileEntry) {
  if (isDir(e)) go(join(cwd.value, e.name))
  else if (e.type === 'file' || e.type === 'link') download([e])
}

// ---- 下载 ----

// 交给浏览器下载：进度、暂停、续传都用浏览器自己的。单个文件直接下（能续传）；
// 目录或者多项打成一个 zip（边读边打，不能续传）。
function download(list: FileEntry[]) {
  const ok = list.filter((e) => e.type !== 'other')
  if (!ok.length) return
  const a = document.createElement('a')
  if (ok.length === 1 && !isDir(ok[0])) {
    a.href = fs.downloadURL(join(cwd.value, ok[0].name))
    a.download = ok[0].name
  } else {
    const name = ok.length === 1 ? ok[0].name : `${cwd.value.split('/').filter(Boolean).pop() ?? '文件'}-${ok.length}项`
    a.href = fs.archiveURL(ok.map((e) => join(cwd.value, e.name)), name)
    a.download = name + '.zip'
  }
  a.style.display = 'none'
  document.body.appendChild(a)
  a.click()
  a.remove()
}

// ---- 传输任务 ----
//
// 任务在 Agent 那边（文件会话进程里）：复制由它自己搬，上传由这个页面送数据、它记账。
// 这里定时取任务列表来显示；上传的那部分数据在页面手里，所以另有一份"这个页面正在送的批次"。

const jobs = ref<FileJob[]>([])
const autoResume = new Set<string>()
let jobsTimer = 0
let jobsBusy = false
const settled = (s: string) => s === 'done' || s === 'failed' || s === 'canceled'
// 跨机器的任务因为来源断开而中断时，自动接着传过一次的记在这里（任务 → 时间），免得连不上时反复试。
const peerRetry = new Map<string, number>()

async function loadJobs() {
  if (jobsBusy || !alive.value) return
  jobsBusy = true
  try {
    const before = new Map(jobs.value.map((j) => [j.id, j]))
    const list = (await fs.jobs()).jobs
    jobs.value = list
    for (const j of list) {
      if (j.state === 'interrupted' && autoResume.delete(j.id)) {
        // 断线前在传的任务：重新连上以后自动接着传，界面上直接算作在传。
        fs.jobAction(j.id, { action: 'resume' }).catch(() => {})
        j.state = 'running'
      }
    }
    let conflicts = 0
    let touched = false
    for (const j of list) {
      conflicts += j.conflictCount
      const old = before.get(j.id)
      // 来源的连接断了（这一头还好好的）：等一下自动接着传一次，Agent 会重新去连来源。
      if (j.from && j.state === 'interrupted' && old?.state === 'running' && Date.now() - (peerRetry.get(j.id) ?? 0) > 60_000) {
        peerRetry.set(j.id, Date.now())
        window.setTimeout(() => {
          if (disposed || !alive.value) return
          fs.jobAction(j.id, { action: 'resume' }).then(() => loadJobs().then(scheduleJobs), (e) => fail(e, `"${j.name}"没能自动接着传：`))
        }, 2000)
      }
      // 往当前目录里放了东西：刷新一下列表。
      if (j.dest === cwd.value && old && (old.filesDone !== j.filesDone || old.state !== j.state)) touched = true
    }
    if (touched) refresh()
    noteConflicts(conflicts + localConflicts.value.length)
  } catch (e) {
    const code = (e as ApiError).code
    if (code === 'UNAUTHORIZED' || code === 'VAULT_LOCKED') emit('auth')
  } finally {
    jobsBusy = false
    sampleBatches()
  }
}
function scheduleJobs() {
  window.clearTimeout(jobsTimer)
  const active = jobs.value.some((j) => !settled(j.state) && j.state !== 'interrupted' && j.state !== 'paused') || batches.size > 0
  jobsTimer = window.setTimeout(async () => {
    await loadJobs()
    if (!disposed) scheduleJobs()
  }, active ? 1000 : 5000)
}

async function jobDo(j: FileJob, a: JobAction) {
  try {
    await fs.jobAction(j.id, a)
  } catch (e) {
    fail(e)
  }
  loadJobs().then(scheduleJobs)
}

function pauseJob(j: FileJob) {
  const b = batches.get(j.id)
  if (b) {
    b.state = 'paused'
    b.ctrl.abort()
  }
  jobDo(j, { action: 'pause' })
}
function resumeJob(j: FileJob) {
  if (j.kind === 'copy') return void jobDo(j, { action: j.state === 'failed' ? 'retry' : 'resume' })
  const b = batches.get(j.id)
  if (b) runBatch(b)
  // 数据不在这个页面手里了（刷新过，或者是上次留下的）：重新选同一批文件。
  else reselect.value = j
}
async function cancelJob(j: FileJob) {
  if (!(await confirm({ title: `取消"${j.name}"？`, content: '已经传完的文件留着，传了一半的会清掉。', confirmText: '取消任务', cancelText: '不取消', danger: true }))) return
  const b = batches.get(j.id)
  if (b) {
    b.state = 'stopped'
    b.ctrl.abort()
    batches.delete(j.id)
    dropLocalConflicts(b)
  }
  jobDo(j, { action: 'cancel' })
}
async function removeJob(j: FileJob) {
  try {
    await fs.removeJob(j.id)
  } catch {
    /* 已经不在了 */
  }
  batches.delete(j.id)
  loadJobs()
}
function clearJobs() {
  jobs.value.filter((j) => settled(j.state) && !(j.state === 'failed' && j.filesFailed)).forEach(removeJob)
}

function jobPercent(j: FileJob) {
  const b = batches.get(j.id)
  const done = b && b.state === 'running' ? Math.max(b.bytes, j.bytesDone) : j.bytesDone
  if (j.state === 'done') return 100
  if (j.bytesTotal > 0) return Math.min(100, (done / j.bytesTotal) * 100)
  return j.filesTotal ? Math.min(100, (j.filesDone / j.filesTotal) * 100) : 0
}
function jobText(j: FileJob) {
  const b = batches.get(j.id)
  const files = `${j.filesDone}/${j.filesTotal} 个文件`
  const bytes = b && b.state === 'running' ? Math.max(b.bytes, j.bytesDone) : j.bytesDone
  const speed = b && b.state === 'running' ? b.speed : j.speed
  switch (j.state) {
    case 'running':
    case 'waiting':
      if (j.kind === 'upload' && !b) return `${files} · 这个页面没有在传。点"继续"，重新选同一批文件接着传`
      if (b?.note) return b.note
      return `${j.scanning ? '正在扫描 · ' : ''}${files} · ${fmtSize(bytes)} / ${fmtSize(j.bytesTotal)}${speed ? ` · ${fmtSize(speed)}/s` : ''}`
    case 'paused':
      return `已暂停 · ${files}`
    case 'conflict':
      return `${files} · 还有 ${j.conflictCount} 个同名文件等你决定`
    case 'interrupted':
      return `已中断 · ${files}${j.kind === 'upload' && !b ? ' · 点"继续"，重新选同一批文件接着传' : ''}`
    case 'done':
      return `完成 · ${j.filesDone} 个文件 · ${fmtSize(j.bytesDone)}${j.filesSkipped ? ` · 跳过 ${j.filesSkipped} 个` : ''}`
    case 'failed':
      return `有 ${j.filesFailed} 个文件没传成 · 完成 ${j.filesDone} 个${j.failures[0] ? ` · ${j.failures[0].path.split('/').pop()}：${j.failures[0].message}` : ''}`
    case 'canceled':
      return '已取消'
  }
  return ''
}
const jobsActive = computed(() => jobs.value.some((j) => !settled(j.state)))

// ---- 同名文件怎么办 ----

interface LocalConflict extends JobConflict {
  batch: Batch
  resolve: (c: ConflictChoice) => void
}
const localConflicts = ref<LocalConflict[]>([])
const conflictDlg = reactive({ show: false, all: false })
// 对话框退场的那一小会儿内容还要画着，留住最后一次的值。
const conflictView = shallowRef<{ job: FileJob | null; local: LocalConflict | null; c: JobConflict; total: number; name: string } | null>(null)
const reselectView = shallowRef<FileJob | null>(null)
let conflictSeen = 0
// 有新的同名文件冒出来时把对话框弹出来；用户关掉之后，任务那一行上还有入口。
function noteConflicts(n: number) {
  if (n > conflictSeen) conflictDlg.show = true
  conflictSeen = n
  if (!n) conflictDlg.show = false
}
// 现在该问的那一个：先问这个页面正在上传的，再问 Agent 那边复制任务的。
const conflictNow = computed<{ job: FileJob | null; local: LocalConflict | null; c: JobConflict; total: number; name: string } | null>(() => {
  const l = localConflicts.value[0]
  if (l) return { job: null, local: l, c: l, total: localConflicts.value.filter((x) => x.batch === l.batch).length, name: l.batch.name }
  const j = jobs.value.find((j) => j.kind === 'copy' && j.conflicts.length && !settled(j.state))
  return j ? { job: j, local: null, c: j.conflicts[0], total: j.conflictCount, name: j.name } : null
})
watch(conflictNow, (v) => v && (conflictView.value = v), { flush: 'sync', immediate: true })
function dropLocalConflicts(b: Batch) {
  localConflicts.value = localConflicts.value.filter((x) => x.batch !== b)
}
async function resolveConflict(choice: ConflictChoice) {
  const cur = conflictNow.value
  if (!cur) return
  const all = conflictDlg.all
  if (cur.local) {
    const b = cur.local.batch
    const mine = all ? localConflicts.value.filter((x) => x.batch === b) : [cur.local]
    if (all) b.policy = choice
    localConflicts.value = localConflicts.value.filter((x) => !mine.includes(x))
    mine.forEach((x) => x.resolve(choice))
  } else if (cur.job) {
    const j = cur.job
    // 先在本地拿掉，免得下一次取列表之前重复问同一个。
    j.conflicts = all ? [] : j.conflicts.slice(1)
    j.conflictCount = all ? 0 : j.conflictCount - 1
    await jobDo(j, { action: 'resolve', choice, rel: cur.c.rel, all })
  }
  conflictDlg.all = false
  if (!conflictNow.value) conflictDlg.show = false
}

// ---- 复制、粘贴 ----

// 剪贴板是所有文件面板共用的：在这台机器上复制，可以到另一台机器的面板里粘贴。
const clipOf = (list: FileEntry[]): FileClip => ({ from: props.endpoint, fromName: props.endpointName, paths: list.map((e) => join(cwd.value, e.name)) })
const clipCount = computed(() => fileClip.value?.paths.length ?? 0)
const clipFrom = computed(() => (fileClip.value && fileClip.value.from !== props.endpoint ? fileClip.value.fromName : ''))
function copySel(list: FileEntry[]) {
  fileClip.value = clipOf(list)
  message.info(list.length === 1 ? `已复制"${list[0].name}"，到目标目录里粘贴` : `已复制 ${list.length} 项，到目标目录里粘贴`, { duration: 3000 })
}
// receive 把一批文件复制到当前目录。来源在别的机器上时由 Agent 直接从那边搬过来。
async function receive(clip: FileClip) {
  if (!clip.paths.length || !alive.value) return
  try {
    await fs.createJob({ kind: 'copy', from: clip.from === props.endpoint ? undefined : clip.from, sources: clip.paths, dest: cwd.value })
    await loadJobs()
    scheduleJobs()
  } catch (e) {
    fail(e)
  }
}
function paste() {
  if (fileClip.value) receive(fileClip.value)
}
function sendSel(list: FileEntry[]) {
  if (list.length && props.other) emit('send', clipOf(list))
}

// ---- 上传 ----

// 每段 4 MiB：断了只用重传一段。
const CHUNK = 4 << 20
const UP_WORKERS = 3
interface UpItem {
  file: File
  rel: string
}
// Batch 是这个页面正在送的一批文件，对应 Agent 那边的一个上传任务。
interface Batch {
  jobId: string
  name: string
  dest: string
  items: UpItem[]
  dirs: string[]
  bytesTotal: number
  policy: 'ask' | ConflictChoice
  state: 'running' | 'paused' | 'stopped'
  ctrl: AbortController
  // 进度：settled 是已经了结的文件的字节数，cur 是各个正在传的文件传到了哪。
  settled: number
  cur: number[]
  bytes: number
  speed: number
  mark: { at: number; bytes: number }
  note: string
  skipped: number
  failures: { path: string; message: string }[]
  // 在哪个文件会话上告诉过 Agent"这个任务接着传"。重新连接之后要再说一次。
  resumedOn: string
  resuming: Promise<void> | null
}
const batches = reactive(new Map<string, Batch>()) as Map<string, Batch>
const picker = ref<HTMLInputElement>()
const dirPicker = ref<HTMLInputElement>()
// 等用户重新选文件来接着传的那个任务。
const reselect = ref<FileJob | null>(null)
watch(reselect, (v) => v && (reselectView.value = v), { flush: 'sync' })

function sampleBatches() {
  const now = performance.now()
  for (const b of batches.values()) {
    b.bytes = b.settled + b.cur.reduce((n, x) => n + x, 0)
    const dt = now - b.mark.at
    if (dt >= 900) {
      b.speed = b.state === 'running' ? Math.max(0, Math.round(((b.bytes - b.mark.bytes) * 1000) / dt)) : 0
      b.mark = { at: now, bytes: b.bytes }
    }
  }
}

const sleep = (ms: number) => new Promise((r) => window.setTimeout(r, ms))
// 等文件会话可用：断线重连期间，正在传的先等着。
function whenAlive(signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (alive.value) return resolve()
    const stop = watch(alive, (on) => {
      if (on) {
        stop()
        resolve()
      }
    })
    signal.addEventListener('abort', () => {
      stop()
      reject(canceled())
    }, { once: true })
  })
}
const canceled = () => new ApiError(0, { code: 'FILE_CANCELED', message: '已取消' })
const LOST = new Set(['AGENT_UNREACHABLE', 'FILE_DISCONNECTED', 'SESSION_GONE', 'FILE_INTERRUPTED'])

// 选了一批文件（或文件夹）之后：新建任务，或者接着之前的那个任务。
async function startUpload(items: UpItem[], dirs: string[], name: string) {
  const resume = reselect.value
  reselect.value = null
  if (!items.length && !dirs.length) return
  const bytesTotal = items.reduce((n, i) => n + i.file.size, 0)
  try {
    let jobId = resume?.id ?? ''
    let dest = resume?.dest ?? cwd.value
    if (resume) await fs.jobAction(resume.id, { action: 'resume', filesTotal: items.length, bytesTotal })
    else {
      const { job } = await fs.createJob({ kind: 'upload', name, dest, filesTotal: items.length, bytesTotal })
      jobId = job.id
      dest = job.dest
    }
    const b: Batch = reactive({
      jobId, name: resume?.name ?? name, dest, items, dirs, bytesTotal, policy: 'ask', state: 'running', ctrl: new AbortController(),
      settled: 0, cur: [], bytes: 0, speed: 0, mark: { at: performance.now(), bytes: 0 }, note: '', skipped: 0, failures: [],
      resumedOn: props.sessionId, resuming: null,
    }) as Batch
    batches.set(jobId, b)
    await loadJobs()
    scheduleJobs()
    runBatch(b)
  } catch (e) {
    fail(e)
  }
}

// 重新连接之后，文件会话换了一个：先告诉 Agent 这个任务接着传。
function ensureResumed(b: Batch): Promise<void> {
  if (b.resumedOn === props.sessionId) return Promise.resolve()
  if (!b.resuming) {
    const sid = props.sessionId
    b.resuming = fs
      .jobAction(b.jobId, { action: 'resume', filesTotal: b.items.length, bytesTotal: b.bytesTotal })
      .then(() => void (b.resumedOn = sid))
      .finally(() => (b.resuming = null))
  }
  return b.resuming
}

async function runBatch(b: Batch) {
  b.state = 'running'
  b.ctrl = new AbortController()
  b.settled = 0
  b.skipped = 0
  b.failures = []
  b.note = ''
  const signal = b.ctrl.signal
  try {
    await whenAlive(signal)
    if (b.resumedOn !== props.sessionId || jobs.value.find((j) => j.id === b.jobId)?.state !== 'running') {
      b.resumedOn = ''
      await ensureResumed(b)
    }
    // 先把目录建好（空目录也要有），浅的在前。
    for (const d of [...b.dirs].sort((x, y) => x.split('/').length - y.split('/').length)) {
      if (signal.aborted) throw canceled()
      try {
        await fs.mkdir(join(b.dest, d))
      } catch (e) {
        if ((e as ApiError).code !== 'FILE_EXISTS') b.failures.push({ path: d, message: (e as ApiError).message })
      }
    }
    let next = 0
    b.cur = Array(UP_WORKERS).fill(0)
    await Promise.all(
      Array.from({ length: UP_WORKERS }, async (_, w) => {
        while (!signal.aborted) {
          const it = b.items[next++]
          if (!it) break
          b.cur[w] = 0
          try {
            await uploadOne(b, it, w, signal)
          } catch (e) {
            const err = e as ApiError
            if (err.code === 'FILE_CANCELED') break
            if (err.code === 'FILE_JOB_GONE' || err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') throw e
            b.failures.push({ path: it.rel, message: err.message })
          }
          b.cur[w] = 0
        }
      }),
    )
    if (signal.aborted) throw canceled()
    await whenAlive(signal)
    await ensureResumed(b)
    await fs.jobAction(b.jobId, { action: 'finish', filesSkipped: b.skipped, failures: b.failures.slice(0, 200) })
    batches.delete(b.jobId)
  } catch (e) {
    const err = e as ApiError
    b.speed = 0
    dropLocalConflicts(b)
    if (err.code === 'FILE_CANCELED') {
      // 暂停或取消：任务的状态已经在别处改过了。
    } else {
      b.state = 'paused'
      b.note = ''
      if (err.code === 'FILE_JOB_GONE') {
        batches.delete(b.jobId)
        message.error(`"${b.name}"的上传任务已经不在了`, { duration: 6000, closable: true })
      } else if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') {
        emit('auth')
      } else fail(e, `"${b.name}"：`)
    }
  }
  loadJobs().then(scheduleJobs)
}

async function uploadOne(b: Batch, it: UpItem, w: number, signal: AbortSignal) {
  const f = it.file
  let path = join(b.dest, it.rel)
  let overwrite = false
  let decided = false
  let stumbles = 0
  for (;;) {
    if (signal.aborted) throw canceled()
    try {
      await whenAlive(signal)
      await ensureResumed(b)
      // 传到哪了：这个任务里传完的直接跳过；没传完的，来源没变就从记下的位置接着传。
      const probe = await fs.uploadProbe(path, b.jobId, f.size, f.lastModified)
      if (probe.done) {
        b.settled += f.size
        return
      }
      if (probe.isDir) throw new ApiError(409, { code: 'FILE_IS_DIR', message: '已经有一个同名的目录' })
      if (probe.exists && !decided) {
        let choice = b.policy
        if (choice === 'ask') {
          choice = await new Promise<ConflictChoice>((resolve, reject) => {
            localConflicts.value.push({ batch: b, rel: it.rel, dst: path, srcSize: f.size, srcMtime: f.lastModified, dstSize: probe.size ?? 0, dstMtime: probe.mtime ?? 0, resolve })
            noteConflicts(conflictSeen + 1)
            signal.addEventListener('abort', () => reject(canceled()), { once: true })
          })
        }
        if (choice === 'skip') {
          b.skipped++
          b.settled += f.size
          return
        }
        if (choice === 'rename') {
          path = (await fs.freeName(path)).path
          decided = true
          continue
        }
        overwrite = true
      }
      decided = true
      overwrite ||= probe.exists
      let offset = probe.partSize
      for (;;) {
        b.cur[w] = offset
        const res = await fs.uploadChunk(path, f.slice(offset, offset + CHUNK), offset, f.size, {
          job: b.jobId,
          mtime: f.lastModified,
          overwrite,
          signal,
          onProgress: (n) => (b.cur[w] = offset + n),
        })
        stumbles = 0
        b.note = ''
        offset = res.size
        if (res.done) break
      }
      b.cur[w] = 0
      b.settled += f.size
      return
    } catch (e) {
      const err = e as ApiError
      b.cur[w] = 0
      // 位置对不上、连接断了、文件会话正在重连：等一等，问清传到哪了再接着传。
      if (err.code === 'FILE_OFFSET' || LOST.has(err.code)) {
        if (++stumbles > 30) throw e
        if (err.code !== 'FILE_OFFSET') {
          // 也可能不是连接的事：本机上这个文件读不出来了（选完以后被改动或移走）。
          const readable = await f.slice(0, 1).arrayBuffer().then(() => true, () => false)
          if (!readable) throw new ApiError(0, { code: 'LOCAL_UNREADABLE', message: '本机上的这个文件读不出来了（可能被改动或移走），请重新选择后再传' })
          b.note = '连接中断，等它恢复后接着传…'
          await sleep(Math.min(1000 * 2 ** Math.min(stumbles - 1, 3), 8000))
        }
        continue
      }
      throw e
    }
  }
}

function onPicked(ev: Event) {
  const input = ev.target as HTMLInputElement
  const list = [...(input.files ?? [])]
  input.value = ''
  if (!list.length) return void (reselect.value = null)
  // 选的是文件夹时，每个文件带着相对路径。
  const items = list.map((f) => ({ file: f, rel: f.webkitRelativePath || f.name }))
  const top = items[0].rel.includes('/') ? items[0].rel.split('/')[0] : ''
  startUpload(items, dirsOf(items), top || (list.length === 1 ? list[0].name : `${list[0].name} 等 ${list.length} 个文件`))
}
// 文件的相对路径里出现过的目录。
function dirsOf(items: UpItem[]) {
  const dirs = new Set<string>()
  for (const it of items) {
    const parts = it.rel.split('/')
    for (let i = 1; i < parts.length; i++) dirs.add(parts.slice(0, i).join('/'))
  }
  return [...dirs]
}

// 拖进来上传。文件夹要自己一层层读出来。
const dropping = ref(false)
let dragDepth = 0
// 也可以从别的文件面板拖过来：那是复制，不是上传。
const dropKind = ref<'upload' | 'copy'>('upload')
function draggedIn(ev: DragEvent) {
  const d = fileDrag.current
  if (!d || !ev.dataTransfer?.types.includes(DRAG_TYPE)) return null
  // 拖回原来的目录不算。
  if (d.from === props.endpoint && parentOf(d.paths[0]) === cwd.value) return null
  return d
}
function onDragEnter(ev: DragEvent) {
  const copy = !!draggedIn(ev)
  if (!copy && !ev.dataTransfer?.types.includes('Files')) return
  dropKind.value = copy ? 'copy' : 'upload'
  dragDepth++
  dropping.value = true
}
function onRowDrag(ev: DragEvent, e: FileEntry) {
  if (!ev.dataTransfer || !alive.value) return void ev.preventDefault()
  if (!selected.has(e.name)) {
    selected.clear()
    selected.add(e.name)
    anchor = e.name
  }
  fileDrag.current = clipOf(picked.value)
  ev.dataTransfer.setData(DRAG_TYPE, '1')
  ev.dataTransfer.effectAllowed = 'copy'
}
function onDragLeave() {
  if (--dragDepth <= 0) {
    dragDepth = 0
    dropping.value = false
  }
}
async function readEntry(entry: FileSystemEntry, prefix: string, items: UpItem[], dirs: string[]) {
  const rel = prefix + entry.name
  if (entry.isFile) {
    const file = await new Promise<File>((res, rej) => (entry as FileSystemFileEntry).file(res, rej))
    items.push({ file, rel })
    return
  }
  dirs.push(rel)
  const reader = (entry as FileSystemDirectoryEntry).createReader()
  // 一次只给一部分，读到空为止。
  for (;;) {
    const part = await new Promise<FileSystemEntry[]>((res, rej) => reader.readEntries(res, rej))
    if (!part.length) break
    for (const child of part) await readEntry(child, rel + '/', items, dirs)
  }
}
async function onDrop(ev: DragEvent) {
  dragDepth = 0
  dropping.value = false
  if (!alive.value) return
  const dragged = draggedIn(ev)
  if (dragged) {
    fileDrag.current = null
    return void receive(dragged)
  }
  if (ev.dataTransfer?.types.includes(DRAG_TYPE)) return
  // 条目要在事件处理函数返回之前取出来，之后就取不到了。
  const entries = [...(ev.dataTransfer?.items ?? [])].filter((i) => i.kind === 'file').map((i) => i.webkitGetAsEntry?.()).filter((e): e is FileSystemEntry => !!e)
  const plain = [...(ev.dataTransfer?.files ?? [])]
  const items: UpItem[] = []
  const dirs: string[] = []
  try {
    if (entries.length) for (const e of entries) await readEntry(e, '', items, dirs)
    else plain.forEach((f) => items.push({ file: f, rel: f.name }))
  } catch {
    return void message.error('读不出拖进来的内容', { duration: 5000 })
  }
  const first = entries[0]?.name ?? plain[0]?.name ?? ''
  const n = entries.length || plain.length
  startUpload(items, dirs, n === 1 ? first : `${first} 等 ${n} 项`)
}

// ---- 新建目录、改名 ----

const prompt = reactive({ show: false, title: '', label: '', value: '', hint: '', busy: false, run: (_: string) => Promise.resolve() })
const promptInput = ref<InputInst>()
function ask(title: string, label: string, value: string, hint: string, run: (v: string) => Promise<void>) {
  Object.assign(prompt, { show: true, title, label, value, hint, busy: false, run })
}
function focusPrompt() {
  promptInput.value?.focus()
  // 改名时先选中扩展名之前的部分。
  const el = promptInput.value?.inputElRef
  const dot = prompt.value.lastIndexOf('.')
  if (el) el.setSelectionRange(0, dot > 0 ? dot : prompt.value.length)
}
async function submitPrompt() {
  const v = prompt.value.trim()
  if (!v || prompt.busy) return
  prompt.busy = true
  try {
    await prompt.run(v)
    prompt.show = false
  } catch (e) {
    fail(e)
  } finally {
    prompt.busy = false
  }
}
// 相对的写法相对于当前目录。
const resolve = (p: string) => (p.startsWith('/') ? p : join(cwd.value, p))

function newDir() {
  ask('新建目录', '目录名称', '', '', async (name) => {
    await fs.mkdir(resolve(name))
    await refresh()
  })
}

function rename(e: FileEntry) {
  ask('改名或移动', '新的名称', e.name, '写成路径（例如 ../备份/a.txt 或 /tmp/a.txt）就是移动到那里。', async (to) => {
    if (to === e.name) return
    const from = join(cwd.value, e.name)
    try {
      await fs.rename(from, resolve(to))
    } catch (err) {
      if ((err as ApiError).code !== 'FILE_EXISTS') throw err
      if (!(await confirm({ title: '目标已经存在', content: `${resolve(to)} 已经存在。覆盖它吗？`, confirmText: '覆盖', danger: true }))) return
      await fs.rename(from, resolve(to), true)
    }
    await refresh()
  })
}

// ---- 删除 ----

async function remove(list: FileEntry[]) {
  if (!list.length) return
  const dirs = list.filter((e) => e.type === 'dir').length
  const what = list.length === 1 ? `"${list[0].name}"` : `选中的 ${list.length} 项`
  const content = dirs ? '目录会连同里面的所有内容一起删除。删除后不能恢复。' : '删除后不能恢复。'
  if (!(await confirm({ title: `删除${what}？`, content, confirmText: '删除', danger: true }))) return
  const dir = cwd.value
  let failed = 0
  for (const e of list) {
    try {
      // 链接只删链接本身，不动它指向的东西。
      await fs.remove(join(dir, e.name), e.type === 'dir')
    } catch (err) {
      failed++
      fail(err, `${e.name}：`)
      const code = (err as ApiError).code
      if (code === 'UNAUTHORIZED' || code === 'VAULT_LOCKED' || code === 'SESSION_GONE') break
    }
  }
  if (!failed) message.success(list.length === 1 ? '已删除' : `已删除 ${list.length} 项`)
  refresh()
}

// ---- 属性、权限、属主 ----

const attr = reactive({ show: false, busy: false, entry: null as FileEntry | null, path: '', mode: '', bits: 0, uid: 0 as number | null, gid: 0 as number | null })
const BITS = [
  { label: '所有者', shift: 6 },
  { label: '同组', shift: 3 },
  { label: '其他人', shift: 0 },
]
function showAttr(e: FileEntry) {
  Object.assign(attr, { show: true, busy: false, entry: e, path: join(cwd.value, e.name), bits: e.mode & 0o7777, mode: (e.mode & 0o7777).toString(8).padStart(3, '0'), uid: e.uid, gid: e.gid })
}
function setBit(mask: number, on: boolean) {
  attr.bits = on ? attr.bits | mask : attr.bits & ~mask
  attr.mode = attr.bits.toString(8).padStart(3, '0')
}
function onModeInput(v: string) {
  attr.mode = v
  if (/^[0-7]{3,4}$/.test(v)) attr.bits = parseInt(v, 8)
}
const modeValid = computed(() => /^[0-7]{3,4}$/.test(attr.mode))
async function saveAttr() {
  const e = attr.entry
  if (!e || !modeValid.value || attr.uid === null || attr.gid === null) return
  attr.busy = true
  try {
    if (attr.bits !== (e.mode & 0o7777)) await fs.chmod(attr.path, attr.bits)
    if (attr.uid !== e.uid || attr.gid !== e.gid) await fs.chown(attr.path, attr.uid, attr.gid)
    attr.show = false
    refresh()
  } catch (err) {
    fail(err)
  } finally {
    attr.busy = false
  }
}
const attrChanged = computed(() => {
  const e = attr.entry
  return !!e && (attr.bits !== (e.mode & 0o7777) || attr.uid !== e.uid || attr.gid !== e.gid)
})
const TYPE: Record<string, string> = { file: '文件', dir: '目录', link: '链接', other: '特殊文件' }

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
function rowMenu(ev: MouseEvent, e: FileEntry) {
  if (!selected.has(e.name)) {
    selected.clear()
    selected.add(e.name)
    anchor = e.name
  }
  const list = picked.value
  const one = list.length === 1
  const off = !alive.value
  openMenu(ev, [
    ...(one && isDir(e) ? [{ key: 'open', label: '打开', icon: Folder, action: () => open(e) }] : []),
    { key: 'download', label: one ? (isDir(e) ? '下载（打包成 zip）' : '下载') : `下载 ${list.length} 项（打包成 zip）`, icon: Download, action: () => download(list), disabled: off },
    { key: 'copy', label: one ? '复制' : `复制 ${list.length} 项`, icon: Copy, action: () => copySel(list), disabled: off },
    ...(props.other
      ? [{ key: 'send', label: `复制到${props.other.side === 'right' ? '右边' : '左边'}（${props.other.name}）`, icon: props.other.side === 'right' ? ArrowRightToLine : ArrowLeftToLine, action: () => sendSel(list), disabled: off }]
      : []),
    { key: 'rename', label: '改名或移动', icon: Pencil, action: () => rename(e), disabled: off || !one },
    { key: 'attr', label: '属性与权限', icon: Info, action: () => showAttr(e), disabled: off || !one },
    { key: 'delete', label: one ? '删除' : `删除 ${list.length} 项`, icon: Trash, action: () => remove(list), disabled: off, danger: true },
  ])
}
function blankMenu(ev: MouseEvent) {
  if ((ev.target as HTMLElement).closest('tr.frow')) return
  selected.clear()
  const off = !alive.value
  openMenu(ev, [
    { key: 'paste', label: (clipCount.value > 1 ? `粘贴 ${clipCount.value} 项到这里` : '粘贴到这里') + (clipFrom.value ? `（来自 ${clipFrom.value}）` : ''), icon: ClipboardPaste, action: paste, disabled: off || !clipCount.value },
    { key: 'upload', label: '上传文件', icon: Upload, action: () => picker.value?.click(), disabled: off },
    { key: 'uploadDir', label: '上传文件夹', icon: FolderUp, action: () => dirPicker.value?.click(), disabled: off },
    { key: 'mkdir', label: '新建目录', icon: FolderPlus, action: newDir, disabled: off },
    { key: 'refresh', label: '刷新', icon: RefreshCw, action: refresh, disabled: off },
  ])
}

function onKey(ev: KeyboardEvent) {
  if ((ev.target as HTMLElement).closest('input, textarea')) return
  const list = picked.value
  if (ev.key === 'Enter' && list.length === 1) open(list[0])
  else if (ev.key === 'Backspace') go(parentOf(cwd.value))
  else if (ev.key === 'Delete' && list.length) remove(list)
  else if (ev.key === 'F2' && list.length === 1) rename(list[0])
  else if (ev.key === 'a' && (ev.metaKey || ev.ctrlKey)) shown.value.forEach((e) => selected.add(e.name))
  else if (ev.key === 'c' && (ev.metaKey || ev.ctrlKey) && list.length) copySel(list)
  else if (ev.key === 'v' && (ev.metaKey || ev.ctrlKey) && clipCount.value) paste()
  else if (ev.key === 'Escape') selected.clear()
  else return
  ev.preventDefault()
}

const box = ref<HTMLElement>()
watch(
  () => props.active,
  (on) => on && nextTick(() => box.value?.focus({ preventScroll: true })),
)

onMounted(attach)
onBeforeUnmount(() => {
  disposed = true
  window.clearTimeout(retryTimer)
  window.clearTimeout(jobsTimer)
  ws?.close()
  for (const b of batches.values()) {
    b.state = 'stopped'
    b.ctrl.abort()
  }
})

// 上层在关闭标签前用它问一句：还有没有没完成的任务。
// receive：双栏时另一栏把选中的文件交过来，复制到这一栏的当前目录。
defineExpose({ busy: () => jobsActive.value, receive })
</script>

<template>
  <div class="fpane" @dragenter.prevent="onDragEnter" @dragover.prevent @dragleave="onDragLeave" @drop.prevent="onDrop">
    <div class="bar">
      <span v-if="other" class="who" :title="`这一栏是 ${endpointName}`">{{ endpointName }}</span>
      <IconBtn label="上一级" :disabled="!alive || cwd === '/'" @click="go(parentOf(cwd))"><ArrowUp :size="16" /></IconBtn>
      <IconBtn label="主目录" :disabled="!alive" @click="go(home)"><House :size="16" /></IconBtn>
      <IconBtn label="刷新" :disabled="!alive" @click="refresh"><RefreshCw :size="16" :class="{ spin: loading }" /></IconBtn>
      <NInput
        v-model:value="pathInput"
        size="small"
        class="path mono-input"
        placeholder="路径"
        aria-label="当前目录"
        :disabled="!alive"
        @keydown.enter.prevent="go(pathInput.trim() || home)"
        @blur="pathInput = cwd"
      />
      <NInput v-model:value="filter" size="small" clearable class="filter" placeholder="筛选名称" aria-label="筛选名称" />
      <IconBtn :label="showHidden ? '不显示隐藏文件' : '显示隐藏文件'" @click="showHidden = !showHidden">
        <Eye v-if="showHidden" :size="16" /><EyeOff v-else :size="16" />
      </IconBtn>
      <IconBtn label="新建目录" :disabled="!alive" @click="newDir"><FolderPlus :size="16" /></IconBtn>
      <NButton size="small" type="primary" :disabled="!alive" @click="picker?.click()">
        <template #icon><Upload :size="14" /></template>
        上传
      </NButton>
      <IconBtn label="上传文件夹" :disabled="!alive" @click="dirPicker?.click()"><FolderUp :size="16" /></IconBtn>
      <IconBtn
        v-if="other"
        :label="`把选中的复制到${other.side === 'right' ? '右边' : '左边'}（${other.name}）`"
        :disabled="!alive || !picked.length"
        @click="sendSel(picked)"
      >
        <ArrowRightToLine v-if="other.side === 'right'" :size="16" /><ArrowLeftToLine v-else :size="16" />
      </IconBtn>
      <slot name="bar-extra" />
      <input ref="picker" type="file" multiple hidden @change="onPicked" />
      <input ref="dirPicker" type="file" webkitdirectory hidden @change="onPicked" />
    </div>

    <div ref="box" class="list" tabindex="0" @keydown="onKey" @contextmenu="blankMenu" @click.self="selected.clear()">
      <table v-if="loaded">
        <thead>
          <tr>
            <th class="c-name" :aria-sort="sortKey === 'name' ? (sortAsc ? 'ascending' : 'descending') : 'none'">
              <button type="button" @click="sortBy('name')">名称<span v-if="sortKey === 'name'" class="arrow">{{ sortAsc ? '▲' : '▼' }}</span></button>
            </th>
            <th class="c-size" :aria-sort="sortKey === 'size' ? (sortAsc ? 'ascending' : 'descending') : 'none'">
              <button type="button" @click="sortBy('size')">大小<span v-if="sortKey === 'size'" class="arrow">{{ sortAsc ? '▲' : '▼' }}</span></button>
            </th>
            <th class="c-time" :aria-sort="sortKey === 'mtime' ? (sortAsc ? 'ascending' : 'descending') : 'none'">
              <button type="button" @click="sortBy('mtime')">修改时间<span v-if="sortKey === 'mtime'" class="arrow">{{ sortAsc ? '▲' : '▼' }}</span></button>
            </th>
            <th class="c-mode">权限</th>
            <th class="c-own">属主</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="e in shown"
            :key="e.name"
            class="frow"
            :class="{ sel: selected.has(e.name) }"
            draggable="true"
            @dragstart="onRowDrag($event, e)"
            @dragend="fileDrag.current = null"
            @click="pick($event, e)"
            @dblclick="open(e)"
            @contextmenu="rowMenu($event, e)"
          >
            <td class="c-name"><div class="cell">
              <span class="ico" :class="{ dir: isDir(e) }">
                <Folder v-if="e.type === 'dir'" :size="15" />
                <Link v-else-if="e.type === 'link'" :size="15" />
                <FileIcon v-else :size="15" />
              </span>
              <span class="nm" :title="e.name">{{ e.name }}</span>
              <span v-if="e.type === 'link'" class="tgt" :title="e.target">→ {{ e.target }}</span>
            </div></td>
            <td class="c-size">{{ isDir(e) ? '' : fmtSize(e.size) }}</td>
            <td class="c-time">{{ fmtTime(e.mtime) }}</td>
            <td class="c-mode">{{ fmtMode(e) }}</td>
            <td class="c-own">{{ e.uid }}:{{ e.gid }}</td>
          </tr>
        </tbody>
      </table>
      <p v-if="loaded && !shown.length" class="empty">
        {{ filter ? '没有匹配的项' : hiddenCount ? `这里只有 ${hiddenCount} 个隐藏文件` : '这个目录是空的' }}
      </p>
      <p v-if="matched.length > ROWS" class="empty">只显示了前 {{ ROWS }} 项，用上面的筛选缩小范围。</p>
      <p v-if="!loaded && listError" class="empty bad">{{ listError }}</p>
      <p v-if="!loaded && !listError" class="empty"><LoaderCircle :size="16" class="spin" /></p>
      <div v-if="dropping && alive" class="drop">松开，{{ dropKind === 'copy' ? '复制' : '上传' }}到 {{ cwd }}</div>
    </div>

    <div v-if="jobs.length" class="xfer" aria-label="传输任务">
      <div class="xhead">
        <span>传输任务<span class="cnt">{{ jobs.filter((j) => j.state === 'done').length }}/{{ jobs.length }}</span></span>
        <span v-if="clipCount" class="clip">剪贴板里有 {{ clipCount }} 项<template v-if="clipFrom">（来自 {{ clipFrom }}）</template></span>
        <span class="spacer" />
        <button type="button" class="link" :disabled="!jobs.some((j) => j.state === 'done' || j.state === 'canceled')" @click="clearJobs">清除已结束的</button>
      </div>
      <ul>
        <li v-for="j in jobs" :key="j.id" :class="j.state">
          <span class="kind" :title="j.kind === 'upload' ? '上传' : '复制'"><Upload v-if="j.kind === 'upload'" :size="13" /><Copy v-else :size="13" /></span>
          <span class="un" :title="`${j.fromName ? j.fromName + '：' : ''}${j.name} → ${j.dest}`">{{ j.name }}<span v-if="j.fromName" class="src">来自 {{ j.fromName }}</span></span>
          <span class="bar-wrap"><span class="bar-fill" :style="{ width: jobPercent(j) + '%' }" /></span>
          <span class="st" :title="jobText(j)">{{ jobText(j) }}</span>
          <span class="acts">
            <NButton v-if="j.conflictCount || localConflicts.some((c) => c.batch.jobId === j.id)" size="tiny" type="warning" secondary @click="conflictDlg.show = true">处理同名</NButton>
            <template v-if="j.state === 'running' || j.state === 'waiting'">
              <IconBtn v-if="j.kind === 'upload' && !batches.has(j.id)" label="继续（重新选同一批文件）" small :disabled="!alive" @click="resumeJob(j)"><Play :size="13" /></IconBtn>
              <IconBtn v-else label="暂停" small :disabled="!alive" @click="pauseJob(j)"><Pause :size="13" /></IconBtn>
            </template>
            <IconBtn v-else-if="j.state === 'paused' || j.state === 'interrupted'" label="继续" small :disabled="!alive" @click="resumeJob(j)"><Play :size="13" /></IconBtn>
            <IconBtn v-else-if="j.state === 'failed' && j.kind === 'copy'" label="重试没传成的" small :disabled="!alive" @click="resumeJob(j)"><RotateCcw :size="13" /></IconBtn>
            <IconBtn v-if="!settled(j.state)" label="取消任务" small :disabled="!alive" @click="cancelJob(j)"><X :size="13" /></IconBtn>
            <IconBtn v-else label="从列表里移除" small :disabled="!alive" @click="removeJob(j)"><X :size="13" /></IconBtn>
          </span>
        </li>
      </ul>
    </div>

    <div class="foot">
      <span v-if="selected.size">已选 {{ selected.size }} 项<template v-if="picked.some((e) => !isDir(e))"> · {{ fmtSize(picked.reduce((n, e) => n + (isDir(e) ? 0 : e.size), 0)) }}</template></span>
      <span v-else>{{ matched.length }} 项<template v-if="hiddenCount">（另有 {{ hiddenCount }} 个隐藏的）</template></span>
      <span v-if="truncated" class="warn">目录里的项太多，只列出了一部分</span>
      <span class="spacer" />
      <span v-if="usage && usage.total">可用 {{ fmtSize(usage.free) }} / 共 {{ fmtSize(usage.total) }}</span>
    </div>

    <div v-if="notice && !banner" class="banner notice" role="status"><span>{{ notice }}</span></div>
    <div v-if="banner" class="banner">
      <span>{{ banner }}</span>
      <slot name="banner-actions" />
    </div>

    <NDropdown trigger="manual" placement="bottom-start" :show="menu.show" :x="menu.x" :y="menu.y" :options="menuOptions" @select="onMenuSelect" @clickoutside="menu.show = false" />

    <NModal v-model:show="conflictDlg.show" :auto-focus="false">
      <div v-if="conflictView" class="dialog" role="alertdialog" aria-modal="true">
        <header><h2>已经有同名的文件</h2></header>
        <div class="body">
          <p class="mono cpath">{{ conflictView.c.dst }}</p>
          <dl class="props">
            <dt>要传过去的</dt><dd>{{ fmtSize(conflictView.c.srcSize) }} · {{ fmtTime(conflictView.c.srcMtime) }}</dd>
            <dt>那边已有的</dt><dd>{{ fmtSize(conflictView.c.dstSize) }} · {{ fmtTime(conflictView.c.dstMtime) }}</dd>
          </dl>
          <p class="hint">任务"{{ conflictView.name }}"<template v-if="conflictView.total > 1">里还有 {{ conflictView.total }} 个同名的文件等你决定</template>。别的文件不受影响，照常在传。</p>
          <NCheckbox v-model:checked="conflictDlg.all" class="allbox">这个任务里之后的同名文件都这样处理</NCheckbox>
        </div>
        <footer>
          <NButton quaternary @click="conflictDlg.show = false">稍后再说</NButton>
          <span class="spacer" />
          <NButton @click="resolveConflict('skip')">跳过</NButton>
          <NButton @click="resolveConflict('rename')">另起名字</NButton>
          <NButton type="primary" @click="resolveConflict('overwrite')">覆盖</NButton>
        </footer>
      </div>
    </NModal>

    <NModal :show="!!reselect" :auto-focus="false" @update:show="(v: boolean) => v || (reselect = null)">
      <div v-if="reselectView" class="dialog narrow" role="dialog" aria-modal="true">
        <header><h2>接着上传"{{ reselectView.name }}"</h2></header>
        <div class="body">
          <p>文件在你的电脑上，页面刷新或关掉之后要重新选一次。选<strong>同一批文件（或同一个文件夹）</strong>：已经传完的 {{ reselectView.filesDone }} 个会跳过，传了一半的从上次的位置接着传。</p>
          <p class="hint">目的地：<span class="mono">{{ reselectView.dest }}</span></p>
        </div>
        <footer>
          <NButton @click="reselect = null">取消</NButton>
          <NButton @click="picker?.click()">选择文件</NButton>
          <NButton type="primary" @click="dirPicker?.click()">选择文件夹</NButton>
        </footer>
      </div>
    </NModal>

    <NModal v-model:show="prompt.show" :auto-focus="false" @after-enter="focusPrompt">
      <div class="dialog narrow" role="dialog" aria-modal="true"><form @submit.prevent="submitPrompt">
        <header><h2>{{ prompt.title }}</h2></header>
        <div class="body">
          <NInput ref="promptInput" v-model:value="prompt.value" :placeholder="prompt.label" :aria-label="prompt.label" :maxlength="4096" />
          <p v-if="prompt.hint" class="hint">{{ prompt.hint }}</p>
        </div>
        <footer>
          <NButton @click="prompt.show = false">取消</NButton>
          <NButton type="primary" attr-type="submit" :loading="prompt.busy" :disabled="!prompt.value.trim()">确定</NButton>
        </footer>
      </form></div>
    </NModal>

    <NModal v-model:show="attr.show" :auto-focus="false">
      <div v-if="attr.entry" class="dialog" role="dialog" aria-modal="true"><form @submit.prevent="saveAttr">
        <header><h2>属性与权限</h2></header>
        <div class="body">
          <dl class="props">
            <dt>路径</dt><dd class="mono">{{ attr.path }}</dd>
            <dt>类型</dt><dd>{{ TYPE[attr.entry.type] }}<template v-if="attr.entry.target"> → <span class="mono">{{ attr.entry.target }}</span></template></dd>
            <dt>大小</dt><dd>{{ fmtSize(attr.entry.size) }}<span class="muted">（{{ attr.entry.size.toLocaleString() }} 字节）</span></dd>
            <dt>修改时间</dt><dd>{{ fmtTime(attr.entry.mtime) }}</dd>
          </dl>
          <h3>权限</h3>
          <div class="perm">
            <div v-for="g in BITS" :key="g.shift" class="prow">
              <span class="who">{{ g.label }}</span>
              <NCheckbox :checked="!!(attr.bits & (4 << g.shift))" @update:checked="(v: boolean) => setBit(4 << g.shift, v)">读</NCheckbox>
              <NCheckbox :checked="!!(attr.bits & (2 << g.shift))" @update:checked="(v: boolean) => setBit(2 << g.shift, v)">写</NCheckbox>
              <NCheckbox :checked="!!(attr.bits & (1 << g.shift))" @update:checked="(v: boolean) => setBit(1 << g.shift, v)">{{ attr.entry.type === 'dir' ? '进入' : '执行' }}</NCheckbox>
            </div>
            <div class="prow">
              <span class="who">八进制</span>
              <NInput :value="attr.mode" size="small" class="oct mono-input" :status="modeValid ? undefined : 'error'" :maxlength="4" aria-label="八进制权限" @update:value="onModeInput" />
            </div>
          </div>
          <h3>属主</h3>
          <div class="prow">
            <span class="who">用户 ID</span>
            <NInputNumber v-model:value="attr.uid" size="small" :min="0" :show-button="false" class="idn" aria-label="用户 ID" />
            <span class="who">组 ID</span>
            <NInputNumber v-model:value="attr.gid" size="small" :min="0" :show-button="false" class="idn" aria-label="组 ID" />
          </div>
          <p class="hint">改属主通常需要 root 账户。链接上的修改作用在它指向的文件上。</p>
        </div>
        <footer>
          <NButton @click="attr.show = false">关闭</NButton>
          <NButton type="primary" attr-type="submit" :loading="attr.busy" :disabled="!alive || !attrChanged || !modeValid || attr.uid === null || attr.gid === null">保存</NButton>
        </footer>
      </form></div>
    </NModal>
  </div>
</template>

<style scoped>
.fpane { position: absolute; inset: 0; display: flex; flex-direction: column; background: var(--surface); font-size: 13px; container-type: inline-size; }
.bar { flex: none; display: flex; align-items: center; gap: 4px; padding: 8px 10px; border-bottom: 1px solid var(--line); }
.bar .path { flex: 1; min-width: 120px; margin: 0 4px; }
/* 双栏时标出这一栏是哪台机器。 */
.bar .who { flex: none; max-width: 130px; padding: 2px 8px; border-radius: 10px; background: var(--hover); color: var(--muted); font-size: 12px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.bar .filter { flex: none; width: 150px; margin-right: 2px; }

.list { position: relative; flex: 1; min-height: 0; overflow: auto; outline: none; }
table { width: 100%; border-collapse: collapse; table-layout: fixed; }
thead th {
  position: sticky; top: 0; z-index: 1; height: 30px; padding: 0 10px; background: var(--surface);
  box-shadow: inset 0 -1px 0 var(--line); color: var(--muted); font-size: 12px; font-weight: 500; text-align: left; white-space: nowrap;
}
thead th button { all: unset; cursor: pointer; display: inline-flex; align-items: center; gap: 4px; }
thead th button:hover { color: var(--text); }
thead th button:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; border-radius: 4px; }
.arrow { font-size: 9px; }
td { height: 30px; padding: 0 10px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
tr.frow { cursor: default; user-select: none; }
tr.frow:hover { background: var(--hover); }
tr.frow.sel { background: var(--accent-soft); }
.c-name { width: auto; }
.cell { display: flex; align-items: center; gap: 8px; min-width: 0; }
.c-size { width: 92px; text-align: right !important; font-variant-numeric: tabular-nums; }
.c-time { width: 140px; font-variant-numeric: tabular-nums; }
.c-mode { width: 104px; font-family: var(--mono); font-size: 12px; }
.c-own { width: 96px; font-variant-numeric: tabular-nums; }
td.c-size, td.c-time, td.c-mode, td.c-own { color: var(--muted); }
.ico { flex: none; display: inline-flex; color: var(--faint); }
.ico.dir { color: var(--accent); }
.nm { overflow: hidden; text-overflow: ellipsis; }
.tgt { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; color: var(--faint); font-size: 12px; }
.empty { margin: 0; padding: 28px 16px; text-align: center; color: var(--faint); }
.empty.bad { color: var(--danger); }
.drop {
  position: absolute; inset: 8px; z-index: 2; display: flex; align-items: center; justify-content: center;
  border: 2px dashed var(--accent); border-radius: 12px; background: color-mix(in srgb, var(--accent) 10%, var(--surface));
  color: var(--accent); font-size: 14px; font-weight: 500; pointer-events: none;
}

.xfer { flex: none; max-height: 34%; display: flex; flex-direction: column; border-top: 1px solid var(--line); }
.xhead { flex: none; display: flex; align-items: center; height: 30px; padding: 0 12px; color: var(--muted); font-size: 12px; font-weight: 500; }
.xhead .cnt { margin-left: 6px; color: var(--faint); font-variant-numeric: tabular-nums; }
.link { all: unset; cursor: pointer; color: var(--accent); font-size: 12px; }
.link:disabled { color: var(--faint); cursor: default; }
.link:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; border-radius: 4px; }
.xfer ul { list-style: none; margin: 0; padding: 0 6px 6px; overflow-y: auto; }
.xfer li { display: flex; align-items: center; gap: 10px; height: 28px; padding: 0 2px 0 6px; font-size: 12px; }
.kind { flex: none; display: inline-flex; color: var(--faint); }
.clip { margin-left: 12px; color: var(--faint); font-weight: 400; }
.un .src { margin-left: 8px; color: var(--faint); font-size: 12px; }
.acts { flex: none; display: inline-flex; align-items: center; gap: 2px; min-width: 50px; justify-content: flex-end; }
.allbox { margin-top: 10px; }
.cpath { margin: 0 0 10px; padding: 8px 10px; border-radius: 8px; background: var(--hover); user-select: all; }
.un { flex: 0 1 24%; min-width: 60px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.bar-wrap { flex: 0 1 22%; min-width: 40px; height: 4px; border-radius: 2px; background: var(--hover); overflow: hidden; }
.bar-fill { display: block; height: 100%; background: var(--accent); transition: width 0.2s linear; }
li.done .bar-fill { background: var(--ok); }
li.failed .bar-fill { background: var(--danger); }
li.canceled .bar-fill, li.paused .bar-fill, li.interrupted .bar-fill { background: var(--faint); }
li.conflict .bar-fill { background: var(--warn); }
li.interrupted .st, li.conflict .st { color: var(--warn); }
.st { flex: 1 1 44%; min-width: 90px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--muted); font-variant-numeric: tabular-nums; }
li.failed .st { color: var(--danger); }
.pad { flex: none; width: 24px; }

.foot { flex: none; display: flex; align-items: center; gap: 16px; height: 28px; padding: 0 12px; border-top: 1px solid var(--line); color: var(--muted); font-size: 12px; white-space: nowrap; overflow: hidden; }
.foot .warn { color: var(--warn); }

.banner {
  flex: none; display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin: 0 10px 10px; padding: 8px 8px 8px 14px; border-radius: 10px;
  background: color-mix(in srgb, var(--warn) 12%, var(--panel)); box-shadow: 0 0 0 1px var(--line); color: var(--warn); font-size: 13px;
}
/* 半宽的一栏里放不下时，说明占一行，按钮换到下一行。 */
.banner span { flex: 1 1 14em; }
.banner.notice { color: var(--text); background: color-mix(in srgb, var(--accent) 10%, var(--panel)); }

.props { display: grid; grid-template-columns: max-content 1fr; gap: 6px 14px; margin: 4px 0 0; font-size: 13px; }
.props dt { color: var(--muted); }
.props dd { margin: 0; min-width: 0; word-break: break-all; }
.props .muted { margin-left: 6px; font-size: 12px; }
.perm { display: flex; flex-direction: column; gap: 6px; }
.prow { display: flex; align-items: center; gap: 14px; font-size: 13px; }
.who { flex: none; width: 56px; color: var(--muted); }
.oct { width: 90px; }
.idn { width: 110px; }
.hint { margin: 10px 0 0; }

/* 按面板自己的宽度收起次要的列：双栏时每一栏只有一半宽。 */
@container (max-width: 720px) {
  .c-mode, .c-own { display: none; }
  .bar .filter { display: none; }
}
@container (max-width: 460px) {
  .c-time { display: none; }
}
</style>
