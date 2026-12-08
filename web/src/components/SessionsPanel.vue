<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton } from 'naive-ui'
import { api, type SessionInfo } from '../api'

// 会话列表：这台 Agent 上这个浏览器能附着的全部终端会话。
// 每 3 秒取一次。本端的角色和路径文字由工作台给（它们来自各个面板自己的数据流）。
export interface LocalView {
  // 本端在这个会话上的角色；还没附着上时没有。
  role?: 'control' | 'view'
  path: string
}
const props = defineProps<{ local: Record<string, LocalView> }>()
const emit = defineEmits<{ goto: [id: string]; take: [id: string]; close: [id: string] }>()

const sessions = ref<SessionInfo[]>([])
const loaded = ref(false)
const failed = ref('')
let timer = 0

async function load() {
  try {
    sessions.value = (await api.sessions()).sessions
    failed.value = ''
  } catch (e) {
    failed.value = (e as Error).message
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
defineExpose({ load })
</script>

<template>
  <div class="sessions">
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
          <td class="title">{{ s.title }}<span v-if="s.exited" class="tag">已结束</span></td>
          <td>{{ local[s.id]?.path ?? s.pathName ?? s.path }}</td>
          <td class="num">{{ since(s.createdAt) }}</td>
          <td class="num">{{ s.attached }}<span v-if="!s.exited && s.controlled === false" class="tag" title="现在没有任何一端能输入">无人控制</span></td>
          <td :class="{ view: local[s.id]?.role === 'view' }">{{ roleText(s.id) }}</td>
          <td class="ops">
            <NButton size="tiny" quaternary :aria-label="`切换到 ${s.title}`" @click="act('goto', s.id)">切换</NButton>
            <NButton v-if="local[s.id]?.role === 'view' && !s.exited" size="tiny" type="primary" secondary :aria-label="`接管 ${s.title} 的控制`" @click="act('take', s.id)">接管控制</NButton>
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
