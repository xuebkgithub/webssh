<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { NButton, NInput, NSelect } from 'naive-ui'
import { RotateCcw, Search, X } from '@lucide/vue'
import { api, ApiError, type RelayAdminRelay } from '../api'
import { useConfirm } from '../ui'
import { closeRelayConfirm, errorView, listQuery, opFailedText, opResultText, pageInfo, poll, relayRows, SHARED_TARGET, type Poll, type RelayRow } from '../relayAdminView'
import RelayAdminPager from './RelayAdminPager.vue'

// 中转：此刻的配对连接和保险库盲管道，从新到旧。看着的时候每 5 秒刷新一次。
// user 是从用户页带过来的筛选（邮箱，或 shared）。
const props = defineProps<{ user: string }>()
const emit = defineEmits<{ problem: [err: unknown]; 'update:user': [target: string] }>()
const confirm = useConfirm()

const pageSize = 50
const q = ref('')
const kind = ref('')
const state = ref('')
const page = ref(1)
const items = ref<RelayAdminRelay[]>([])
const total = ref(0)
const loaded = ref(false)
const error = ref('')
const stale = ref('')
// note、opError 是上一次操作的结果，不随列表刷新清掉，下一次操作开始时才清。
const note = ref('')
const opError = ref('')
const busy = ref('')
const refreshing = ref(false)
const now = ref(Date.now())
const kindOptions = [
  { value: '', label: '全部种类' },
  { value: 'tunnel', label: '隧道' },
  { value: 'vault', label: '保险库' },
]
const stateOptions = [
  { value: '', label: '全部状态' },
  { value: 'active', label: '已连接' },
  { value: 'pairing', label: '配对中' },
]

let poller: Poll | undefined
function start() {
  poller?.stop()
  poller = poll(
    () => api.relayAdminRelays(listQuery({ q: q.value, user: props.user, kind: kind.value, state: state.value, page: page.value, pageSize })),
    {
      onData: (r) => {
        items.value = r.items
        total.value = r.total
        now.value = Date.now()
        error.value = ''
        stale.value = ''
        loaded.value = true
        const pages = pageInfo(r.total, page.value, pageSize).pages
        if (page.value > pages) {
          page.value = pages
          start()
        }
      },
      onError: (e, final) => {
        const v = errorView(e as ApiError)
        if (final || v.toSetup || v.fatal) return emit('problem', e)
        // 一时取不到：留着上一次的列表，说明原因，下一轮照常再取。
        if (loaded.value && items.value.length) stale.value = v.text
        else error.value = v.text
        loaded.value = true
      },
    },
  )
}
let typing: ReturnType<typeof setTimeout> | undefined
watch(q, () => {
  clearTimeout(typing)
  typing = setTimeout(() => {
    page.value = 1
    start()
  }, 300)
})
watch([kind, state, () => props.user], () => {
  page.value = 1
  start()
})
onMounted(start)
onBeforeUnmount(() => {
  clearTimeout(typing)
  poller?.stop()
})

const rows = computed(() => relayRows(items.value, now.value))
const info = computed(() => pageInfo(total.value, page.value, pageSize))
const filtered = computed(() => !!(q.value.trim() || kind.value || state.value || props.user))
function turn(step: number) {
  page.value += step
  start()
}
async function refresh() {
  refreshing.value = true
  await poller?.refresh()
  refreshing.value = false
}

async function close(row: RelayRow) {
  if (busy.value || !(await confirm(closeRelayConfirm(row)))) return
  busy.value = row.id
  note.value = ''
  opError.value = ''
  try {
    note.value = opResultText('close', '', await api.relayAdminCloseRelay(row.id))
  } catch (e) {
    const v = errorView(e as ApiError)
    if (v.toSetup || v.fatal) emit('problem', e)
    else opError.value = opFailedText('close', e as ApiError)
  } finally {
    busy.value = ''
    await poller?.refresh()
  }
}
</script>

<template>
  <div class="ra-page">
    <div class="ra-filters">
      <NInput v-model:value="q" size="small" clearable placeholder="搜索用户、节点或来源地址" aria-label="搜索用户、节点或来源地址" :input-props="{ spellcheck: false }">
        <template #prefix><Search :size="13" /></template>
      </NInput>
      <NSelect v-model:value="kind" size="small" :options="kindOptions" aria-label="按种类筛选" class="narrow" />
      <NSelect v-model:value="state" size="small" :options="stateOptions" aria-label="按状态筛选" class="narrow" />
      <NButton size="small" :loading="refreshing" aria-label="立即刷新" @click="refresh"><template #icon><RotateCcw :size="13" /></template></NButton>
    </div>
    <p v-if="user" class="ra-chip">
      只看 <b>{{ user === SHARED_TARGET ? '共享令牌' : user }}</b> 的中转
      <button type="button" class="icon-btn small" aria-label="取消按用户筛选" @click="emit('update:user', '')"><X :size="13" /></button>
    </p>
    <p v-if="note" class="callout ok" role="status">{{ note }}</p>
    <p v-if="opError" class="callout error" role="alert">{{ opError }}</p>
    <p v-if="error" class="callout error" role="alert">{{ error }} <button type="button" class="link" @click="refresh">重试</button></p>
    <p v-if="stale" class="callout warn" role="status">没有刷新成功，下面是上一次的列表：{{ stale }}</p>
    <p v-if="!loaded" class="empty">正在读取…</p>
    <p v-else-if="!rows.length && !error" class="empty">{{ filtered ? '没有符合条件的中转。' : '现在没有中转。' }}</p>
    <div v-else-if="rows.length" class="ra-scroll">
      <table>
        <thead>
          <tr><th>种类</th><th>用户</th><th>目标节点</th><th>来源地址</th><th>状态</th><th>会话</th><th>开始</th><th>最近有数据</th><th>上行</th><th>下行</th><th></th></tr>
        </thead>
        <tbody>
          <tr v-for="r in rows" :key="r.id" :class="{ off: r.state !== 'active' }">
            <td>{{ r.kindText }}</td>
            <td class="title clip" :title="r.userText">{{ r.userText }}</td>
            <td class="mono clip" :title="r.nodeText">{{ r.nodeText }}</td>
            <td class="mono clip" :title="r.source">{{ r.source }}</td>
            <td :class="{ ok: r.state === 'active' }">{{ r.stateText }}</td>
            <td class="num">{{ r.sessionsText }}</td>
            <td>{{ r.sinceText }}</td>
            <td>{{ r.lastActiveText }}</td>
            <td class="num">{{ r.upText }}</td>
            <td class="num">{{ r.downText }}</td>
            <td class="ops">
              <NButton size="tiny" quaternary type="error" :disabled="!!busy" :loading="busy === r.id" :aria-label="`关闭 ${r.userText} 的${r.kindText}中转`" @click="close(r)">关闭</NButton>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <RelayAdminPager v-if="loaded && total > 0" :info="info" :busy="refreshing" @prev="turn(-1)" @next="turn(1)" />
    <p class="hint foot">一条隧道是一对 Agent 之间的连接，上面可以有好几个终端、文件和转发的会话；关闭它，这些会话一起断开，Agent 需要时会重连。会话数是对方的 Agent 自报的，“未上报”表示它的版本较旧，不是没有会话；只想断开其中一个会话的话去“会话”页。</p>
  </div>
</template>
