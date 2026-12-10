<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { NButton } from 'naive-ui'
import { api, ApiError, type Diag, type DiagPeer, type PingResult, type Probe } from '../api'
import { certIssueText } from '../relayCert'

// 网络诊断。内容随"节点与中继"里选的传输方式不同：Tailscale 时是内嵌节点自己的探测结果，
// 自建 Relay 时是到 Relay 的分段探测。到 Vaultwarden 的探测两种方式都有。
// 页面上的数字全部来自 Agent。约定见 docs/网络诊断与连接状态方案.md 第 3 节。

const emit = defineEmits<{ nodes: [] }>()

const report = ref<Diag | null>(null)
const error = ref('')
let timer: number | undefined

async function load() {
  try {
    report.value = await api.diag()
    error.value = ''
  } catch (e) {
    error.value = (e as ApiError).message
  }
}

// 探测会向 Vaultwarden 和 Relay 发请求，只在打开页面和点按钮时做；轮询只读 Agent 里的缓存。
const probing = reactive({ vault: false, relay: false })
async function probe(which: 'vault' | 'relay') {
  probing[which] = true
  try {
    await (which === 'vault' ? api.diagVault() : api.diagRelay())
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    probing[which] = false
    load()
  }
}

onMounted(async () => {
  await load()
  probe('vault')
  if (report.value?.transport === 'relay' && report.value.relay?.configured) probe('relay')
  timer = window.setInterval(load, 5000)
})
onBeforeUnmount(() => window.clearInterval(timer))

const mode = computed(() => report.value?.transport)
const vault = computed(() => report.value?.vault)
const relay = computed(() => report.value?.relay)
// 证书问题另外写清楚怎么核对指纹。
const relayCert = computed(() => {
  const p = relay.value?.probe
  return p?.certIssue ? certIssueText(p.certIssue, p.certPin ?? '') : null
})
const tsState = computed(() => report.value?.tailnet?.status.state)
const diag = computed(() => report.value?.tailnet?.diag ?? null)
const nodes = computed(() => report.value?.nodes ?? [])

function pathText(path?: string) {
  if (!path) return '还没有流量'
  if (path === 'p2p') return '直连（P2P）'
  if (path === 'peer-relay') return '经 Tailscale 节点中继'
  if (path === 'relay') return '经自建 Relay'
  if (path.startsWith('derp:')) return `经官方中继 DERP(${path.slice(5)})`
  return path
}

const portMap = computed(() => {
  const pm = diag.value?.portMap
  if (pm == null) return '未探测'
  return pm.length ? pm.join('、') : '网关不支持（UPnP、NAT-PMP、PCP 都没有）'
})

// 结论：把几项探测结果翻译成一句"能不能直连"。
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

const wsText = computed(() => {
  switch (relay.value?.websocket) {
    case 'ok':
      return '能过'
    case 'failed':
      return 'HTTP 正常，但本机出口节点的控制连接连不上：检查 Relay 前面的反向代理有没有放行 WebSocket'
    default:
      return '还不知道。探测下面任意一个在线的节点就知道了'
  }
})

// ---- 手动探测 ----

const key = (n: DiagPeer) => n.id || n.addr || n.name
const pings = reactive<Record<string, { busy: boolean; result?: PingResult; error?: string }>>({})
async function ping(n: DiagPeer) {
  const p = (pings[key(n)] ??= { busy: false })
  p.busy = true
  p.error = undefined
  try {
    p.result = await api.diagPing(n)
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
const ms = (v: number) => (v >= 1000 ? `${(v / 1000).toFixed(1)} s` : `${v < 10 ? v.toFixed(1) : Math.round(v)} ms`)

// 各阶段的耗时。没有走到的阶段不显示；明文 HTTP 没有握手这一项。
function stages(p: Probe) {
  const out: { name: string; v: number }[] = []
  if (p.dnsMs > 0) out.push({ name: '域名解析', v: p.dnsMs })
  if (p.connectMs > 0) out.push({ name: '建立连接', v: p.connectMs })
  if (p.tlsMs > 0) out.push({ name: 'TLS 握手', v: p.tlsMs })
  if (p.firstByteMs > 0) out.push({ name: '等待响应', v: p.firstByteMs })
  return out
}
function certText(iso?: string) {
  if (!iso) return ''
  const days = Math.floor((new Date(iso).getTime() - Date.now()) / 86400000)
  return days < 0 ? '证书已过期' : `证书还有 ${days} 天到期`
}
function syncText() {
  const v = vault.value
  if (!v?.unlocked) return '保险库已锁定'
  if (!v.online) return `离线（只读）。${v.offlineReason ?? ''}`
  if (!v.lastSync) return '尚未同步'
  return `${ago(v.lastSync)}，用了 ${ms(v.lastSyncMs ?? 0)}`
}
</script>

<template>
  <div class="diag-pane">
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>

    <template v-if="report">
      <p class="mode">
        当前的传输方式是 <strong>{{ mode === 'relay' ? '自建 Relay' : 'Tailscale' }}</strong>，下面是对应的诊断。
        <a href="#" @click.prevent="emit('nodes')">到"节点与中继"里切换</a>
      </p>

      <!-- 到 Vaultwarden：两种传输方式都有 -->
      <div class="head">
        <h3>到 Vaultwarden</h3>
        <NButton size="tiny" :loading="probing.vault" :disabled="probing.vault" @click="probe('vault')">重新探测</NButton>
      </div>
      <template v-if="vault">
        <p v-if="vault.probe" class="callout" :class="vault.probe.kind">{{ vault.probe.verdict }}</p>
        <p v-else class="hint">{{ probing.vault ? '正在探测…' : '还没有探测过。' }}</p>
        <dl>
          <dt>地址</dt>
          <dd class="mono">{{ vault.url }}</dd>
          <template v-if="vault.probe">
            <dt>各阶段</dt>
            <dd>
              <span v-for="s in stages(vault.probe)" :key="s.name" class="stage" :class="{ slow: s.v >= 1000 }">
                {{ s.name }} <span class="num">{{ ms(s.v) }}</span>
              </span>
              <span v-if="!stages(vault.probe).length" class="muted">没有走到任何阶段</span>
            </dd>
            <dt>连到的地址</dt>
            <dd>
              <span class="mono">{{ vault.probe.addr || '未知' }}</span>
              <span v-if="vault.probe.proxied" class="muted"> · 经本机的 HTTP 代理</span>
              <span v-if="vault.probe.certExpires" class="muted"> · {{ certText(vault.probe.certExpires) }}</span>
            </dd>
            <dt>探测时间</dt>
            <dd>{{ ago(vault.probe.checked) }}</dd>
          </template>
          <template v-if="vault.probe?.relay">
            <dt>备用线路</dt>
            <dd>
              <span class="dot" :class="vault.probe.relay.kind === 'error' ? 'bad' : vault.probe.relay.kind" /> {{ vault.probe.relay.verdict }}
            </dd>
          </template>
          <template v-if="vault.probe?.via === 'relay'">
            <dt>当前线路</dt>
            <dd>经 Relay 中转（直连不通，恢复后会自动换回）</dd>
          </template>
          <dt>上次同步</dt>
          <dd>{{ syncText() }}</dd>
        </dl>
      </template>

      <!-- 自建 Relay -->
      <template v-if="mode === 'relay' && relay">
        <div class="head">
          <h3>本机到 Relay</h3>
          <NButton v-if="relay.configured" size="tiny" :loading="probing.relay" :disabled="probing.relay" @click="probe('relay')">重新探测</NButton>
        </div>
        <p v-if="!relay.configured" class="callout">还没有配置 Relay。在"节点与中继"里填好地址和令牌后，这里才有内容。</p>
        <template v-else>
          <p v-if="relayCert" class="callout error">{{ relayCert.title }}</p>
          <p v-else-if="relay.probe" class="callout" :class="relay.probe.kind">{{ relay.probe.verdict }}</p>
          <p v-else class="hint">{{ probing.relay ? '正在探测…' : '还没有探测过。' }}</p>
          <div v-if="relayCert" class="hint">
            <p v-for="line in relayCert.detail" :key="line">{{ line }}</p>
            <p v-if="relayCert.pin">Relay 证书的指纹：<span class="mono">{{ relayCert.pin }}</span></p>
            <p>核对一致后，在"节点与中继"里重新保存 Relay 设置并确认指纹。</p>
          </div>
          <dl>
            <dt>地址</dt>
            <dd class="mono">{{ relay.url }}</dd>
            <template v-if="relay.probe">
              <dt>各阶段</dt>
              <dd>
                <span v-for="s in stages(relay.probe)" :key="s.name" class="stage" :class="{ slow: s.v >= 1000 }">
                  {{ s.name }} <span class="num">{{ ms(s.v) }}</span>
                </span>
                <span v-if="!stages(relay.probe).length" class="muted">没有走到任何阶段</span>
              </dd>
              <template v-if="relay.probe.version">
                <dt>版本</dt>
                <dd>
                  {{ relay.probe.version }}，协议 {{ relay.probe.proto }}
                  <span v-if="relay.probe.latest && relay.probe.latest !== relay.probe.version" class="muted"> · 最新版本 {{ relay.probe.latest }}</span>
                </dd>
                <dt>在线节点</dt>
                <dd>{{ relay.probe.nodesOnline }} 个</dd>
              </template>
            </template>
            <dt>WebSocket</dt>
            <dd :class="{ bad: relay.websocket === 'failed' }">{{ wsText }}</dd>
            <template v-if="relay.exit">
              <dt>本机出口节点</dt>
              <dd>
                {{ relay.exit.name }}：
                <template v-if="relay.exit.connected">控制连接在线，隧道 {{ relay.exit.tunnels }} 条</template>
                <span v-else class="bad">不在线。{{ relay.exit.error }}</span>
              </dd>
            </template>
            <template v-if="relay.headers">
              <dt>自定义请求头</dt>
              <dd>{{ relay.headers }} 个</dd>
            </template>
          </dl>
        </template>
      </template>

      <!-- Tailscale -->
      <template v-if="mode === 'tailscale'">
        <h3>本机网络</h3>
        <p v-if="tsState === 'off'" class="callout">本机还没有加入 Tailscale 网络。在"节点与中继"里加入后，这里才有内容。</p>
        <p v-else-if="tsState === 'needsLogin' || tsState === 'starting'" class="callout">内嵌的 Tailscale 节点还没有就绪，稍等片刻。</p>
        <p v-else-if="!diag" class="hint">内嵌节点还没有完成第一次探测，通常在入网后几秒内出结果。</p>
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
                <span v-for="(r, i) in diag.regions.slice(0, 4)" :key="r.code" class="stage" :class="{ best: i === 0 }">
                  {{ r.name || r.code }} <span class="num">{{ ms(r.latencyMs) }}</span>
                </span>
              </template>
              <template v-else>未知</template>
            </dd>
            <dt>探测时间</dt>
            <dd>{{ ago(diag.checked) }}</dd>
          </dl>
        </template>
      </template>

      <!-- 到各节点：两种方式的列相同，数据来源不同 -->
      <h3>到各节点的路径</h3>
      <p v-if="!vault?.unlocked && mode === 'relay'" class="hint">保险库已锁定，节点名单在保险库里，解锁后才能列出。</p>
      <p v-else-if="!nodes.length" class="hint">没有其他登记过的出口节点。</p>
      <ul v-else class="nodes">
        <li v-for="n in nodes" :key="key(n)">
          <span class="dot" :class="{ ok: n.online }" />
          <div class="who">
            <div class="name">{{ n.name }}</div>
            <div class="mono sub">{{ n.addr || n.id }}</div>
          </div>
          <div class="path">
            <div v-if="n.note" class="bad">{{ n.note }}</div>
            <div v-else>{{ n.online ? pathText(n.path) : '离线' }}</div>
            <div v-if="n.endpoint" class="mono sub">对端 {{ n.endpoint }}</div>
            <template v-if="pings[key(n)]?.result">
              <div v-if="pings[key(n)].result!.latencyMs != null && mode === 'tailscale'" class="sub">
                刚才的探测：{{ pathText(pings[key(n)].result!.path) }}，<span class="num">{{ ms(pings[key(n)].result!.latencyMs!) }}</span>
              </div>
              <div v-if="pings[key(n)].result!.tunnelMs != null" class="sub">
                {{ mode === 'relay' ? '本机 → Relay → 节点' : 'Agent 之间的隧道' }}往返
                <span class="num">{{ ms(pings[key(n)].result!.tunnelMs!) }}</span>
                <template v-if="pings[key(n)].result!.reused">（用的是已有的隧道）</template>
                <template v-else>（隧道是新建的，用了 {{ ms(pings[key(n)].result!.setupMs ?? 0) }}）</template>
              </div>
              <div v-if="pings[key(n)].result!.tunnelError" class="sub bad">
                网络是通的，但隧道没建成：{{ pings[key(n)].result!.tunnelError }}。问题在那台 Agent 上，不在网络。
              </div>
            </template>
            <div v-if="pings[key(n)]?.error" class="sub bad">{{ pings[key(n)].error }}</div>
          </div>
          <NButton size="small" :loading="pings[key(n)]?.busy" :disabled="!n.online || pings[key(n)]?.busy" @click="ping(n)">探测</NButton>
        </li>
      </ul>
      <p v-if="mode === 'tailscale'" class="hint after">
        没有流量时，路径显示的是对端所在的中继区域。探测会触发一次打洞，连续点几次，如果能直连，结果会从中继变成直连。每次变化都会记在日志的 Tailscale 模块里。
      </p>
      <p v-else class="hint after">
        探测会经 Relay 建一条到节点的隧道（已有隧道时直接用），发一次请求并等回应。量到的是本机经 Relay 到那台 Agent 的往返时间。
      </p>
    </template>
  </div>
</template>

<style scoped>
h3 { margin: 16px 0 8px; font-size: 13px; font-weight: 600; }
.head { display: flex; align-items: center; justify-content: space-between; margin: 16px 0 8px; }
.head h3 { margin: 0; }
.mode { margin: 4px 0 0; font-size: 13px; color: var(--muted); }
.mode strong { color: var(--text); font-weight: 600; }
dl { display: grid; grid-template-columns: 96px 1fr; gap: 8px 12px; margin: 10px 0 0; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; min-width: 0; overflow-wrap: anywhere; }
.num { font-variant-numeric: tabular-nums; }
.muted { color: var(--muted); }
.stage { display: inline-block; margin-right: 12px; color: var(--muted); }
.stage .num, .stage.best { color: var(--text); }
.stage.slow, .stage.slow .num { color: var(--warn); }
.bad { color: var(--danger); }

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
