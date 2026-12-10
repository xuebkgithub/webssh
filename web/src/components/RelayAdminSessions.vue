<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { NButton, NInput, NSelect } from 'naive-ui'
import { RotateCcw, Search } from '@lucide/vue'
import { api, ApiError, type RelayAdminOverview, type RelayAdminSession } from '../api'
import { useConfirm } from '../ui'
import {
  closeSessionConfirm,
  closeSessionResultText,
  errorView,
  listQuery,
  opFailedText,
  pageInfo,
  poll,
  sessionKindOptions,
  sessionRows,
  sessionsErrorText,
  silentRelaysText,
  type Poll,
  type SessionRow,
} from '../relayAdminView'
import RelayAdminPager from './RelayAdminPager.vue'

// 会话：各条中转里的终端、文件和转发的连接，从新到旧。看着的时候每 5 秒刷新一次。
//
// 这些是发起连接的那台 Agent 报给 Relay 的（v0.9.12 起），Relay 不验证。种类、名称、目标都来自
// 别的用户，一律用 {{ }} 当文本显示。旧版 Agent 的中转不上报，它们的会话不在这里：
// 有几条这样的中转从概览里取，写在列表上面。
const emit = defineEmits<{ problem: [err: unknown]; relays: [] }>()
const confirm = useConfirm()

const pageSize = 50
const q = ref('')
const kind = ref('')
const page = ref(1)
const items = ref<RelayAdminSession[]>([])
const total = ref(0)
const overview = ref<RelayAdminOverview | null>(null)
const loaded = ref(false)
const error = ref('')
const stale = ref('')
// note、opError 是上一次操作的结果，不随列表刷新清掉，下一次操作开始时才清。
const note = ref('')
const opError = ref('')
const busy = ref('')
const refreshing = ref(false)

let poller: Poll | undefined
function start() {
  poller?.stop()
  poller = poll(
    async () => {
      const list = await api.relayAdminSessions(listQuery({ q: q.value, kind: kind.value, page: page.value, pageSize }))
      // 概览只为了"有几条中转没有上报"这一句：取不到不算这一页出错。
      const o = await api.relayAdminOverview().catch(() => null)
      return { list, o }
    },
    {
      onData: ({ list, o }) => {
        items.value = list.items
        total.value = list.total
        overview.value = o
        error.value = ''
        stale.value = ''
        loaded.value = true
        const pages = pageInfo(list.total, page.value, pageSize).pages
        if (page.value > pages) {
          page.value = pages
          start()
        }
      },
      onError: (e, final) => {
        const v = errorView(e as ApiError)
        if (final || v.toSetup || v.fatal) return emit('problem', e)
        // 一时取不到：留着上一次的列表，说明原因，下一轮照常再取。
        const text = sessionsErrorText(e as ApiError)
        if (loaded.value && items.value.length) stale.value = text
        else error.value = text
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
watch(kind, () => {
  page.value = 1
  start()
})
onMounted(start)
onBeforeUnmount(() => {
  clearTimeout(typing)
  poller?.stop()
})

const rows = computed(() => sessionRows(items.value))
const info = computed(() => pageInfo(total.value, page.value, pageSize))
const filtered = computed(() => !!(q.value.trim() || kind.value))
const silent = computed(() => silentRelaysText(overview.value))
function turn(step: number) {
  page.value += step
  start()
}
async function refresh() {
  refreshing.value = true
  await poller?.refresh()
  refreshing.value = false
}

async function close(row: SessionRow) {
  if (busy.value || !(await confirm(closeSessionConfirm(row)))) return
  busy.value = row.id
  note.value = ''
  opError.value = ''
  try {
    // Relay 要等对方的 Agent 照做，或者等满 5 秒：这期间按钮都不可点。
    note.value = closeSessionResultText(await api.relayAdminCloseSession(row.id))
  } catch (e) {
    const v = errorView(e as ApiError)
    if (v.toSetup || v.fatal) emit('problem', e)
    else opError.value = opFailedText('session', e as ApiError)
  } finally {
    busy.value = ''
    await poller?.refresh()
  }
}
</script>

<template>
  <div class="ra-page">
    <div class="ra-filters">
      <NInput v-model:value="q" size="small" clearable placeholder="搜索用户、节点、名称或目标" aria-label="搜索用户、节点、名称或目标" :input-props="{ spellcheck: false }">
        <template #prefix><Search :size="13" /></template>
      </NInput>
      <NSelect v-model:value="kind" size="small" :options="sessionKindOptions" aria-label="按种类筛选" class="narrow" />
      <NButton size="small" :loading="refreshing" aria-label="立即刷新" @click="refresh"><template #icon><RotateCcw :size="13" /></template></NButton>
    </div>
    <p v-if="silent" class="callout warn" role="status">
      <span>{{ silent }}</span>
      <button type="button" class="link" @click="emit('relays')">去“中转”页</button>
    </p>
    <p v-if="note" class="callout ok" role="status">{{ note }}</p>
    <p v-if="opError" class="callout error" role="alert">{{ opError }}</p>
    <p v-if="error" class="callout error" role="alert">{{ error }} <button type="button" class="link" @click="refresh">重试</button></p>
    <p v-if="stale" class="callout warn" role="status">没有刷新成功，下面是上一次的列表：{{ stale }}</p>
    <p v-if="!loaded" class="empty">正在读取…</p>
    <p v-else-if="!rows.length && !error" class="empty">{{ filtered ? '没有符合条件的会话。' : '现在没有会话。' }}</p>
    <div v-else-if="rows.length" class="ra-scroll">
      <table>
        <thead>
          <tr><th>种类</th><th>名称</th><th>目标</th><th>用户</th><th>节点</th><th>开始</th><th></th></tr>
        </thead>
        <tbody>
          <tr v-for="r in rows" :key="r.id">
            <td>{{ r.kindText }}</td>
            <td class="title clip" :title="r.nameText">{{ r.nameText }}</td>
            <td class="mono clip" :title="r.targetText">{{ r.targetText }}</td>
            <td class="clip" :title="r.userText">{{ r.userText }}</td>
            <td class="mono clip" :title="r.nodeText">{{ r.nodeText }}</td>
            <td>{{ r.sinceText }}</td>
            <td class="ops">
              <NButton size="tiny" quaternary type="error" :disabled="!!busy" :loading="busy === r.id" :aria-label="`断开 ${r.userText} 的${r.kindText} ${r.nameText}`" @click="close(r)">断开</NButton>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <RelayAdminPager v-if="loaded && total > 0" :info="info" :busy="refreshing" @prev="turn(-1)" @next="turn(1)" />
    <p class="hint foot">
      这里的种类、名称、目标和开始时间是各台 Agent 自报的，Relay 不验证；一条中转最多列出 200 个会话，数量以概览为准。断开是请对方的 Agent 去做的：它
      5 秒内没有照做，Relay 会关闭整条中转。
    </p>
  </div>
</template>
