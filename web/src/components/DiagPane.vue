<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { NButton } from 'naive-ui'
import { api, ApiError, type DiagNode, type DiagReport, type PingResult } from '../api'

// 网络诊断：内嵌 Tailscale 节点自己的探测结果，加上此刻到各节点的路径。
// 用来回答“为什么两台 Agent 之间没有直连”。页面上的数字全部来自 Agent。

const report = ref<DiagReport | null>(null)
const error = ref('')
let timer: number | undefined

async function load() {
  try {
    report.value = await api.tailnetDiag()
    error.value = ''
  } catch (e) {
    error.value = (e as ApiError).message
  }
}
onMounted(() => {
  load()
  timer = window.setInterval(load, 5000)
})
onBeforeUnmount(() => window.clearInterval(timer))

const state = computed(() => report.value?.status.state)
const diag = computed(() => report.value?.diag ?? null)
const nodes = computed(() => report.value?.nodes ?? [])

function pathText(path?: string) {
  if (!path) return '还没有流量'
  if (path === 'p2p') return '直连（P2P）'
  if (path === 'peer-relay') return '经 Tailscale 节点中继'
  if (path.startsWith('derp:')) return `经官方中继 DERP(${path.slice(5)})`
  return path
}

const portMap = computed(() => {
  const pm = diag.value?.portMap
  if (pm == null) return '未探测'
  return pm.length ? pm.join('、') : '网关不支持（UPnP、NAT-PMP、PCP 都没有）'
})

// 结论：把几项探测结果翻译成一句“能不能直连”。
const verdict = computed<{ kind: 'ok' | 'warn' | 'error'; text: string } | null>(() => {
  const d = diag.value
  if (!d) return null
  if (!d.udp) return { kind: 'error', text: '这个网络发不出 UDP，两台 Agent 之间只能经中继转发。' }
  if (d.ipv6 || (d.portMap?.length ?? 0) > 0)
    return { kind: 'ok', text: '这个网络有 IPv6 或端口映射，直连的条件比较好。' }
  if (d.nat === 'hard')
    return {
      kind: 'warn',
      text: '这个网络是对称型 NAT：每连一个新地址就换一个外部端口，对端猜不到。只有对端的网络容易打洞时才可能直连；两端都是这种网络时只能走中继。',
    }
  if (d.nat === 'easy') return { kind: 'ok', text: '这个网络的外部端口是固定的，容易打洞。能否直连还要看对端的网络。' }
  return null
})

// ---- 手动探测 ----

const pings = reactive<Record<string, { busy: boolean; result?: PingResult; error?: string }>>({})
async function ping(n: DiagNode) {
  const p = (pings[n.addr] ??= { busy: false })
  p.busy = true
  p.error = undefined
  try {
    p.result = await api.tailnetPing(n.addr)
  } catch (e) {
    p.result = undefined
    p.error = (e as ApiError).message
  } finally {
    p.busy = false
    load()
  }
}

function ago(iso: string) {
  const s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000))
  return s < 60 ? `${s} 秒前` : `${Math.round(s / 60)} 分钟前`
}
const ms = (v: number) => `${v < 10 ? v.toFixed(1) : Math.round(v)} ms`
</script>

<template>
  <div class="diag-pane">
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>

    <p v-if="state === 'off'" class="callout">本机还没有加入 Tailscale 网络。在"节点与中继"里加入后，这里才有内容。</p>
    <p v-else-if="state === 'needsLogin' || state === 'starting'" class="callout">内嵌的 Tailscale 节点还没有就绪，稍等片刻。</p>

    <template v-else-if="report">
      <h3>本机网络</h3>
      <p v-if="!diag" class="hint">内嵌节点还没有完成第一次探测，通常在入网后几秒内出结果。</p>
      <template v-else>
        <p v-if="verdict" class="callout" :class="verdict.kind">{{ verdict.text }}</p>
        <dl>
          <dt>UDP</dt>
          <dd>{{ diag.udp ? '可用' : '不可用' }}</dd>
          <dt>公网地址</dt>
          <dd class="mono">{{ diag.publicV4 || '未知' }}<template v-if="diag.publicV6"> · {{ diag.publicV6 }}</template></dd>
          <dt>NAT 类型</dt>
          <dd>{{ diag.nat === 'hard' ? '对称型（很难打洞）' : diag.nat === 'easy' ? '端口固定（容易打洞）' : '未知' }}</dd>
          <dt>端口映射</dt>
          <dd>{{ portMap }}</dd>
          <dt>IPv6</dt>
          <dd>{{ diag.ipv6 ? '可用' : '不可用' }}</dd>
          <dt>最近的中继</dt>
          <dd>
            <template v-if="diag.regions.length">
              <span v-for="(r, i) in diag.regions.slice(0, 4)" :key="r.code" class="region" :class="{ best: i === 0 }">
                {{ r.name || r.code }} <span class="num">{{ ms(r.latencyMs) }}</span>
              </span>
            </template>
            <template v-else>未知</template>
          </dd>
          <dt>探测时间</dt>
          <dd>{{ ago(diag.checked) }}</dd>
        </dl>
      </template>

      <h3>到各节点的路径</h3>
      <p v-if="!nodes.length" class="hint">没有其他加入了 Tailscale 网络的节点。</p>
      <ul v-else class="nodes">
        <li v-for="n in nodes" :key="n.addr">
          <span class="dot" :class="{ ok: n.online }" />
          <div class="who">
            <div class="name">{{ n.name }}</div>
            <div class="mono sub">{{ n.addr }}</div>
          </div>
          <div class="path">
            <div>{{ n.online ? pathText(n.path) : '离线' }}</div>
            <div v-if="n.endpoint" class="mono sub">对端 {{ n.endpoint }}</div>
            <div v-if="pings[n.addr]?.result" class="sub">
              刚才的探测：{{ pathText(pings[n.addr].result!.path) }}，<span class="num">{{ ms(pings[n.addr].result!.latencyMs) }}</span>
            </div>
            <div v-if="pings[n.addr]?.error" class="sub bad">{{ pings[n.addr].error }}</div>
          </div>
          <NButton size="small" :loading="pings[n.addr]?.busy" :disabled="!n.online || pings[n.addr]?.busy" @click="ping(n)">探测</NButton>
        </li>
      </ul>
      <p class="hint after">
        没有流量时，路径显示的是对端所在的中继区域。探测会触发一次打洞，连续点几次，如果能直连，结果会从中继变成直连。每次变化都会记在日志的 Tailscale 模块里。
      </p>
    </template>
  </div>
</template>

<style scoped>
h3 { margin: 16px 0 8px; font-size: 13px; font-weight: 600; }
h3:first-child { margin-top: 4px; }
dl { display: grid; grid-template-columns: 96px 1fr; gap: 8px 12px; margin: 10px 0 0; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; min-width: 0; }
.num { font-variant-numeric: tabular-nums; }
.region { display: inline-block; margin-right: 12px; color: var(--muted); }
.region.best { color: var(--text); }

.nodes { margin: 0; padding: 0; list-style: none; }
.nodes li { display: flex; align-items: center; gap: 12px; padding: 10px 0; border-top: 1px solid var(--line); }
.nodes li:first-child { border-top: 0; }
.who { width: 150px; flex: none; min-width: 0; }
.name { font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.path { flex: 1; min-width: 0; font-size: 13px; }
.sub { margin-top: 2px; font-size: 12px; color: var(--muted); }
.sub.bad { color: var(--danger); }
.after { margin-top: 10px; }
</style>
