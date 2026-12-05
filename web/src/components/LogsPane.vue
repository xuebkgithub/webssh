<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { NInput, NSelect, NSwitch } from 'naive-ui'
import { ArrowDownToLine, Download } from '@lucide/vue'
import { api, ApiError, type LogEntry, type LogLevel } from '../api'

// 日志页：内容全部来自 Agent 内存里最近的一段日志，每隔一会儿取一次增量。
// 筛选（级别、模块、机器、关键字）只在浏览器里做，切换筛选条件不用重新请求。
// 有两份日志：运行日志（agent.log）和文件操作日志（files.log，谁在哪台机器上动了哪个文件）。

const MAX = 5000
const entries = ref<LogEntry[]>([])
const last = ref(0)
const verbose = ref(false)
const file = ref('')
const error = ref('')
let timer: number | undefined
let loading = false
// 看哪一份：空是运行日志，files 是文件操作日志。两份的序号各算各的。
const source = ref<'' | 'files'>('')

async function poll() {
  if (loading) return
  loading = true
  const src = source.value
  try {
    const b = await api.logs(last.value, src)
    if (src !== source.value) return
    // Agent 重启后序号从头开始：丢掉旧的，重新取。
    if (b.last < last.value) {
      entries.value = []
      last.value = 0
      return
    }
    if (b.entries.length) {
      const all = entries.value.concat(b.entries)
      entries.value = all.length > MAX ? all.slice(all.length - MAX) : all
    }
    last.value = b.last
    verbose.value = b.verbose
    file.value = b.file
    error.value = ''
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    loading = false
  }
}

watch(source, () => {
  entries.value = []
  last.value = 0
  file.value = ''
  component.value = ''
  machine.value = ''
  poll()
})

onMounted(() => {
  poll()
  timer = window.setInterval(poll, 1500)
})
onBeforeUnmount(() => window.clearInterval(timer))

// ---- 筛选 ----

const RANK: Record<LogLevel, number> = { debug: 0, info: 1, warn: 2, error: 3 }
const level = ref<LogLevel>('debug')
const component = ref('')
const machine = ref('')
const keyword = ref('')

const levelOptions = [
  { label: '全部级别', value: 'debug' },
  { label: '信息及以上', value: 'info' },
  { label: '警告及以上', value: 'warn' },
  { label: '只看错误', value: 'error' },
]
const NAMES: Record<string, string> = {
  agent: '主程序',
  auth: '登录与锁定',
  vault: '保险库',
  connect: '连接',
  session: '会话',
  tunnel: '隧道',
  node: '出口节点',
  tailscale: 'Tailscale',
  update: '更新',
  web: '接口',
  files: '文件操作',
}
const componentOptions = computed(() => {
  const seen = new Set(entries.value.map((e) => e.component))
  const list = Object.keys(NAMES).filter((k) => seen.has(k))
  for (const k of seen) if (!NAMES[k]) list.push(k)
  return [{ label: '全部模块', value: '' }, ...list.map((k) => ({ label: `${NAMES[k] ?? k}（${k}）`, value: k }))]
})

// 机器：日志里出现过的资产、出口节点和本机。同一台机器改过名时用最近的名称。
const machineOptions = computed(() => {
  const names = new Map<string, string>()
  for (const e of entries.value) if (e.machine) names.set(e.machine, e.machineName || e.machine)
  const list = [...names].sort((a, b) => a[1].localeCompare(b[1], 'zh'))
  return [{ label: '全部机器', value: '' }, ...list.map(([id, name]) => ({ label: name, value: id }))]
})
// 选中的机器已经不在内存里的日志中时，回到"全部机器"。
watch(machineOptions, (opts) => {
  if (machine.value && !opts.some((o) => o.value === machine.value)) machine.value = ''
})

const shown = computed(() => {
  const min = RANK[level.value]
  const kw = keyword.value.trim().toLowerCase()
  return entries.value.filter(
    (e) =>
      RANK[e.level] >= min &&
      (!component.value || e.component === component.value) &&
      (!machine.value || e.machine === machine.value) &&
      (!kw || e.msg.toLowerCase().includes(kw) || (e.machineName ?? '').toLowerCase().includes(kw)),
  )
})

async function setVerbose(on: boolean) {
  try {
    verbose.value = (await api.setLogsVerbose(on)).verbose
  } catch (e) {
    error.value = (e as ApiError).message
  }
}

// ---- 滚动 ----

const box = ref<HTMLElement>()
const follow = ref(true)
function toBottom() {
  const el = box.value
  if (el) el.scrollTop = el.scrollHeight
}
// 往上翻就停止跟随，翻回底部或点按钮再恢复。
function onScroll() {
  const el = box.value
  if (el) follow.value = el.scrollHeight - el.scrollTop - el.clientHeight < 24
}
function toggleFollow() {
  follow.value = !follow.value
  if (follow.value) toBottom()
}
watch(
  () => [shown.value.length, shown.value[shown.value.length - 1]?.seq],
  () => follow.value && nextTick(toBottom),
)

const LEVEL: Record<LogLevel, string> = { debug: '调试', info: '信息', warn: '警告', error: '错误' }
function clock(iso: string) {
  const d = new Date(iso)
  const p = (n: number, w = 2) => String(n).padStart(w, '0')
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}.${p(d.getMilliseconds(), 3)}`
}
</script>

<template>
  <div class="logs-pane">
    <div class="source" role="tablist" aria-label="日志来源">
      <button type="button" role="tab" :aria-selected="source === ''" :class="{ on: source === '' }" @click="source = ''">运行日志</button>
      <button type="button" role="tab" :aria-selected="source === 'files'" :class="{ on: source === 'files' }" @click="source = 'files'">文件操作</button>
    </div>
    <div class="filters">
      <NSelect v-model:value="level" :options="levelOptions" size="small" class="sel" aria-label="级别" />
      <NSelect v-if="!source" v-model:value="component" :options="componentOptions" size="small" class="sel wide" aria-label="模块" />
      <NSelect v-model:value="machine" :options="machineOptions" size="small" class="sel wide" filterable aria-label="机器" />
      <NInput v-model:value="keyword" size="small" clearable placeholder="按内容筛选" class="kw" aria-label="按内容筛选" />
    </div>
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>

    <div class="term">
      <div class="term-bar">
        <span class="title">
          日志<span class="count">{{ shown.length }}</span>
          <span v-if="shown.length !== entries.length" class="of">共 {{ entries.length }} 条</span>
        </span>
        <span class="spacer" />
        <button type="button" class="tbtn" :class="{ on: follow }" :aria-pressed="follow" title="有新日志时自动滚到底部" @click="toggleFollow">
          <ArrowDownToLine :size="13" />自动滚动
        </button>
        <a class="tbtn" :href="`/api/v1/logs/download${source ? '?source=' + source : ''}`" download title="下载当前的日志文件，里面有全部级别"><Download :size="13" />下载文件</a>
      </div>
      <div ref="box" class="term-body" role="log" aria-live="off" tabindex="0" @scroll="onScroll">
        <div v-for="l in shown" :key="l.seq" class="ln" :class="l.level">
          <span class="ts">{{ clock(l.time) }}</span><span class="lv">{{ LEVEL[l.level] }}</span><span class="cp">{{ l.component }}</span><span class="msg"><span v-if="l.machine && !machine" class="mc">{{ l.machineName || l.machine }}</span>{{ l.msg }}</span>
        </div>
        <div v-if="!shown.length" class="ln empty">{{ entries.length ? '没有符合筛选条件的日志。' : source ? '还没有文件操作。上传、下载、改名、删除、改权限都会记在这里。' : '暂无日志。' }}</div>
      </div>
    </div>

    <div v-if="!source" class="setting">
      <div>
        <div class="title">显示详细日志</div>
        <p class="hint">
          打开后，调试级别的日志也显示在这里，主要是 Tailscale 的内部日志（打洞、路径选择），量很大。只对打开之后产生的日志生效，Agent
          重启后自动关闭。日志文件里始终有全部级别。
        </p>
      </div>
      <NSwitch :value="verbose" @update:value="setVerbose" />
    </div>
    <p v-if="file" class="hint path">
      日志文件：<span class="mono">{{ file }}</span>，
      <template v-if="source">超过 20 MB 自动轮转，保留 10 份旧文件。只记操作和路径，不记文件内容；这里显示的是最近的一段，更早的在文件里。</template>
      <template v-else>超过 5 MB 自动轮转，保留 3 份旧文件。</template>
    </p>
  </div>
</template>

<style scoped>
.logs-pane { display: flex; flex-direction: column; min-height: 100%; }
.source { display: inline-flex; align-self: flex-start; gap: 2px; margin-bottom: 10px; padding: 2px; border-radius: 9px; background: var(--hover); }
.source button { height: 26px; padding: 0 12px; border: 0; border-radius: 7px; background: transparent; color: var(--muted); font: inherit; font-size: 13px; cursor: pointer; }
.source button.on { background: var(--panel); color: var(--text); box-shadow: 0 0 0 1px var(--line); }
.source button:focus-visible { outline: 2px solid var(--accent); outline-offset: -1px; }
.filters { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 10px; }
.sel { width: 130px; flex: none; }
.sel.wide { width: 170px; }
.kw { flex: 1; min-width: 160px; }

/* 和更新页一致的终端风格面板：深浅主题下都是深色底。 */
.term { flex: 1; display: flex; flex-direction: column; min-height: 300px; border-radius: 10px; overflow: hidden; background: #101114; color: #d4d7dd; box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.06); }
.term-bar { flex: none; display: flex; align-items: center; gap: 4px; height: 32px; padding: 0 6px 0 12px; background: rgba(255, 255, 255, 0.05); font-size: 12px; }
.spacer { flex: 1; }
.tbtn {
  display: inline-flex; align-items: center; gap: 5px; height: 24px; padding: 0 8px; border: 0; border-radius: 6px;
  background: transparent; color: #9aa0aa; font: inherit; font-size: 12px; cursor: pointer; text-decoration: none;
}
.tbtn:hover { background: rgba(255, 255, 255, 0.08); color: #e6e8ec; }
.tbtn:focus-visible { outline: 2px solid var(--accent); outline-offset: -1px; }
.tbtn.on { color: #6cb6ff; }
.count { margin-left: 6px; padding: 0 6px; border-radius: 999px; background: rgba(255, 255, 255, 0.1); font-size: 11px; font-variant-numeric: tabular-nums; }
.of { margin-left: 8px; color: #6b7280; }
.term-body { flex: 1; min-height: 0; overflow-y: auto; padding: 8px 12px 10px; font: 12px/1.65 var(--mono); }
.term-body:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.ln { display: flex; gap: 10px; white-space: pre-wrap; word-break: break-all; }
.ln .ts { flex: none; color: #6b7280; }
.ln .lv { flex: none; color: #6cb6ff; }
.ln .cp { flex: none; width: 9ch; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: #9aa0aa; }
.ln .msg { min-width: 0; }
.ln .mc { margin-right: 8px; padding: 0 6px; border-radius: 4px; background: rgba(255, 255, 255, 0.08); color: #c9ccd3; }
.ln.debug .lv, .ln.debug .msg { color: #7d8590; }
.ln.warn .lv, .ln.warn .msg { color: #f2c14e; }
.ln.error .lv, .ln.error .msg { color: #ff7b72; }
.ln.empty { color: #6b7280; }

.setting { display: flex; align-items: center; justify-content: space-between; gap: 20px; margin-top: 14px; }
.setting .title { font-size: 13px; }
.setting .hint { margin: 2px 0 0; }
.setting > :last-child { flex: none; }
.path { margin: 10px 0 0; }
</style>
