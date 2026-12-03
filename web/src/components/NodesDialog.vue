<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { NButton, NInput, NModal } from 'naive-ui'
import { CircleArrowUp, TriangleExclamationPoint, X } from '@lucide/vue'
import { useConfirm } from '../ui'
import IconBtn from './IconBtn.vue'
import { api, ApiError, type NodeInfo, type RelaySummary } from '../api'

defineProps<{ online: boolean }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const confirm = useConfirm()
const show = ref(true)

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

async function remove(n: NodeInfo) {
  const extra = n.self ? '本机会停止充当出口。' : '那台机器上的 Agent 之后无法再被连接，需要重新登记。'
  if (!(await confirm({ title: `移除出口节点"${n.name}"？`, content: extra, confirmText: '移除', danger: true }))) return
  run(async () => {
    await api.deleteNode(n.id)
  })
}
</script>

<template>
  <NModal v-model:show="show" @after-leave="emit('close')">
    <div class="dialog wide" role="dialog" aria-modal="true">
      <header>
        <h2>节点与中继</h2>
        <button type="button" class="icon-btn" aria-label="关闭" @click="show = false"><X :size="16" /></button>
      </header>
      <div class="body">
        <p class="hint">
          连不到的内网主机，可以经另一台装了 Agent 的机器（出口节点）转发。两台 Agent 都只向 Relay 发起出站连接，
          Relay 只转发密文，看不到目标地址、用户名和终端内容。
        </p>

        <h3>Relay</h3>
        <form @submit.prevent="saveRelay">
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
          <div class="line">
            <span v-if="relay?.connected" class="state"><span class="dot ok" />已连通 · Relay 版本 {{ relay.version || '未知' }}</span>
            <span v-else-if="relay?.configured" class="state error"><span class="dot bad" />连不上：{{ relay.error || '未知原因' }}</span>
            <span v-else class="state muted"><span class="dot" />尚未配置</span>
            <span class="spacer" />
            <NButton type="primary" attr-type="submit" :loading="busy" :disabled="busy || !online || !loaded">测试并保存</NButton>
          </div>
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
            <span class="muted small">{{ n.online ? `在线${n.version ? ' · ' + n.version : ''}` : '离线' }}</span>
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
          本机是出口节点，但现在没有连上 Relay{{ relay.exit.error ? '：' + relay.exit.error : '' }}。
        </p>
        <form class="line" @submit.prevent="enroll">
          <NInput
            v-model:value="nodeName"
            :placeholder="relay?.exit ? `重新登记本机（当前名称：${relay.exit.name}）` : '给本机起个名字，例如 家里的 NAS'"
            :maxlength="64"
            :disabled="!online || !relay?.configured"
          />
          <NButton attr-type="submit" :disabled="busy || !online || !relay?.configured || !nodeName.trim()">
            {{ relay?.exit ? '重新登记本机' : '把本机登记为出口节点' }}
          </NButton>
        </form>
        <p class="hint">
          登记后，同一个账号的其他 Agent 可以经本机访问本机能连到的任何地址。
          <template v-if="!online">当前离线，不能修改。</template>
          <template v-else-if="!relay?.configured">先保存 Relay 设置。</template>
        </p>

        <p v-if="note" class="callout ok">{{ note }}</p>
        <p v-if="error" class="callout error" role="alert">{{ error }}</p>
      </div>
      <footer>
        <NButton @click="show = false">关闭</NButton>
      </footer>
    </div>
  </NModal>
</template>

<style scoped>
.line { display: flex; align-items: center; gap: 8px; margin: 8px 0 12px; }
.state { display: inline-flex; align-items: center; gap: 8px; font-size: 13px; }
.nodes { list-style: none; margin: 0 0 12px; padding: 0 12px; border-radius: 10px; background: var(--hover); }
.nodes li { display: flex; align-items: center; gap: 12px; padding: 10px 0; }
.nodes li + li { border-top: 1px solid var(--line); }
.who { flex: 1; min-width: 0; font-size: 13px; }
.who .mono { font-size: 11px; }
.tag { margin-left: 8px; font-size: 11px; padding: 1px 7px; border-radius: 999px; background: var(--accent-soft); color: var(--accent); }
.small { font-size: 12px; white-space: nowrap; }
.none { padding: 14px; border-radius: 10px; background: var(--hover); font-size: 13px; text-align: center; }
</style>
