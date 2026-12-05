<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { NButton, NSwitch } from 'naive-ui'
import { ArrowDownToLine, ArrowRight, Ban, Check, ChevronDown, ChevronUp, Copy, Minimize2, RotateCcw } from '@lucide/vue'
import { api, ApiError, type UpdateInfo, type UpdatePhase } from '../api'
import { useConfirm } from '../ui'
import UpdateNetPane from './UpdateNetPane.vue'
import { adoptUpdate, updateInfo, updateLogs, updateOffline, updateRunning, updateTask, watchUpdate } from '../updateTask'

// 更新页面：上面是版本和任务状态，中间是进度，下面是 Agent 的执行日志。
// 页面上的进度、速度、耗时、日志全部来自 Agent，这里不做任何推算。

const props = defineProps<{ autoUpdate?: boolean; sessions: number }>()
const emit = defineEmits<{ minimize: []; 'update:autoUpdate': [value: boolean]; changed: [] }>()
const confirm = useConfirm()

const info = updateInfo
const task = updateTask
const running = updateRunning
const busy = ref(false)
const error = ref('')

// 下载方式（加速前缀、代理）配没配。更新失败又什么都没配时，提示一下可以去配。
const netConfigured = ref(true)
const netPane = ref<HTMLElement>()
const failed = computed(() => !running.value && (task.value?.state === 'failed' || !!info.value?.error))

let unwatch = () => {}
onMounted(() => (unwatch = watchUpdate()))
onBeforeUnmount(() => unwatch())

// 任务结束后，状态栏里的版本提示等也要跟着变。
watch(
  () => task.value?.state,
  (now, before) => before === 'running' && now !== 'running' && emit('changed'),
)

const STEPS: Record<'check' | 'install', { phase: UpdatePhase; label: string }[]> = {
  check: [
    { phase: 'check', label: '检查版本' },
    { phase: 'download', label: '下载' },
    { phase: 'verify', label: '校验' },
  ],
  install: [
    { phase: 'selftest', label: '自检' },
    { phase: 'backup', label: '备份' },
    { phase: 'swap', label: '替换' },
    { phase: 'restart', label: '重启' },
    { phase: 'confirm', label: '确认运行' },
  ],
}
const PHASE_TEXT: Record<UpdatePhase, string> = {
  check: '读取并校验版本清单',
  download: '下载新版本',
  verify: '校验下载的文件',
  selftest: '运行新版本自检',
  backup: '备份当前程序',
  swap: '替换程序文件',
  restart: '重启 Agent',
  confirm: '观察新版本运行是否正常',
}

const steps = computed(() => {
  const t = task.value
  if (!t) return []
  const list = STEPS[t.kind]
  const at = list.findIndex((s) => s.phase === t.phase)
  return list.map((s, i) => ({
    ...s,
    // 没成功的任务停在出事的那一步。
    state: i < at ? 'done' : i > at ? 'todo' : t.state === 'running' ? 'now' : t.state === 'succeeded' ? 'done' : 'stop',
  }))
})

const badge = computed<{ text: string; cls: string }>(() => {
  const t = task.value
  if (!t) return { text: '空闲', cls: '' }
  if (t.state === 'running') return { text: t.kind === 'install' ? '安装中' : t.phase === 'check' ? '检查中' : '下载中', cls: 'run' }
  if (t.state === 'failed') return { text: '失败', cls: 'bad' }
  if (t.state === 'canceled') return { text: '已取消', cls: 'warn' }
  if (t.kind === 'install') return { text: '更新完成', cls: 'ok' }
  return t.to ? { text: '已下载，待安装', cls: 'ok' } : { text: '已是最新', cls: 'ok' }
})

// 安装任务重启之后，正在运行的已经是目标版本，左边改放更新前的版本。
const installed = computed(() => task.value?.kind === 'install' && task.value.to === info.value?.current)
const target = computed(() => task.value?.to || (info.value?.available ? info.value.latest : '') || '')
// 算不出百分比时（下载以外的阶段）用不确定进度条。
const percent = computed(() => task.value?.percent)
const indeterminate = computed(() => running.value && percent.value === undefined)

const phaseText = computed(() => {
  const t = task.value
  if (!t) return '还没有执行过更新任务'
  if (t.state === 'running') return updateOffline.value ? 'Agent 正在重启，等它回来…' : PHASE_TEXT[t.phase]
  if (t.state === 'failed') return t.error || '任务失败'
  if (t.state === 'canceled') return '任务已取消，程序和数据没有改动'
  if (t.kind === 'install') return `已更新到 ${t.to}`
  return t.to ? `新版本 ${t.to} 已下载并校验` : `当前 ${t.from} 已是最新版本`
})

function bytes(n: number) {
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + ' GB'
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(1) + ' MB'
  if (n >= 1 << 10) return (n / (1 << 10)).toFixed(0) + ' KB'
  return n.toFixed(0) + ' B'
}
function duration(ms: number) {
  const s = Math.floor(ms / 1000)
  const pad = (n: number) => String(n).padStart(2, '0')
  return s >= 3600 ? `${Math.floor(s / 3600)}:${pad(Math.floor(s / 60) % 60)}:${pad(s % 60)}` : `${pad(Math.floor(s / 60))}:${pad(s % 60)}`
}
function clock(iso: string) {
  const d = new Date(iso)
  const pad = (n: number, w = 2) => String(n).padStart(w, '0')
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}.${pad(d.getMilliseconds(), 3)}`
}
const LEVEL = { info: 'INFO', success: ' OK ', warn: 'WARN', error: 'FAIL' } as const

// ---- 操作 ----

async function act(fn: () => Promise<UpdateInfo>) {
  busy.value = true
  error.value = ''
  try {
    await adoptUpdate(await fn())
    emit('changed')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

const check = () => act(api.checkUpdate)

async function install() {
  const warn =
    props.sessions > 0
      ? `有 ${props.sessions} 个终端会话。它们会保留，Agent 重启后重新输入主密码就能接回；经出口节点的会话要在会话保留时长之内登录，否则对端会放弃。`
      : '安装完成后 Agent 会重启，需要重新输入主密码。'
  if (!(await confirm({ title: `现在安装 ${info.value?.latest} 并重启 Agent？`, content: warn, confirmText: '安装并重启' }))) return
  act(api.applyUpdate)
}

async function cancel() {
  if (!(await confirm({ title: '取消这次任务？', content: '现在取消是安全的：程序文件还没有被改动，已下载的部分会丢弃。', confirmText: '取消任务', cancelText: '继续执行', danger: true }))) return
  act(api.cancelUpdate)
}

// 重试：安装失败而新版本还在，就接着装；否则从检查重新来。
const retry = () => (task.value?.kind === 'install' && info.value?.staged ? install() : check())
const canRetry = computed(() => !running.value && (task.value?.state === 'failed' || task.value?.state === 'canceled'))

// ---- 日志面板 ----

function readFlag(key: string) {
  try {
    return localStorage.getItem(key) === '1'
  } catch {
    return false
  }
}
const collapsed = ref(readFlag('webssh.updateLogCollapsed'))
function toggleCollapsed() {
  collapsed.value = !collapsed.value
  try {
    localStorage.setItem('webssh.updateLogCollapsed', collapsed.value ? '1' : '0')
  } catch {
    /* 存不下就只在本次打开期间生效 */
  }
  if (!collapsed.value) nextTick(toBottom)
}

const logBox = ref<HTMLElement>()
const follow = ref(true)
const copied = ref(false)

function toBottom() {
  const el = logBox.value
  if (el) el.scrollTop = el.scrollHeight
}
// 用户往上翻就停止跟随，翻回底部或点按钮再恢复。
function onScroll() {
  const el = logBox.value
  if (el) follow.value = el.scrollHeight - el.scrollTop - el.clientHeight < 24
}
function toggleFollow() {
  follow.value = !follow.value
  if (follow.value) toBottom()
}
watch(
  () => updateLogs.value.length,
  () => follow.value && nextTick(toBottom),
)
onMounted(() => nextTick(toBottom))

async function copyLogs() {
  const text = updateLogs.value.map((l) => `${l.time} ${LEVEL[l.level].trim()} ${l.msg}`).join('\n')
  try {
    await navigator.clipboard.writeText(text)
  } catch {
    // 经局域网用 HTTP 访问时没有剪贴板接口，退回老办法。
    const ta = document.createElement('textarea')
    ta.value = text
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    document.execCommand('copy')
    ta.remove()
  }
  copied.value = true
  window.setTimeout(() => (copied.value = false), 1500)
}
</script>

<template>
  <div class="update-pane">
    <!-- 版本与任务状态 -->
    <div class="head">
      <div class="ver">
        <span class="k">{{ installed ? '更新前版本' : '当前版本' }}</span>
        <span class="v mono">{{ (installed ? task?.from : info?.current) ?? '—' }}</span>
      </div>
      <ArrowRight :size="16" class="arrow" />
      <div class="ver">
        <span class="k">{{ installed ? '当前版本' : '目标版本' }}</span>
        <span class="v mono" :class="{ none: !target }">{{ target || '—' }}</span>
      </div>
      <span class="spacer" />
      <span class="badge" :class="badge.cls" role="status"><span v-if="running" class="pulse" />{{ badge.text }}</span>
    </div>

    <!-- 进度 -->
    <div class="prog">
      <div
        class="bar"
        :class="[{ indet: indeterminate }, task?.state]"
        role="progressbar"
        aria-valuemin="0"
        aria-valuemax="100"
        :aria-valuenow="percent === undefined ? undefined : Math.round(percent)"
        :aria-valuetext="indeterminate ? phaseText : undefined"
      >
        <div class="fill" :style="{ width: indeterminate ? undefined : (percent ?? 0) + '%' }" />
      </div>
      <div class="meta">
        <span class="phase" :class="task?.state">{{ phaseText }}</span>
        <span class="spacer" />
        <span v-if="percent !== undefined" class="num pct">{{ Math.floor(percent) }}%</span>
        <span v-else-if="running" class="num muted">进度无法估算</span>
      </div>
      <div v-if="task" class="stats">
        <ol class="steps" aria-label="执行阶段">
          <li v-for="s in steps" :key="s.phase" :class="s.state" :aria-current="s.state === 'now' ? 'step' : undefined">
            <Check v-if="s.state === 'done'" :size="11" />{{ s.label }}
          </li>
        </ol>
        <span class="spacer" />
        <span v-if="task.phase === 'download' && task.bytesTotal" class="num">{{ bytes(task.bytesDone ?? 0) }} / {{ bytes(task.bytesTotal) }}</span>
        <span v-if="running && task.phase === 'download'" class="num">{{ bytes(task.speed ?? 0) }}/s</span>
        <span class="num" title="耗时">{{ duration(task.elapsedMs) }}</span>
      </div>
    </div>

    <div class="actions">
      <NButton v-if="!running" size="small" :loading="busy" :disabled="busy" @click="check">检查更新</NButton>
      <NButton v-if="!running && info?.staged" size="small" type="primary" :disabled="busy" @click="install">
        <template #icon><ArrowDownToLine :size="14" /></template>
        安装 {{ info.latest }} 并重启
      </NButton>
      <NButton v-if="canRetry" size="small" :disabled="busy" @click="retry">
        <template #icon><RotateCcw :size="14" /></template>
        重试
      </NButton>
      <NButton v-if="running" size="small" :disabled="busy || !task?.cancelable" :title="task?.cancelable ? '' : '已经开始改动程序文件，不能取消'" @click="cancel">
        <template #icon><Ban :size="14" /></template>
        取消
      </NButton>
      <span class="spacer" />
      <NButton v-if="running" size="small" quaternary title="关闭设置，任务继续在后台执行，进度显示在状态栏" @click="emit('minimize')">
        <template #icon><Minimize2 :size="14" /></template>
        最小化
      </NButton>
    </div>
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>
    <p v-if="!running && info?.error && task?.state !== 'failed'" class="callout warn">上次检查失败：{{ info.error }}</p>
    <p v-if="failed && !netConfigured" class="callout">
      如果是连不上 GitHub，可以
      <a href="#" @click.prevent="netPane?.scrollIntoView({ behavior: 'smooth' })">在下面的"下载方式"里配置加速前缀或代理</a>。
    </p>
    <p v-if="info?.rolledBack" class="callout warn">上次更新到 {{ info.rolledBack }} 后无法启动，已自动回滚。这个版本不会再安装。</p>

    <!-- 日志 -->
    <div class="term" :class="{ collapsed }">
      <div class="term-bar">
        <button type="button" class="tbtn title" :aria-expanded="!collapsed" @click="toggleCollapsed">
          <component :is="collapsed ? ChevronDown : ChevronUp" :size="14" />
          执行日志<span class="count">{{ updateLogs.length }}</span>
        </button>
        <span class="spacer" />
        <template v-if="!collapsed">
          <button type="button" class="tbtn" :class="{ on: follow }" :aria-pressed="follow" title="有新日志时自动滚到底部" @click="toggleFollow">
            <ArrowDownToLine :size="13" />自动滚动
          </button>
          <button type="button" class="tbtn" :disabled="!updateLogs.length" @click="copyLogs">
            <component :is="copied ? Check : Copy" :size="13" />{{ copied ? '已复制' : '复制' }}
          </button>
        </template>
      </div>
      <div v-show="!collapsed" ref="logBox" class="term-body" role="log" aria-live="off" tabindex="0" @scroll="onScroll">
        <div v-for="l in updateLogs" :key="l.seq" class="ln" :class="l.level">
          <span class="ts">{{ clock(l.time) }}</span><span class="lv">{{ LEVEL[l.level] }}</span><span class="msg">{{ l.msg }}</span>
        </div>
        <div v-if="!updateLogs.length" class="ln empty">暂无日志。点"检查更新"开始一次任务。</div>
        <div v-if="running" class="ln cursor"><span class="caret" /></div>
      </div>
    </div>

    <div class="setting">
      <div>
        <div class="title">自动更新</div>
        <p class="hint">每 6 小时检查一次。没有终端会话时自动安装并重启；有会话时只下载，等你点"安装并重启"。</p>
      </div>
      <NSwitch :value="autoUpdate" :disabled="autoUpdate === undefined" @update:value="(v: boolean) => emit('update:autoUpdate', v)" />
    </div>

    <div ref="netPane">
      <UpdateNetPane @configured="(v) => (netConfigured = v)" />
    </div>
  </div>
</template>

<style scoped>
.update-pane { display: flex; flex-direction: column; min-height: 100%; }
.num { font-variant-numeric: tabular-nums; }

.head { display: flex; align-items: center; gap: 14px; padding: 12px 14px; border-radius: 10px; background: var(--hover); }
.ver { display: flex; flex-direction: column; gap: 1px; min-width: 0; }
.ver .k { font-size: 11px; color: var(--muted); }
.ver .v { font-size: 15px; font-weight: 600; word-break: normal; }
.ver .v.none { color: var(--faint); font-weight: 400; }
.arrow { flex: none; color: var(--faint); }
.badge {
  flex: none; display: inline-flex; align-items: center; gap: 6px; height: 24px; padding: 0 10px;
  border-radius: 999px; font-size: 12px; background: var(--active); color: var(--muted);
}
.badge.run { background: var(--accent-soft); color: var(--accent); }
.badge.ok { background: color-mix(in srgb, var(--ok) 16%, transparent); color: var(--ok); }
.badge.warn { background: color-mix(in srgb, var(--warn) 16%, transparent); color: var(--warn); }
.badge.bad { background: color-mix(in srgb, var(--danger) 16%, transparent); color: var(--danger); }
.pulse { width: 6px; height: 6px; border-radius: 50%; background: currentColor; animation: pulse 1.2s ease-in-out infinite; }
@keyframes pulse { 50% { opacity: 0.25; } }

.prog { margin: 16px 0 12px; }
.bar { position: relative; height: 8px; border-radius: 999px; background: var(--active); overflow: hidden; }
.fill { height: 100%; border-radius: inherit; background: var(--accent); transition: width 0.3s var(--ease); }
.bar.succeeded .fill { background: var(--ok); }
.bar.failed .fill { background: var(--danger); }
.bar.canceled .fill { background: var(--warn); }
.bar.indet .fill { position: absolute; width: 34%; animation: slide 1.4s ease-in-out infinite; }
@keyframes slide { from { left: -34%; } to { left: 100%; } }
.meta, .stats { display: flex; align-items: center; gap: 12px; margin-top: 8px; font-size: 13px; }
.stats { font-size: 12px; color: var(--muted); }
.phase { min-width: 0; }
.phase.failed { color: var(--danger); }
.phase.canceled { color: var(--warn); }
.pct { font-weight: 600; }
.steps { display: flex; flex-wrap: wrap; gap: 4px; margin: 0; padding: 0; list-style: none; }
.steps li { display: inline-flex; align-items: center; gap: 3px; padding: 1px 8px; border-radius: 999px; background: var(--hover); color: var(--faint); }
.steps li.done { color: var(--ok); }
.steps li.now { background: var(--accent-soft); color: var(--accent); }
.steps li.stop { background: color-mix(in srgb, var(--danger) 14%, transparent); color: var(--danger); }

.actions { display: flex; align-items: center; gap: 8px; margin-bottom: 12px; min-height: 28px; }

/* 终端风格的日志面板：深浅主题下都是深色底。 */
.term { flex: 1; display: flex; flex-direction: column; min-height: 220px; border-radius: 10px; overflow: hidden; background: #101114; color: #d4d7dd; box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.06); }
.term.collapsed { flex: none; min-height: 0; }
.term-bar { flex: none; display: flex; align-items: center; gap: 4px; height: 32px; padding: 0 6px; background: rgba(255, 255, 255, 0.05); }
.tbtn {
  display: inline-flex; align-items: center; gap: 5px; height: 24px; padding: 0 8px; border: 0; border-radius: 6px;
  background: transparent; color: #9aa0aa; font: inherit; font-size: 12px; cursor: pointer;
}
.tbtn:hover:not(:disabled) { background: rgba(255, 255, 255, 0.08); color: #e6e8ec; }
.tbtn:disabled { opacity: 0.4; cursor: default; }
.tbtn:focus-visible { outline: 2px solid var(--accent); outline-offset: -1px; }
.tbtn.on { color: #6cb6ff; }
.tbtn.title { color: #d4d7dd; }
.count { margin-left: 2px; padding: 0 6px; border-radius: 999px; background: rgba(255, 255, 255, 0.1); font-size: 11px; font-variant-numeric: tabular-nums; }
.term-body { flex: 1; min-height: 0; overflow-y: auto; padding: 8px 12px 10px; font: 12px/1.65 var(--mono); }
.term-body:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.ln { display: flex; gap: 10px; white-space: pre-wrap; word-break: break-all; }
.ln .ts { flex: none; color: #6b7280; }
.ln .lv { flex: none; white-space: pre; color: #6cb6ff; }
.ln .msg { min-width: 0; }
.ln.success .lv, .ln.success .msg { color: #4ade80; }
.ln.warn .lv, .ln.warn .msg { color: #f2c14e; }
.ln.error .lv, .ln.error .msg { color: #ff7b72; }
.ln.empty { color: #6b7280; }
.caret { display: inline-block; width: 7px; height: 14px; margin-top: 3px; background: #9aa0aa; animation: pulse 1s steps(2) infinite; }

.setting { display: flex; align-items: center; justify-content: space-between; gap: 20px; margin-top: 14px; }
.setting .title { font-size: 13px; }
.setting .hint { margin: 2px 0 0; }
.setting > :last-child { flex: none; }
</style>
