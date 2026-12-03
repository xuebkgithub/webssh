<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, ApiError, type NodeInfo, type RelaySummary } from '../api'

defineProps<{ online: boolean }>()
const emit = defineEmits<{ close: []; changed: [] }>()

const nodes = ref<NodeInfo[]>([])
const relay = ref<RelaySummary | null>(null)
const url = ref('')
const token = ref('')
const tokenSet = ref(false)
const headerNames = ref<string[]>([])
const headersText = ref('')
const editHeaders = ref(false)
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
    nodes.value = n.nodes
    relay.value = n.relay
    loaded.value = true
  } catch (e) {
    error.value = (e as ApiError).message
  }
}
onMounted(load)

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
  run(async () => {
    await api.saveRelay(url.value.trim(), token.value ? token.value.trim() : null, editHeaders.value ? parseHeaders() : null)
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

function remove(n: NodeInfo) {
  const extra = n.self ? '本机会停止充当出口。' : '那台机器上的 Agent 之后无法再被连接，需要重新登记。'
  if (!window.confirm(`移除出口节点"${n.name}"？${extra}`)) return
  run(async () => {
    await api.deleteNode(n.id)
  })
}
</script>

<template>
  <div class="backdrop" @mousedown.self="emit('close')">
    <div class="dialog wide" @keydown.esc="emit('close')">
      <h2>节点与中继</h2>
      <p class="hint">
        连不到的内网主机，可以经另一台装了 Agent 的机器（出口节点）转发。两台 Agent 都只向 Relay 发起出站连接，
        Relay 只转发密文，看不到目标地址、用户名和终端内容。
      </p>

      <h3>Relay</h3>
      <form @submit.prevent="saveRelay">
        <label class="field">
          <span>地址</span>
          <input v-model="url" placeholder="wss://relay.example.com" spellcheck="false" :disabled="!online" />
        </label>
        <label class="field">
          <span>令牌<template v-if="tokenSet"> · 已设置，留空表示不改</template></span>
          <input v-model="token" type="password" autocomplete="new-password" :disabled="!online" />
        </label>
        <p class="hint">
          令牌在 Relay 首次启动时生成，写在它的 <code>relay.toml</code> 里，也会在日志里打印一次。
          <a href="#" @click.prevent="editHeaders = !editHeaders">附加请求头</a>
          <template v-if="headerNames.length">（已设置：{{ headerNames.join('、') }}）</template>
        </p>
        <label v-if="editHeaders" class="field">
          <span>附加请求头 · 每行一条"名称: 值"，例如 Cloudflare Access 的服务令牌。保存后会替换原有的全部请求头</span>
          <textarea v-model="headersText" rows="3" spellcheck="false" placeholder="CF-Access-Client-Id: …" />
        </label>
        <div class="line">
          <span v-if="relay?.connected" class="ok">● 已连通 · Relay 版本 {{ relay.version || '未知' }}</span>
          <span v-else-if="relay?.configured" class="error">● 连不上：{{ relay.error || '未知原因' }}</span>
          <span v-else class="muted">尚未配置</span>
          <span class="spacer" />
          <button class="primary" type="submit" :disabled="busy || !online || !loaded">测试并保存</button>
        </div>
        <p v-if="relay?.updateAvailable" class="warn">
          Relay 有新版本 {{ relay.latest }}。在部署它的机器上执行
          <code>docker compose pull webssh &amp;&amp; docker compose up -d webssh</code> 升级。
        </p>
      </form>

      <h3>出口节点</h3>
      <table v-if="nodes.length">
        <tbody>
          <tr v-for="n in nodes" :key="n.id">
            <td><span class="dot" :class="{ on: n.online }" /></td>
            <td>
              <div>{{ n.name }}<span v-if="n.self" class="tag">本机</span></div>
              <div class="mono muted small" :title="'节点公钥指纹'">{{ n.fingerprint }}</div>
            </td>
            <td class="muted small">{{ n.online ? `在线${n.version ? ' · ' + n.version : ''}` : '离线' }}</td>
            <td><button class="ghost" :disabled="busy || !online" @click="remove(n)">移除</button></td>
          </tr>
        </tbody>
      </table>
      <p v-else class="muted">还没有出口节点。</p>

      <p v-if="relay?.exit?.needsReenroll" class="warn">
        本机的出口节点登记已失效（被移除，或账号隧道密钥已更换），别的 Agent 连不上它。请重新登记。
      </p>
      <p v-else-if="relay?.exit && !relay.exit.connected" class="warn">
        本机是出口节点，但现在没有连上 Relay{{ relay.exit.error ? '：' + relay.exit.error : '' }}。
      </p>
      <form class="line" @submit.prevent="enroll">
        <input
          v-model="nodeName"
          :placeholder="relay?.exit ? `重新登记本机（当前名称：${relay.exit.name}）` : '给本机起个名字，例如 家里的 NAS'"
          maxlength="64"
          :disabled="!online || !relay?.configured"
        />
        <button type="submit" :disabled="busy || !online || !relay?.configured || !nodeName.trim()">
          {{ relay?.exit ? '重新登记本机' : '把本机登记为出口节点' }}
        </button>
      </form>
      <p class="hint">
        登记后，同一个账号的其他 Agent 可以经本机访问本机能连到的任何地址。
        <template v-if="!online">当前离线，不能修改。</template>
        <template v-else-if="!relay?.configured">先保存 Relay 设置。</template>
      </p>

      <p v-if="note" class="ok">{{ note }}</p>
      <p v-if="error" class="error">{{ error }}</p>
      <div class="actions">
        <button type="button" @click="emit('close')">关闭</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.wide { width: min(640px, 94vw); }
h3 { margin: 18px 0 8px; font-size: 13px; color: var(--muted); font-weight: 600; }
.line { display: flex; align-items: center; gap: 8px; margin: 6px 0; }
.line input { flex: 1; }
.spacer { flex: 1; }
.hint { margin: 0 0 10px; }
table { width: 100%; border-collapse: collapse; margin-bottom: 8px; }
td { padding: 6px 6px; border-top: 1px solid var(--line); vertical-align: middle; }
td:first-child { width: 14px; }
td:last-child { width: 1%; white-space: nowrap; }
.dot { display: inline-block; width: 8px; height: 8px; border-radius: 50%; background: var(--muted); }
.dot.on { background: var(--ok); }
.tag { margin-left: 8px; font-size: 11px; padding: 0 6px; border: 1px solid var(--line); border-radius: 999px; color: var(--muted); }
.small { font-size: 12px; }
.muted { color: var(--muted); }
.ok { color: var(--ok); }
code { font-family: var(--mono); font-size: 12px; }
textarea { width: 100%; font-family: var(--mono); font-size: 12px; }
</style>
