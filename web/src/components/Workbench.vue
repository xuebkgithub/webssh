<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { api, ApiError, type Asset, type ConnectStep, type Folder, type NodeInfo, type PathChoice, type Status } from '../api'
import AssetDialog from './AssetDialog.vue'
import LoginForm from './LoginForm.vue'
import NodesDialog from './NodesDialog.vue'
import SettingsDialog from './SettingsDialog.vue'
import TerminalPane, { type PaneState } from './TerminalPane.vue'

const props = defineProps<{ status: Status; unreachable: boolean }>()
const emit = defineEmits<{ refresh: [] }>()

interface Tab {
  id: string
  assetId: string
  title: string
  path: string
  pathName: string
  state: PaneState
  detail: string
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
const notice = ref('')
const syncing = ref(false)
const stage = ref<HTMLElement>()

const editing = ref<Asset | null | undefined>(undefined) // undefined 关闭，null 新建
const showSettings = ref(false)
const showNodes = ref(false)
const nodes = ref<NodeInfo[]>([])
const hostKeyPrompt = ref<{
  asset: Asset
  fingerprint: string
  path: string
  pathName: string
  choices: PathChoice[]
} | null>(null)
const failure = ref<{ asset: Asset; code: string; message: string; steps: ConnectStep[] } | null>(null)

function flash(msg: string) {
  notice.value = msg
  window.setTimeout(() => {
    if (notice.value === msg) notice.value = ''
  }, 6000)
}

function report(e: unknown) {
  const err = e as ApiError
  if (err.code === 'UNAUTHORIZED' || err.code === 'VAULT_LOCKED') emit('refresh')
  else flash(err.message)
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
        tabs.value.push({ id: s.id, assetId: s.assetId, title: s.title, path: s.path, pathName: s.pathName ?? '', state: 'connecting', detail: '' })
      }
    }
    if (!activeTab.value && tabs.value.length) activeTab.value = tabs.value[0].id
  } catch (e) {
    report(e)
  }
}

onMounted(() => {
  load()
  loadSessions()
})
// 解锁后（包括自动锁定后重新输入主密码）重新拉取资产。
watch(() => props.status.unlocked, (on) => on && load())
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
      state: 'connecting',
      detail: '',
    })
    activeTab.value = session.id
    if (warning) flash(warning)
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
  if (tab.state === 'open' && !window.confirm(`关闭"${tab.title}"会结束这个 SSH 会话，确定吗？`)) return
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
  if (!asset) return flash('这条资产已不存在')
  const i = tabs.value.indexOf(tab)
  tabs.value.splice(i, 1)
  api.closeSession(tab.id).catch(() => {})
  connect(asset)
}

function pathLabel(t: Tab) {
  if (t.path === 'direct') return '直连'
  return `经 ${t.pathName || nodes.value.find((n) => n.id === t.path)?.name || t.path}`
}

const relayHint = computed(() => {
  const r = props.status.relay
  if (!r?.configured) return null
  if (!r.connected) return { cls: 'warn', text: '● Relay 连不上', title: r.error ?? '' }
  if (r.exit?.needsReenroll) return { cls: 'warn', text: '● 本机出口需重新登记', title: '' }
  if (r.exit && !r.exit.connected) return { cls: 'warn', text: '● 本机出口未上线', title: r.exit.error ?? '' }
  const exit = r.exit ? ` · 本机出口在线${r.exit.tunnels ? `（${r.exit.tunnels} 条隧道）` : ''}` : ''
  return { cls: 'ok', text: `● Relay 已连通${exit}`, title: `在线节点 ${r.nodesOnline ?? 0} 个` }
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
  if (!window.confirm('锁定后所有浏览器都需要重新输入主密码。已打开的 SSH 会话会保留。')) return
  await api.lock().catch(() => {})
  emit('refresh')
}

async function addFolder() {
  const name = window.prompt('新分组的名称')
  if (!name?.trim()) return
  try {
    await api.createFolder(name.trim())
    await load()
  } catch (e) {
    report(e)
  }
}

async function renameFolder(id: string, current: string) {
  const name = window.prompt('分组名称', current)
  if (!name?.trim() || name === current) return
  try {
    await api.renameFolder(id, name.trim())
    await load()
  } catch (e) {
    report(e)
  }
}

async function removeFolder(id: string, name: string) {
  if (!window.confirm(`删除分组"${name}"？其中的资产会变为未分组。`)) return
  try {
    await api.deleteFolder(id)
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
</script>

<template>
  <div class="bench">
    <aside class="side">
      <header>
        <strong>WebSSH</strong>
        <span class="spacer" />
        <button class="ghost" title="从 Vaultwarden 同步" :disabled="syncing || !status.unlocked" @click="sync">
          {{ syncing ? '同步中' : '同步' }}
        </button>
        <button class="ghost" title="出口节点与 Relay" :disabled="!status.unlocked" @click="showNodes = true">节点</button>
        <button class="ghost" title="设置" @click="showSettings = true">设置</button>
        <button class="ghost" title="锁定保险库" @click="lock">锁定</button>
      </header>
      <div class="tools">
        <input v-model="search" type="search" placeholder="搜索名称、地址、用户名" />
        <button title="新建资产" :disabled="!status.unlocked" @click="editing = null">新建</button>
      </div>
      <nav class="tree">
        <section v-for="g in groups" :key="g.id">
          <div class="group" @click="toggle(g.id)">
            <span class="caret">{{ collapsed.has(g.id) ? '▸' : '▾' }}</span>
            <span class="gname">{{ g.name }}</span>
            <span class="count">{{ g.assets.length }}</span>
            <template v-if="g.id">
              <button class="ghost mini" title="重命名" @click.stop="renameFolder(g.id, g.name)">改名</button>
              <button class="ghost mini" title="删除分组" @click.stop="removeFolder(g.id, g.name)">删除</button>
            </template>
          </div>
          <ul v-if="!collapsed.has(g.id)">
            <li
              v-for="a in g.assets"
              :key="a.id"
              :class="{ busy: connecting === a.id }"
              tabindex="0"
              @dblclick="connect(a)"
              @keydown.enter="connect(a)"
            >
              <div class="meta">
                <div class="name">{{ a.name }}</div>
                <div class="addr">{{ a.username }}@{{ a.host }}<template v-if="a.port !== 22">:{{ a.port }}</template></div>
              </div>
              <button class="ghost mini" @click.stop="editing = a">编辑</button>
              <button class="mini" :disabled="!!connecting" @click.stop="connect(a)">
                {{ connecting === a.id ? '连接中' : '连接' }}
              </button>
            </li>
            <li v-if="!g.assets.length" class="empty">{{ search ? '没有匹配的资产' : '还没有资产' }}</li>
          </ul>
        </section>
        <button class="ghost add-group" :disabled="!status.unlocked || !status.online" @click="addFolder">＋ 新建分组</button>
        <p v-if="unreadable" class="warn pad">有 {{ unreadable }} 条保险库条目无法读取（加密格式不受支持或密文损坏）。</p>
      </nav>
    </aside>

    <main class="main">
      <div v-if="tabs.length" class="tabs" role="tablist">
        <div
          v-for="t in tabs"
          :key="t.id"
          class="tab"
          role="tab"
          :class="{ active: t.id === activeTab }"
          :aria-selected="t.id === activeTab"
          :title="t.detail"
          @click="activeTab = t.id"
          @auxclick.middle="closeTab(t)"
        >
          <span class="dot" :class="t.state" />
          <span class="title">{{ t.title }}</span>
          <span class="path" :class="{ relay: t.path !== 'direct' }">{{ pathLabel(t) }}</span>
          <button class="ghost mini" title="关闭会话" @click.stop="closeTab(t)">×</button>
        </div>
      </div>
      <div ref="stage" class="stage">
        <div v-for="t in tabs" v-show="t.id === activeTab" :key="t.id" class="layer">
          <TerminalPane
            :ref="(el) => el && panes.set(t.id, el as InstanceType<typeof TerminalPane>)"
            :session-id="t.id"
            :active="t.id === activeTab"
            @state="(s, d) => ((t.state = s), (t.detail = d))"
          >
            <template #banner-actions>
              <button v-if="t.state === 'exited' || t.state === 'lost'" @click="reconnect(t)">重新连接</button>
              <button v-if="t.state === 'exited' || t.state === 'lost'" @click="closeTab(t)">关闭标签</button>
            </template>
          </TerminalPane>
        </div>
        <div v-if="!tabs.length" class="welcome">
          <p>双击左侧的资产，或选中后按回车，打开终端。</p>
          <p class="hint">复制：选中后按 Ctrl+Shift+C（macOS 用 ⌘C）。粘贴：Ctrl+Shift+V（macOS 用 ⌘V）。</p>
        </div>
      </div>
      <footer class="statusbar">
        <span :class="status.online ? 'ok' : 'warn'">{{ status.online ? '● 在线' : '● 离线（只读）' }}</span>
        <span>上次同步 {{ lastSync }}</span>
        <a v-if="relayHint" href="#" :class="relayHint.cls" :title="relayHint.title" @click.prevent="showNodes = true">{{ relayHint.text }}</a>
        <a v-if="status.relay?.updateAvailable" href="#" class="upd" @click.prevent="showNodes = true">Relay 有新版本 {{ status.relay.latest }}</a>
        <span v-if="unreachable" class="error">连不上 Agent</span>
        <span v-if="notice" class="warn notice">{{ notice }}</span>
        <span class="spacer" />
        <span>{{ status.email }}</span>
        <span v-if="status.lan" class="warn">局域网访问已打开</span>
        <a v-if="status.update?.available" href="#" class="upd" @click.prevent="showSettings = true">
          有新版本 {{ status.update.latest }}
        </a>
        <span>v{{ status.version }}</span>
      </footer>
    </main>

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
      v-if="showSettings"
      :update="status.update"
      :sessions="status.sessions ?? 0"
      @close="showSettings = false"
      @changed="emit('refresh')"
    />

    <NodesDialog
      v-if="showNodes"
      :online="status.online"
      @close="((showNodes = false), loadNodes())"
      @changed="emit('refresh')"
    />

    <div v-if="hostKeyPrompt" class="backdrop">
      <div class="dialog" role="alertdialog">
        <h2>首次连接：确认主机指纹</h2>
        <p>
          还没有信任过 <strong>{{ hostKeyPrompt.asset.name }}</strong>（{{ hostKeyPrompt.asset.host }}:{{ hostKeyPrompt.asset.port }}）。
          请核对下面的指纹与主机上的一致。确认前不会发送密码或私钥。
        </p>
        <p class="mono fp">{{ hostKeyPrompt.fingerprint }}</p>
        <p class="route">
          这是<strong>{{ hostKeyPrompt.pathName }}</strong>看到的主机。
          <template v-if="hostKeyPrompt.choices.length > 1">
            改用：
            <button
              v-for="c in hostKeyPrompt.choices.filter((c) => c.path !== hostKeyPrompt!.path)"
              :key="c.path"
              class="mini"
              :disabled="!!connecting"
              @click="choosePath(c.path)"
            >
              {{ c.name }}
            </button>
          </template>
        </p>
        <p class="hint">在主机上执行 <code>for f in /etc/ssh/ssh_host_*_key.pub; do ssh-keygen -lf $f; done</code> 会列出它的几个指纹，其中一个应与上面相同。确认后公钥会保存到保险库。</p>
        <div class="actions">
          <button @click="hostKeyPrompt = null">取消</button>
          <button class="primary" :disabled="!!connecting" @click="acceptHostKey">指纹一致，信任并连接</button>
        </div>
      </div>
    </div>

    <div v-if="failure" class="backdrop" @mousedown.self="failure = null">
      <div class="dialog" role="alertdialog">
        <h2>连接 {{ failure.asset.name }} 失败</h2>
        <p :class="failure.code === 'HOST_KEY_MISMATCH' ? 'error' : ''">{{ failure.message }}</p>
        <p v-if="failure.code === 'HOST_KEY_MISMATCH'" class="hint">
          可能是主机重装过系统，也可能是当前网络里有另一台地址相同的机器，或有人在冒充这台主机。
          确认是主机自己换了密钥后，在资产的编辑界面里勾选"不再信任"，再重新连接。
        </p>
        <p class="hint">
          {{ failure.asset.username }}@{{ failure.asset.host }}:{{ failure.asset.port }} · 错误码 {{ failure.code }}
        </p>
        <ol v-if="failure.steps.length" class="steps">
          <li v-for="(st, i) in failure.steps" :key="i" :class="st.ok ? 'ok' : 'bad'">
            <strong>{{ st.name }}</strong>：{{ st.message }}
          </li>
        </ol>
        <div class="actions">
          <button @click="((editing = failure.asset), (failure = null))">编辑资产</button>
          <button @click="retry">重试</button>
          <button class="primary" @click="failure = null">知道了</button>
        </div>
      </div>
    </div>

    <div v-if="!status.unlocked" class="backdrop">
      <div class="dialog">
        <h2>保险库已锁定</h2>
        <p class="hint">已打开的终端仍然可用。查看资产或打开新连接需要重新输入主密码。</p>
        <LoginForm submit-label="解锁" :retry-after="status.loginRetryAfter" @done="emit('refresh')" />
      </div>
    </div>
  </div>
</template>

<style scoped>
.bench { height: 100%; display: flex; }
.spacer { flex: 1; }
.side { width: 290px; flex: none; display: flex; flex-direction: column; background: var(--panel); border-right: 1px solid var(--line); }
.side header { display: flex; align-items: center; padding: 10px 8px 6px 14px; }
.tools { display: flex; gap: 6px; padding: 4px 10px 10px; }
.tools button { flex: none; }
.tree { flex: 1; overflow-y: auto; padding-bottom: 10px; }
.group { display: flex; align-items: center; gap: 6px; padding: 5px 10px; color: var(--muted); font-size: 12px; cursor: pointer; user-select: none; }
.group .gname { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.group .mini { visibility: hidden; }
.group:hover .mini { visibility: visible; }
.caret { width: 10px; }
.count { opacity: 0.7; }
ul { list-style: none; margin: 0; padding: 0; }
li { display: flex; align-items: center; gap: 4px; padding: 6px 10px 6px 26px; cursor: default; }
li:hover, li:focus-visible { background: var(--panel-2); outline: none; }
li.busy { opacity: 0.6; }
li .meta { flex: 1; min-width: 0; }
li .name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
li .addr { color: var(--muted); font: 12px var(--mono); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
li .ghost { visibility: hidden; }
li:hover .ghost, li:focus-within .ghost { visibility: visible; }
li.empty { color: var(--muted); font-size: 12px; }
.mini { padding: 2px 8px; font-size: 12px; }
.add-group { margin: 8px 10px 0; font-size: 12px; }
.pad { padding: 8px 14px; }

.main { flex: 1; min-width: 0; display: flex; flex-direction: column; }
.tabs { display: flex; overflow-x: auto; background: var(--panel); border-bottom: 1px solid var(--line); }
.tab { display: flex; align-items: center; gap: 8px; padding: 7px 6px 7px 12px; border-right: 1px solid var(--line); cursor: pointer; white-space: nowrap; color: var(--muted); }
.tab.active { background: var(--bg); color: var(--text); box-shadow: inset 0 2px 0 var(--accent); }
.tab .path { font-size: 11px; padding: 0 6px; border: 1px solid var(--line); border-radius: 999px; }
.tab .path.relay { border-color: var(--accent); color: var(--accent); }
.route { font-size: 13px; }
.route .mini { margin-left: 6px; }
.steps { margin: 0 0 12px; padding-left: 20px; font-size: 13px; }
.steps li { margin: 3px 0; list-style: decimal; display: list-item; padding: 0; cursor: auto; }
.steps li:hover { background: none; }
.steps .bad { color: var(--warn); }
.steps .ok { color: var(--ok); }
.statusbar a.ok, .statusbar a.warn { text-decoration: none; }
.dot { width: 8px; height: 8px; border-radius: 50%; background: var(--muted); }
.dot.open { background: var(--ok); }
.dot.connecting { background: var(--warn); }
.dot.exited, .dot.lost { background: var(--danger); }
.stage { flex: 1; min-height: 0; position: relative; }
.layer { position: absolute; inset: 0; }
.welcome { height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 4px; color: var(--muted); text-align: center; padding: 20px; }
.statusbar { display: flex; gap: 16px; align-items: center; padding: 4px 12px; font-size: 12px; color: var(--muted); background: var(--panel); border-top: 1px solid var(--line); white-space: nowrap; overflow: hidden; }
.statusbar .ok { color: var(--ok); }
.notice { overflow: hidden; text-overflow: ellipsis; }
.upd { color: var(--accent); }
.fp { font-size: 14px; padding: 10px 12px; background: var(--bg); border: 1px solid var(--line); border-radius: var(--radius); }
code { font-family: var(--mono); font-size: 12px; }

@media (max-width: 720px) {
  .bench { flex-direction: column; }
  .side { width: auto; max-height: 40%; border-right: 0; border-bottom: 1px solid var(--line); }
}
</style>
