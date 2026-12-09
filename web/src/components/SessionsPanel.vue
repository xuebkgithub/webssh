<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton } from 'naive-ui'
import { api, type ApiError, type PeerSession, type SessionInfo } from '../api'

// 会话列表：这台 Agent 上这个浏览器能附着的全部终端会话。
// 每 3 秒取一次。本端的角色和路径文字由工作台给（它们来自各个面板自己的数据流）。
//
// 给了 node 时列的是另一台 Agent 上的会话：数据从那台 Agent 取，操作换成"接入"和"结束会话"。
// 接入之后它是本机的一个会话，会出现在本机的列表里。
export interface LocalView {
  // 本端在这个会话上的角色；还没附着上时没有。
  role?: 'control' | 'view'
  path: string
}
const props = defineProps<{ local: Record<string, LocalView>; node?: string; nodeName?: string }>()
const emit = defineEmits<{
  goto: [id: string]
  take: [id: string]
  close: [id: string]
  // 另一台 Agent 的列表：接入它的一个会话；结束它的一个会话（要先确认，由工作台去问）。
  attach: [session: string]
  end: [session: string, title: string]
}>()

const sessions = ref<SessionInfo[]>([])
// 另一台 Agent 的会话，以及其中已经在本机接入着的（对方的会话 ID 到本机的会话 ID）。
const peers = ref<PeerSession[]>([])
const attachedAs = ref<Record<string, string>>({})
const loaded = ref(false)
const failed = ref('')
let timer = 0

async function load() {
  try {
    if (props.node) {
      const r = await api.nodeSessions(props.node)
      peers.value = r.sessions
      attachedAs.value = r.attachedAs ?? {}
    } else sessions.value = (await api.sessions()).sessions
    failed.value = ''
  } catch (e) {
    failed.value = (e as Error).message
    // 对方不允许、版本不支持：再问也是一样的答复，不用每 3 秒问一次。
    const code = (e as ApiError).code
    if (code === 'PEER_SESSIONS_DISABLED' || code === 'PEER_SESSIONS_UNSUPPORTED') window.clearInterval(timer)
  } finally {
    loaded.value = true
  }
}
onMounted(() => {
  load()
  timer = window.setInterval(load, 3000)
})
onBeforeUnmount(() => window.clearInterval(timer))

// 文件会话没有键盘输入，不在这里列。
const rows = computed(() => sessions.value.filter((s) => s.kind !== 'files'))
const roleText = (id: string) => (props.local[id]?.role === 'control' ? '控制' : props.local[id]?.role === 'view' ? '旁观' : '—')
const since = (at: string) => new Date(at).toLocaleString([], { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })

// 操作之后马上再取一次，不等下一轮。
function act(kind: 'goto' | 'take' | 'close', id: string) {
  if (kind === 'goto') emit('goto', id)
  else if (kind === 'take') emit('take', id)
  else emit('close', id)
  window.setTimeout(load, 400)
}
const peerPath = (s: PeerSession) => (s.path === 'local' ? '那台机器的终端' : s.path === 'direct' ? '直连' : `经 ${s.pathName || s.path}`)
defineExpose({ load })
</script>

<template>
  <div v-if="node" class="sessions">
    <div class="head">"{{ nodeName || node }}"上的终端会话</div>
    <p class="lead">接入之后可以旁观，也可以接管控制。关闭接入的标签只是不再接入，那边的会话继续运行；"结束会话"才会让它结束。</p>
    <p v-if="failed" class="callout warn">{{ failed }}</p>
    <p v-else-if="loaded && !peers.length" class="empty">那台 Agent 上现在没有终端会话。</p>
    <table v-else-if="peers.length">
      <thead>
        <tr>
          <th>标题</th>
          <th>路径</th>
          <th>建立时间</th>
          <th title="那台 Agent 上附着在这个会话上的连接数">附着</th>
          <th />
        </tr>
      </thead>
      <tbody>
        <tr v-for="s in peers" :key="s.id" :class="{ ended: s.exited }">
          <td class="title">{{ s.title }}<span v-if="s.exited" class="tag">已结束</span></td>
          <td>{{ peerPath(s) }}</td>
          <td class="num">{{ since(s.createdAt) }}</td>
          <td class="num">{{ s.attached }}<span v-if="!s.exited && !s.controlled" class="tag" title="现在没有任何一端能输入，接入后就是控制端">无人控制</span></td>
          <td class="ops">
            <NButton v-if="attachedAs[s.id]" size="tiny" quaternary :aria-label="`切换到已接入的 ${s.title}`" @click="emit('goto', attachedAs[s.id])">已接入，切换</NButton>
            <NButton v-else-if="!s.exited" size="tiny" type="primary" secondary :aria-label="`接入 ${s.title}`" @click="emit('attach', s.id)">接入</NButton>
            <NButton size="tiny" quaternary type="error" :aria-label="`结束 ${s.title}`" @click="emit('end', s.id, s.title)">结束会话</NButton>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
  <div v-else class="sessions">
    <div class="head">这台 Agent 上的终端会话</div>
    <p v-if="failed" class="callout warn">取不到会话列表：{{ failed }}</p>
    <p v-else-if="loaded && !rows.length" class="empty">没有终端会话。</p>
    <table v-else-if="rows.length">
      <thead>
        <tr>
          <th>标题</th>
          <th>路径</th>
          <th>建立时间</th>
          <th title="附着在这个会话上的连接数，包括这个浏览器里没显示出来的标签">附着</th>
          <th>本端</th>
          <th />
        </tr>
      </thead>
      <tbody>
        <tr v-for="s in rows" :key="s.id" :class="{ ended: s.exited }">
          <td class="title">{{ s.title }}<span v-if="s.opener" class="tag" title="这个本机终端是另一台 Agent 经隧道打开的。在这里使用它不经过那台 Agent">由 {{ s.openerName || '另一台 Agent' }} 打开</span><span v-if="s.exited" class="tag">已结束</span></td>
          <td>{{ local[s.id]?.path ?? (s.path === 'local' ? '本机' : (s.pathName ?? s.path)) }}</td>
          <td class="num">{{ since(s.createdAt) }}</td>
          <td class="num">{{ s.attached }}<span v-if="!s.exited && s.controlled === false" class="tag" title="现在没有任何一端能输入">无人控制</span></td>
          <td :class="{ view: local[s.id]?.role === 'view' }">{{ roleText(s.id) }}</td>
          <td class="ops">
            <NButton size="tiny" quaternary :aria-label="`切换到 ${s.title}`" @click="act('goto', s.id)">{{ !local[s.id] && s.opener ? '打开' : '切换' }}</NButton>
            <NButton v-if="(local[s.id]?.role === 'view' || (!local[s.id] && s.opener && s.controlled)) && !s.exited" size="tiny" type="primary" secondary :aria-label="`接管 ${s.title} 的控制`" @click="act('take', s.id)">接管控制</NButton>
            <NButton size="tiny" quaternary type="error" :aria-label="`关闭 ${s.title}`" @click="act('close', s.id)">关闭</NButton>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
</template>

<style scoped>
.sessions { min-width: 520px; max-width: 760px; max-height: 60vh; overflow: auto; padding: 12px 14px; font-size: 13px; }
.head { font-weight: 600; margin-bottom: 8px; }
.lead { margin: 0 0 10px; color: var(--muted); line-height: 1.6; }
.empty { color: var(--muted); margin: 8px 0; }
table { width: 100%; border-collapse: collapse; }
th { text-align: left; font-weight: 500; color: var(--muted); font-size: 12px; padding: 4px 8px 6px 0; white-space: nowrap; }
td { padding: 5px 8px 5px 0; border-top: 1px solid var(--line); white-space: nowrap; }
td.title { max-width: 220px; overflow: hidden; text-overflow: ellipsis; font-weight: 500; }
td.num { font-variant-numeric: tabular-nums; }
td.view { color: var(--warn); }
td.ops { padding-right: 0; text-align: right; }
tr.ended td { color: var(--muted); }
.tag { margin-left: 6px; padding: 0 6px; border-radius: 999px; background: var(--hover); color: var(--muted); font-size: 11px; font-weight: 400; }
</style>
