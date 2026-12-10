<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { NButton, NInput, NSelect } from 'naive-ui'
import { ChevronDown, RotateCcw, Search } from '@lucide/vue'
import { api, ApiError, type RelayAdminUser, type RelayAdminUserDetail } from '../api'
import { useConfirm } from '../ui'
import {
  disableConfirm,
  errorView,
  fmtAgo,
  fmtTime,
  kickConfirm,
  listQuery,
  opFailedText,
  opResultText,
  pageInfo,
  relayRows,
  userRows,
  type UserAction,
  type UserRow,
} from '../relayAdminView'
import RelayAdminPager from './RelayAdminPager.vue'

// 用户：列表（搜索、按状态筛选、分页都由 Relay 做）、点开看节点和中转、断开、停用、启用。
// 创建用户、重置令牌、删除用户不在这里：管理端口不提供，要在 Relay 那台机器上用命令行做。
// ownNodes：管理连接经过的节点（设置里的那台和本机）。某个用户的在线节点里有它们，
// 说明管理连接用的就是这个用户的令牌，断开或停用他会把这个窗口自己的连接一起断掉。
const props = defineProps<{ sharedToken: boolean | null; ownNodes: string[] }>()
const emit = defineEmits<{ problem: [err: unknown]; relays: [target: string] }>()
const confirm = useConfirm()

const pageSize = 50
const q = ref('')
const state = ref('')
const page = ref(1)
const items = ref<RelayAdminUser[]>([])
const total = ref(0)
const loaded = ref(false)
const loading = ref(false)
const error = ref('')
// note、opError 是上一次操作的结果。它们不随列表刷新清掉：操作一做完就会刷新列表，
// 要是跟着清，失败的原因就一闪而过。下一次操作开始时才清。
const note = ref('')
const opError = ref('')
const busy = ref('')
// 确认之前要先问 Relay 两件事（见 act），经隧道可能要几秒：这期间也不能再点别的操作。
const pending = ref(false)
const now = ref(Date.now())
const stateOptions = [
  { value: '', label: '全部状态' },
  { value: 'online', label: '在线' },
  { value: 'offline', label: '离线' },
  { value: 'disabled', label: '停用' },
]

// 每次取数一个序号：条件变了之后，先发出去的那一次回来得晚也不用它。
let seq = 0
async function load() {
  const mine = ++seq
  loading.value = true
  try {
    const r = await api.relayAdminUsers(listQuery({ q: q.value, state: state.value, page: page.value, pageSize }))
    if (mine !== seq) return
    items.value = r.items
    total.value = r.total
    now.value = Date.now()
    error.value = ''
    loaded.value = true
    // 翻到后面之后人数少了：回到最后一页。
    const pages = pageInfo(r.total, page.value, pageSize).pages
    if (page.value > pages) {
      page.value = pages
      return void load()
    }
  } catch (e) {
    if (mine !== seq) return
    fail(e)
  } finally {
    if (mine === seq) loading.value = false
  }
}
function fail(e: unknown) {
  const v = errorView(e as ApiError)
  if (v.toSetup || v.fatal) return emit('problem', e)
  error.value = v.text
  loaded.value = true
}

let typing: ReturnType<typeof setTimeout> | undefined
watch(q, () => {
  clearTimeout(typing)
  typing = setTimeout(() => {
    page.value = 1
    void load()
  }, 300)
})
watch(state, () => {
  page.value = 1
  void load()
})
onMounted(load)
onBeforeUnmount(() => {
  clearTimeout(typing)
  seq++
})

const rows = computed(() => userRows(items.value, now.value))
const info = computed(() => pageInfo(total.value, page.value, pageSize))
function turn(step: number) {
  page.value += step
  void load()
}

// ---- 点开一个用户：他的节点和中转 ----
const opened = ref('')
const detail = ref<RelayAdminUserDetail | null>(null)
const detailError = ref('')
async function toggle(row: UserRow) {
  if (opened.value === row.target) return void (opened.value = '')
  opened.value = row.target
  detail.value = null
  detailError.value = ''
  try {
    const d = await api.relayAdminUser(row.target)
    if (opened.value === row.target) detail.value = d
  } catch (e) {
    if (opened.value !== row.target) return
    const v = errorView(e as ApiError)
    if (v.toSetup || v.fatal) return emit('problem', e)
    detailError.value = v.text
  }
}
const detailRelays = computed(() => (detail.value ? relayRows(detail.value.relayList, now.value) : []))

// ---- 操作 ----
const actionText: Record<UserAction, string> = { kick: '断开连接', disable: '停用', enable: '启用' }
let sharedKnown: boolean | null = null
async function act(row: UserRow, action: UserAction) {
  if (busy.value || pending.value) return
  pending.value = true
  note.value = ''
  opError.value = ''
  try {
    if (action !== 'enable') {
      // 确认框里要说明两件事，都先问 Relay：这次操作会不会断开管理连接自己；
      // 停用时共享令牌还接不接受（概览取到过就不用再问）。
      const ownLink = (await api.relayAdminUser(row.target)).nodeList.some((n) => props.ownNodes.includes(n.id))
      if (action === 'kick') {
        if (!(await confirm(kickConfirm(row, ownLink)))) return
      } else {
        sharedKnown = props.sharedToken ?? sharedKnown ?? (await api.relayAdminOverview()).sharedToken
        if (!(await confirm(disableConfirm(row, sharedKnown, ownLink)))) return
      }
    }
  } catch (e) {
    const v = errorView(e as ApiError)
    if (v.toSetup || v.fatal) emit('problem', e)
    else opError.value = `没有做这次操作：确认之前要先读一下这个用户的情况，没有读到。${v.text}`
    return
  } finally {
    pending.value = false
  }
  busy.value = row.target
  try {
    note.value = opResultText(action, row.label, await api.relayAdminUserOp(row.target, action))
  } catch (e) {
    const v = errorView(e as ApiError)
    if (v.toSetup || v.fatal) emit('problem', e)
    else opError.value = opFailedText(action, e as ApiError)
  } finally {
    busy.value = ''
    opened.value = ''
    await load()
  }
}
</script>

<template>
  <div class="ra-page">
    <div class="ra-filters">
      <NInput v-model:value="q" size="small" clearable placeholder="搜索邮箱或备注" aria-label="搜索邮箱或备注" :input-props="{ spellcheck: false }">
        <template #prefix><Search :size="13" /></template>
      </NInput>
      <NSelect v-model:value="state" size="small" :options="stateOptions" aria-label="按状态筛选" class="narrow" />
      <NButton size="small" :loading="loading" aria-label="刷新" @click="load"><template #icon><RotateCcw :size="13" /></template></NButton>
    </div>
    <p v-if="note" class="callout ok" role="status">{{ note }}</p>
    <p v-if="opError" class="callout error" role="alert">{{ opError }}</p>
    <p v-if="error" class="callout error" role="alert">{{ error }} <button type="button" class="link" @click="load">重试</button></p>
    <p v-if="!loaded" class="empty">正在读取…</p>
    <p v-else-if="!rows.length && !error" class="empty">{{ q.trim() || state ? '没有符合条件的用户。' : '这台 Relay 还没有用户。在 Relay 那台机器上用 webssh-relay user add <邮箱> 建一个。' }}</p>
    <div v-else-if="rows.length" class="ra-scroll">
      <table aria-label="用户">
        <thead>
          <tr><th>用户</th><th>状态</th><th>节点</th><th>中转</th><th>上行</th><th>下行</th><th>最近出现</th><th>备注</th><th><span class="sr-only">操作</span></th></tr>
        </thead>
        <tbody>
          <template v-for="r in rows" :key="r.target">
            <tr :class="{ off: r.state !== 'online' }">
              <td class="title">
                <button type="button" class="link who" :aria-expanded="opened === r.target" :title="r.label" @click="toggle(r)">
                  <ChevronDown :size="12" :class="{ shut: opened !== r.target }" /><span>{{ r.label }}</span>
                </button>
                <span v-if="r.shared" class="ra-tag">不是用户</span>
              </td>
              <td :class="{ ok: r.state === 'online', bad: r.state === 'disabled' }">{{ r.stateText }}</td>
              <td class="num">{{ r.nodes }}</td>
              <td class="num">
                <button v-if="r.relays" type="button" class="link" :aria-label="`查看 ${r.label} 的中转`" @click="emit('relays', r.target)">{{ r.relays }}</button>
                <template v-else>0</template>
              </td>
              <td class="num">{{ r.upText }}</td>
              <td class="num">{{ r.downText }}</td>
              <td>{{ r.lastSeenText }}</td>
              <td class="clip" :title="r.note">{{ r.note }}</td>
              <td class="ops">
                <NButton
                  v-for="a in r.actions"
                  :key="a"
                  size="tiny"
                  :quaternary="a !== 'enable'"
                  :secondary="a === 'enable'"
                  :type="a === 'enable' ? 'primary' : a === 'disable' ? 'error' : 'default'"
                  :disabled="!!busy || pending"
                  :loading="busy === r.target"
                  :aria-label="`${actionText[a]} ${r.label}`"
                  @click="act(r, a)"
                >{{ actionText[a] }}</NButton>
              </td>
            </tr>
            <tr v-if="opened === r.target" class="sub">
              <td colspan="9">
                <p v-if="detailError" class="callout error" role="alert">{{ detailError }}</p>
                <p v-else-if="!detail" class="empty">正在读取…</p>
                <template v-else>
                  <p v-if="!detail.nodeList.length" class="empty">现在没有在线的节点。</p>
                  <table v-else class="inner">
                    <thead><tr><th>在线节点</th><th>版本</th><th>来源地址</th><th>上线时间</th></tr></thead>
                    <tbody>
                      <tr v-for="n in detail.nodeList" :key="n.id">
                        <td class="mono">{{ n.id }}</td><td>{{ n.version || '—' }}</td><td class="mono clip" :title="n.ip">{{ n.ip }}</td><td>{{ fmtTime(n.since) }}</td>
                      </tr>
                    </tbody>
                  </table>
                  <p v-if="!detailRelays.length" class="empty">现在没有中转。</p>
                  <table v-else class="inner">
                    <thead><tr><th>中转</th><th>目标节点</th><th>来源地址</th><th>状态</th><th>上行</th><th>下行</th><th>最近有数据</th></tr></thead>
                    <tbody>
                      <tr v-for="x in detailRelays" :key="x.id">
                        <td>{{ x.kindText }}</td><td class="mono">{{ x.nodeText }}</td><td class="mono clip" :title="x.source">{{ x.source }}</td><td>{{ x.stateText }}</td>
                        <td class="num">{{ x.upText }}</td><td class="num">{{ x.downText }}</td><td>{{ x.lastActiveText }}</td>
                      </tr>
                    </tbody>
                  </table>
                  <p v-if="!detail.shared" class="hint">创建于 {{ fmtTime(detail.created) }} · 首次出现 {{ fmtAgo(detail.firstSeen, now) }}</p>
                </template>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>
    <RelayAdminPager v-if="loaded && total > 0" :info="info" :busy="loading" @prev="turn(-1)" @next="turn(1)" />
    <p class="hint foot">创建用户、重置令牌、删除用户要在 Relay 那台机器上用 <code>webssh-relay user</code> 做：管理端口不签发也不返回任何令牌。</p>
  </div>
</template>
