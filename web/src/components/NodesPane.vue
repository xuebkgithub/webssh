<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton, NCheckbox, NInput, NRadioButton, NRadioGroup } from 'naive-ui'
import { CircleArrowUp, ExternalLink, TriangleExclamationPoint, X } from '@lucide/vue'
import { useConfirm } from '../ui'
import IconBtn from './IconBtn.vue'
import { api, ApiError, type NodeInfo, type RelaySummary, type TailnetStatus, type Transport } from '../api'
import { certIssueText, pendingFromError, saveRequest, type PendingPin } from '../relayCert'

defineProps<{ online: boolean }>()
const emit = defineEmits<{ changed: []; relayAdmin: [] }>()
const confirm = useConfirm()

const nodes = ref<NodeInfo[]>([])
const relay = ref<RelaySummary | null>(null)
const tailnet = ref<TailnetStatus | null>(null)
const transport = computed<Transport>(() => relay.value?.transport ?? 'tailscale')
// 本机能不能登记为出口节点：用 Tailscale 时要先入网，用 Relay 时要先配置好。
const canEnroll = computed(() =>
  transport.value === 'tailscale' ? tailnet.value?.state === 'running' : !!relay.value?.configured,
)
const url = ref('')
const token = ref('')
const tokenSet = ref(false)
const headerNames = ref<string[]>([])
const headersText = ref('')
const editHeaders = ref(false)
// Relay 证书的指纹：已经固定的那个，以及保存时得到、等管理员核对的那个。
const pinned = ref('')
const pendingPin = ref<PendingPin | null>(null)
const pinChecked = ref(false)
// 待确认的指纹只对得到它时的那个地址有效。
const pinPrompt = computed(() => {
  const p = pendingPin.value
  return p && p.url === url.value.trim() ? { ...certIssueText(p.issue, p.pin), issue: p.issue } : null
})
const relaySave = computed(() => saveRequest(pendingPin.value, pinChecked.value, url.value))
const nodeName = ref('')
const error = ref('')
const note = ref('')
const busy = ref(false)
const loaded = ref(false)

async function load() {
  try {
    const [r, n] = await Promise.all([api.relay(), api.nodes()])
    url.value = r.url
    tokenSet.value = r.tokenSet
    headerNames.value = r.headerNames
    pinned.value = r.pin ?? ''
    nodes.value = n.nodes
    relay.value = n.relay
    tailnet.value = n.relay.tailnet
    loaded.value = true
    watchTailnet()
  } catch (e) {
    error.value = (e as ApiError).message
  }
}
onMounted(load)

// 等用户在浏览器里登录期间，每两秒查一次状态；入网后刷新整页数据。
let tailnetTimer = 0
function watchTailnet() {
  window.clearTimeout(tailnetTimer)
  const s = tailnet.value?.state
  if (s !== 'starting' && s !== 'needsLogin') return
  tailnetTimer = window.setTimeout(async () => {
    try {
      tailnet.value = await api.tailnet()
      if (tailnet.value.state === 'running') {
        note.value = '本机已加入 Tailscale 网络。'
        await load()
        emit('changed')
        return
      }
    } catch {
      /* 下一轮再试 */
    }
    watchTailnet()
  }, 2000)
}
onBeforeUnmount(() => window.clearTimeout(tailnetTimer))

function joinTailnet() {
  run(async () => {
    tailnet.value = await api.joinTailnet()
  })
}

async function leaveTailnet() {
  const extra = relay.value?.exit ? '本机是出口节点，退出后别的 Agent 连不上它。' : ''
  if (
    !(await confirm({
      title: '退出 Tailscale 网络？',
      content: `本机保存的登录状态会被删除，再次加入需要重新登录。${extra}Tailscale 后台里的这台设备可以随后删掉。`,
      confirmText: '退出',
      danger: true,
    }))
  )
    return
  run(async () => {
    tailnet.value = await api.leaveTailnet()
  })
}

async function switchTransport(t: Transport) {
  if (t === transport.value) return
  const what =
    t === 'relay'
      ? '改用自建 Relay 后，Agent 之间不再走 Tailscale，延迟通常更高。'
      : '改用 Tailscale 后，Agent 之间不再经 Relay。每台 Agent 都要加入 Tailscale 网络，出口节点要重新登记一次。'
  if (!(await confirm({ title: '切换传输方式？', content: `${what}这个设置保存在保险库里，同账号的其他 Agent 同步后一起切换；已打开的终端不受影响。`, confirmText: '切换' })))
    return
  run(async () => {
    await api.setTransport(t)
  })
}

async function run(fn: () => Promise<void>) {
  busy.value = true
  error.value = ''
  note.value = ''
  try {
    await fn()
    await load()
    emit('changed')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

// 附加请求头每行一条 "名称: 值"。
function parseHeaders(): Record<string, string> {
  const out: Record<string, string> = {}
  for (const line of headersText.value.split('\n')) {
    const i = line.indexOf(':')
    if (i > 0) out[line.slice(0, i).trim()] = line.slice(i + 1).trim()
  }
  return out
}

function saveRelay() {
  const req = relaySave.value
  // 有待核对的指纹而没有勾选时不提交：按钮本来就不可点，这里再挡一次（例如按回车提交）。
  if (!req.allowed) return
  run(async () => {
    try {
      await api.saveRelay(url.value.trim(), token.value ? token.value.trim() : null, editHeaders.value ? parseHeaders() : null, req.pin)
    } catch (e) {
      // 证书不受信任或指纹不对：记下对方的指纹，等管理员核对、勾选之后再保存。
      if (e instanceof ApiError) {
        const p = pendingFromError(e.code, e.data, url.value)
        if (p) {
          pendingPin.value = p
          pinChecked.value = false
        }
      }
      throw e
    }
    pendingPin.value = null
    pinChecked.value = false
    token.value = ''
    editHeaders.value = false
    note.value = url.value.trim() ? 'Relay 已连通，设置已保存到保险库。' : 'Relay 设置已清除。'
  })
}

function enroll() {
  run(async () => {
    await api.enrollNode(nodeName.value.trim())
    nodeName.value = ''
    note.value = '本机已登记为出口节点。以后开机会自动上线，不需要输入主密码。'
  })
}

function nodeState(n: NodeInfo) {
  if (transport.value === 'tailscale' && !n.tailnetAddr) return '未登记 Tailscale 地址，需在那台机器上重新登记'
  if (!n.online) return '离线'
  if (n.version) return `在线 · ${n.version}`
  if (n.via === 'p2p') return '在线 · P2P'
  if (n.via?.startsWith('derp:')) return `在线 · DERP(${n.via.slice(5)})`
  return '在线'
}

async function remove(n: NodeInfo) {
  const extra = n.self ? '本机会停止充当出口。' : '那台机器上的 Agent 之后无法再被连接，需要重新登记。'
  if (!(await confirm({ title: `移除出口节点"${n.name}"？`, content: extra, confirmText: '移除', danger: true }))) return
  run(async () => {
    await api.deleteNode(n.id)
  })
}
</script>

<template>
  <div>
    <p class="hint">
      连不到的内网主机，可以经另一台装了 Agent 的机器（出口节点）转发。两台 Agent 之间的内容是端到端加密的，
      途经的 Tailscale 或 Relay 看不到用户名、凭据和终端内容。走自建 Relay 时，本机会把每条连接的目标地址和资产名称报给 Relay，
      它的管理员看得到；走 Tailscale 时不经过 Relay，不上报。
    </p>

    <div class="line">
      <span class="label-inline">Agent 之间的传输</span>
      <NRadioGroup :value="transport" size="small" :disabled="busy || !online || !loaded" @update:value="switchTransport">
        <NRadioButton value="tailscale">Tailscale</NRadioButton>
        <NRadioButton value="relay">自建 Relay</NRadioButton>
      </NRadioGroup>
    </div>

    <template v-if="transport === 'tailscale'">
      <h3>Tailscale</h3>
      <template v-if="tailnet?.state === 'running'">
        <div class="line">
          <span class="state"><span class="dot ok" />已加入 · {{ tailnet.name }} · <span class="mono">{{ tailnet.addr }}</span></span>
          <span class="spacer" />
          <NButton :disabled="busy" @click="leaveTailnet">退出网络</NButton>
        </div>
      </template>
      <template v-else-if="tailnet?.state === 'needsLogin'">
        <p v-if="tailnet.loginUrl" class="callout">
          <ExternalLink :size="15" />
          <span>
            在浏览器里打开下面的链接，登录你的 Tailscale 账号，把本机加入网络。登录完成后这里会自动更新。<br />
            <a class="login-url mono" :href="tailnet.loginUrl" target="_blank" rel="noopener noreferrer">{{ tailnet.loginUrl }}</a>
          </span>
        </p>
        <div class="line">
          <span class="state muted"><span class="dot warn" />{{ tailnet.loginUrl ? '等待登录…' : '正在获取登录链接…' }}</span>
          <span class="spacer" />
          <NButton :disabled="busy" @click="leaveTailnet">取消</NButton>
        </div>
      </template>
      <template v-else-if="tailnet?.state === 'starting'">
        <div class="line">
          <span class="state muted"><span class="dot warn" />正在连接 Tailscale…</span>
          <span class="spacer" />
          <NButton :disabled="busy" @click="leaveTailnet">取消</NButton>
        </div>
      </template>
      <template v-else>
        <div class="line">
          <span class="state muted"><span class="dot" />本机还没有加入</span>
          <span class="spacer" />
          <NButton type="primary" :loading="busy" :disabled="busy || !loaded" @click="joinTailnet">加入 Tailscale 网络</NButton>
        </div>
        <p class="hint">
          加入时需要在浏览器里登录一次 Tailscale。要用这条路的每台 Agent 都要加入，包括只发起连接的机器。
          加入前请先在 Tailscale 后台的访问策略里声明标签 <code>tag:webssh</code>。
        </p>
      </template>
      <p v-if="tailnet?.error" class="callout warn">
        <TriangleExclamationPoint :size="15" />
        <span>{{ tailnet.error }}</span>
      </p>
    </template>

    <h3 v-if="transport === 'relay'">Relay</h3>
    <form v-if="transport === 'relay'" @submit.prevent="saveRelay">
      <label class="field">
        <span class="label">地址</span>
        <NInput v-model:value="url" class="mono-input" placeholder="wss://relay.example.com" :disabled="!online" :input-props="{ spellcheck: false }" />
      </label>
      <div class="field">
        <span class="label">令牌<template v-if="tokenSet"> · 已设置，留空表示不改</template></span>
        <NInput
          v-model:value="token"
          type="password"
          placeholder=""
          show-password-on="click"
          :disabled="!online"
          :input-props="{ autocomplete: 'new-password' }"
        />
      </div>
      <p class="hint">
        令牌在 Relay 首次启动时生成，写在它的 <code>relay.toml</code> 里，也会在日志里打印一次。
        <button type="button" class="link" @click="editHeaders = !editHeaders">附加请求头</button>
        <template v-if="headerNames.length">（已设置：{{ headerNames.join('、') }}）</template>
      </p>
      <div v-if="editHeaders" class="field">
        <span class="label">附加请求头 · 每行一条"名称: 值"，例如 Cloudflare Access 的服务令牌。保存后会替换原有的全部请求头</span>
        <NInput
          v-model:value="headersText"
          type="textarea"
          class="mono-input"
          :rows="3"
          placeholder="CF-Access-Client-Id: …"
          :input-props="{ spellcheck: false }"
        />
      </div>
      <p v-if="pinned && !pinPrompt" class="hint">
        Relay 证书的指纹（已固定，只认这张证书的公钥）：<span class="mono">{{ pinned }}</span>
      </p>
      <div v-if="pinPrompt" class="callout error pin-prompt">
        <TriangleExclamationPoint :size="15" />
        <div>
          <strong>{{ pinPrompt.title }}</strong>
          <p v-for="line in pinPrompt.detail" :key="line">{{ line }}</p>
          <template v-if="pinPrompt.pin">
            <p>Relay 此刻证书的指纹：</p>
            <p class="mono pin">{{ pinPrompt.pin }}</p>
            <NCheckbox v-model:checked="pinChecked">已核对一致，固定这个指纹</NCheckbox>
          </template>
        </div>
      </div>
      <div class="line">
        <span v-if="relay?.connected" class="state"><span class="dot ok" />已连通 · Relay 版本 {{ relay.version || '未知' }}</span>
        <span v-else-if="relay?.configured" class="state error"><span class="dot bad" />连不上：{{ relay.error || '未知原因' }}</span>
        <span v-else class="state muted"><span class="dot" />尚未配置</span>
        <span class="spacer" />
        <NButton type="primary" attr-type="submit" :loading="busy" :disabled="busy || !online || !loaded || !relaySave.allowed">测试并保存</NButton>
      </div>
      <p v-if="relay?.configured" class="hint">
        你是这台 Relay 的管理员的话：
        <button type="button" class="link" @click="emit('relayAdmin')">Relay 管理</button>
        里可以看用户、流量、中转和会话，关闭中转，断开会话，断开或停用用户。
      </p>
      <p v-if="relay?.updateAvailable" class="callout">
        <CircleArrowUp :size="15" />
        <span>
          Relay 有新版本 {{ relay.latest }}。在部署它的机器上执行
          <code>docker compose pull webssh &amp;&amp; docker compose up -d webssh</code> 升级。
        </span>
      </p>
    </form>

    <h3>出口节点</h3>
    <ul v-if="nodes.length" class="nodes">
      <li v-for="n in nodes" :key="n.id">
        <span class="dot" :class="{ ok: n.online }" />
        <div class="who">
          <div>{{ n.name }}<span v-if="n.self" class="tag">本机</span></div>
          <div class="mono muted" title="节点公钥指纹">{{ n.fingerprint }}</div>
        </div>
        <span class="muted small">{{ nodeState(n) }}</span>
        <IconBtn label="移除" small danger :disabled="busy || !online" @click="remove(n)"><X :size="14" /></IconBtn>
      </li>
    </ul>
    <p v-else class="none muted">还没有出口节点。</p>

    <p v-if="relay?.exit?.needsReenroll" class="callout warn">
      <TriangleExclamationPoint :size="15" />
      本机的出口节点登记已失效（被移除，或账号隧道密钥已更换），别的 Agent 连不上它。请重新登记。
    </p>
    <p v-else-if="relay?.exit && !relay.exit.connected" class="callout warn">
      <TriangleExclamationPoint :size="15" />
      本机是出口节点，但现在没有上线{{ relay.exit.error ? '：' + relay.exit.error : '' }}。
    </p>
    <form class="line" @submit.prevent="enroll">
      <NInput
        v-model:value="nodeName"
        :placeholder="relay?.exit ? `重新登记本机（当前名称：${relay.exit.name}）` : '给本机起个名字，例如 家里的 NAS'"
        :maxlength="64"
        :disabled="!online || !canEnroll"
      />
      <NButton attr-type="submit" :disabled="busy || !online || !canEnroll || !nodeName.trim()">
        {{ relay?.exit ? '重新登记本机' : '把本机登记为出口节点' }}
      </NButton>
    </form>
    <p class="hint">
      登记后，同一个账号的其他 Agent 可以经本机访问本机能连到的任何地址。
      <template v-if="!online">本机连不上 Vaultwarden，不能修改。</template>
      <template v-else-if="!canEnroll">{{ transport === 'tailscale' ? '先让本机加入 Tailscale 网络。' : '先保存 Relay 设置。' }}</template>
    </p>

    <p v-if="note" class="callout ok">{{ note }}</p>
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>
  </div>
</template>

<style scoped>
.pin-prompt p { margin: 4px 0; }
.pin-prompt .pin { font-size: 13px; color: var(--text); }
.line { display: flex; align-items: center; gap: 8px; margin: 8px 0 12px; }
.state { display: inline-flex; align-items: center; gap: 8px; font-size: 13px; }
.nodes { list-style: none; margin: 0 0 12px; padding: 0 12px; border-radius: 10px; background: var(--hover); }
.nodes li { display: flex; align-items: center; gap: 12px; padding: 10px 0; }
.nodes li + li { border-top: 1px solid var(--line); }
.who { flex: 1; min-width: 0; font-size: 13px; }
.who .mono { font-size: 11px; }
.tag { margin-left: 8px; font-size: 11px; padding: 1px 7px; border-radius: 999px; background: var(--accent-soft); color: var(--accent); }
.small { font-size: 12px; white-space: nowrap; }
.label-inline { font-size: 13px; color: var(--muted); }
.login-url { display: inline-block; margin-top: 6px; word-break: break-all; color: var(--accent); }
.none { padding: 14px; border-radius: 10px; background: var(--hover); font-size: 13px; text-align: center; }
</style>
