<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { NButton, NModal } from 'naive-ui'
import { Activity, ArrowLeftRight, KeyRound, ScrollText, Server, SquareTerminal, X } from '@lucide/vue'
import { api, ApiError, type NodeInfo, type RelayAdminConfig } from '../api'
import { useConfirm } from '../ui'
import { errorView } from '../relayAdminView'
import { needsSetup, ownLinkNodes, setActiveVia, setupReason } from '../relayAdminVia'
import RelayAdminAudit from './RelayAdminAudit.vue'
import RelayAdminOverview from './RelayAdminOverview.vue'
import RelayAdminRelays from './RelayAdminRelays.vue'
import RelayAdminSessions from './RelayAdminSessions.vue'
import RelayAdminSetup from './RelayAdminSetup.vue'
import RelayAdminUsers from './RelayAdminUsers.vue'

// Relay 管理：看这台 Relay 上有谁在用、用了多少流量、有哪些中转和会话，并能关闭中转、断开会话、断开或停用用户。
// 数据都来自 Relay 的管理接口，由 Agent 经 Relay 地址直接取，或者经一台和 Relay 在一起的节点去取
// （见 internal/webapi/relayadmin.go）。
//
// 结构和会话管理窗口一样：左边选页，右边是那一页。右边按选中的页重建，所以只有看着的那一页在刷新。
// 连接还没有设置好（或管理令牌不对）时，右边是设置表单。
//
// 这里显示的邮箱、备注、节点 ID、版本号、来源地址、会话的名称和目标有一部分来自别的用户，一律用 {{ }} 当文本显示。
type Page = 'overview' | 'users' | 'relays' | 'audit' | 'sessions'
const props = defineProps<{ show: boolean }>()
const emit = defineEmits<{ close: []; refresh: [] }>()
const confirm = useConfirm()

const pages: { id: Page; label: string; icon: typeof Activity }[] = [
  { id: 'overview', label: '概览', icon: Activity },
  { id: 'users', label: '用户', icon: Server },
  { id: 'relays', label: '中转', icon: ArrowLeftRight },
  { id: 'audit', label: '操作记录', icon: ScrollText },
  { id: 'sessions', label: '会话', icon: SquareTerminal },
]
const page = ref<Page>('overview')
const config = ref<RelayAdminConfig | null>(null)
const nodes = ref<NodeInfo[]>([])
const loaded = ref(false)
const loadError = ref('')
// setup 为真时右边是设置表单；reason 是为什么回到了这里。
const setup = ref(false)
const reason = ref('')
// 概览取到之后记下共享令牌还接不接受，停用用户的确认框要用。
const sharedToken = ref<boolean | null>(null)
// 从用户页点"中转数"过来时带的筛选。
const relayUser = ref('')

// 第一次取数就失败（节点不在线、管理端口不通）：这一页显示原因和重试。
const pageError = ref('')
const pageKey = ref(0)
// 是因为 Relay 不认保存着的令牌才回到设置表单的：要填一个新的。
const tokenRejected = ref(false)
// Relay 没有在中继端口上开管理接口：设置表单的原因旁边给“改用经出口节点”。
const offerNode = ref(false)
// “节点与中继”里的 Relay 地址：决定“经 Relay 地址”能不能选。
const relayUrl = ref('')
const via = computed(() => config.value?.via ?? 'node')
watch(via, (v) => setActiveVia(v), { immediate: true })

async function load() {
  loaded.value = false
  loadError.value = ''
  try {
    const [c, n, r] = await Promise.all([api.relayAdminConfig(), api.nodes(), api.relay()])
    config.value = c
    nodes.value = n.nodes
    relayUrl.value = r.url
    setup.value = needsSetup(c)
    reason.value = setupReason(c)
    tokenRejected.value = false
    offerNode.value = false
    loaded.value = true
  } catch (e) {
    const v = errorView(e as ApiError)
    if (v.fatal) return fatal()
    loadError.value = v.text
  }
}
watch(
  () => props.show,
  (on) => {
    if (!on) return
    page.value = 'overview'
    relayUser.value = ''
    sharedToken.value = null
    // 上一次打开时留下的出错提示不带到这一次。
    pageError.value = ''
    pageKey.value++
    void load()
  },
  { immediate: true },
)

const nodeName = computed(() => nodes.value.find((n) => n.id === config.value?.node)?.name ?? '')
// 管理连接经过的节点：设置里的那台，和本机。经 Relay 地址时没有：确认框里不需要“这个窗口也会断开”的提示。
const ownNodes = computed(() => ownLinkNodes(config.value, nodes.value.find((n) => n.self)?.id))
const viaText = computed(() => (via.value === 'relay' ? '经 Relay 地址' : nodeName.value ? `经 ${nodeName.value}` : ''))
const viaTitle = computed(() => (via.value === 'relay' ? relayUrl.value : config.value?.addr))
const title = computed(() => (setup.value ? '连接设置' : (pages.find((p) => p.id === page.value)?.label ?? '')))

// 登录失效、保险库锁了：不是这个窗口能处理的，关掉并让工作台重新取状态。
function fatal() {
  emit('refresh')
  emit('close')
}
// 某一页取数或操作时出了要换界面的问题。
function onProblem(e: unknown) {
  const v = errorView(e as ApiError, nodeName.value)
  if (v.fatal) return fatal()
  if (v.toSetup) {
    reason.value = v.text
    tokenRejected.value = (e as ApiError).code === 'RELAY_ADMIN_UNAUTHORIZED'
    offerNode.value = !!v.useNode
    setup.value = true
    return
  }
  pageError.value = v.text
}
function retry() {
  pageError.value = ''
  pageKey.value++
}
watch(page, () => (pageError.value = ''))

function onSaved(c: RelayAdminConfig) {
  config.value = { ...c, relayChanged: false }
  reason.value = ''
  tokenRejected.value = false
  offerNode.value = false
  setup.value = false
  page.value = 'overview'
  retry()
}
async function logout() {
  const ok = await confirm({
    title: '退出登录？',
    content: '会从保险库里删掉 Relay 的管理令牌，本账号的每台 Agent 都不能再管理这台 Relay，直到重新填写。连接方式、节点和地址留着。',
    confirmText: '退出登录',
  })
  if (!ok) return
  try {
    await api.relayAdminLogout()
    if (config.value) config.value = { ...config.value, tokenSet: false }
    reason.value = ''
    setup.value = true
  } catch (e) {
    onProblem(e)
  }
}
function showRelays(target: string) {
  relayUser.value = target
  page.value = 'relays'
}
function go(p: Page) {
  if (p !== 'relays') relayUser.value = ''
  page.value = p
}
// 上下方向键在导航项之间移动，和会话管理、设置里的一样。
function onNavKey(ev: KeyboardEvent) {
  const step = ev.key === 'ArrowDown' || ev.key === 'ArrowRight' ? 1 : ev.key === 'ArrowUp' || ev.key === 'ArrowLeft' ? -1 : 0
  if (!step) return
  ev.preventDefault()
  const i = pages.findIndex((p) => p.id === page.value)
  go(pages[(i + step + pages.length) % pages.length].id)
  const nav = ev.currentTarget as HTMLElement
  requestAnimationFrame(() => nav.querySelector<HTMLElement>('[aria-selected="true"]')?.focus())
}
</script>

<template>
  <NModal :show="show" :auto-focus="false" @update:show="(v: boolean) => v || emit('close')">
    <div class="dialog dlg-split relay-admin-dlg" role="dialog" aria-modal="true" aria-label="Relay 管理">
      <nav class="dlg-nav" aria-label="选择要看的内容">
        <h2>Relay 管理</h2>
        <div role="tablist" aria-orientation="vertical" class="dlg-tabs" @keydown="onNavKey">
          <button
            v-for="p in pages"
            :id="`relay-admin-tab-${p.id}`"
            :key="p.id"
            type="button"
            role="tab"
            :aria-selected="!setup && page === p.id"
            :tabindex="page === p.id ? 0 : -1"
            aria-controls="relay-admin-pane"
            :class="{ on: !setup && page === p.id }"
            :disabled="setup"
            @click="go(p.id)"
          >
            <component :is="p.icon" :size="15" />
            <span class="label">{{ p.label }}</span>
          </button>
        </div>
      </nav>

      <section id="relay-admin-pane" class="dlg-pane" role="tabpanel" :aria-labelledby="`relay-admin-tab-${page}`">
        <header>
          <h2>{{ title }}</h2>
          <span v-if="!setup && viaText" class="hint via" :title="viaTitle">{{ viaText }}</span>
          <template v-if="loaded && !setup">
            <NButton size="tiny" quaternary @click="((reason = ''), (setup = true))"><template #icon><KeyRound :size="13" /></template>连接设置</NButton>
            <NButton size="tiny" quaternary @click="logout">退出登录</NButton>
          </template>
          <NButton v-else-if="loaded && config && !needsSetup(config) && !tokenRejected" size="tiny" quaternary @click="setup = false">返回</NButton>
          <button type="button" class="icon-btn" aria-label="关闭" @click="emit('close')"><X :size="16" /></button>
        </header>
        <div class="dlg-content">
          <p v-if="loadError" class="callout error" role="alert">{{ loadError }} <button type="button" class="link" @click="load">重试</button></p>
          <p v-else-if="!loaded" class="empty">正在读取…</p>
          <RelayAdminSetup
            v-else-if="setup"
            :config="config"
            :nodes="nodes"
            :relay-url="relayUrl"
            :reason="reason"
            :token-rejected="tokenRejected"
            :offer-node="offerNode"
            @saved="onSaved"
            @fatal="fatal"
          />
          <template v-else>
            <div v-if="pageError" class="callout error" role="alert">
              <span>{{ pageError }}</span>
              <button type="button" class="link" @click="retry">重试</button>
            </div>
            <template v-else>
              <RelayAdminOverview v-if="page === 'overview'" :key="`o${pageKey}`" @problem="onProblem" @data="(o) => (sharedToken = o.sharedToken)" />
              <RelayAdminUsers v-else-if="page === 'users'" :key="`u${pageKey}`" :shared-token="sharedToken" :own-nodes="ownNodes" @problem="onProblem" @relays="showRelays" />
              <RelayAdminRelays v-else-if="page === 'relays'" :key="`r${pageKey}`" v-model:user="relayUser" @problem="onProblem" />
              <RelayAdminAudit v-else-if="page === 'audit'" :key="`a${pageKey}`" @problem="onProblem" />
              <RelayAdminSessions v-else :key="`s${pageKey}`" @problem="onProblem" @relays="go('relays')" />
            </template>
          </template>
        </div>
      </section>
    </div>
  </NModal>
</template>

<style scoped>
.relay-admin-dlg { width: min(1040px, calc(100vw - 32px)); height: min(680px, calc(100vh - 48px)); }
.via { max-width: 220px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
@media (max-width: 720px) {
  .relay-admin-dlg { height: calc(100vh - 32px); }
  .via { display: none; }
}
</style>

<!-- 各页共用的样式。不加 scoped：子组件（概览、用户、中转、操作记录、设置）都渲染在这个窗口里，
     用窗口的类名圈住，不影响别处。表格的样子和会话管理窗口里的（ForwardsPanel）一致。 -->
<style>
.relay-admin-dlg .empty { color: var(--muted); margin: 8px 0; font-size: 13px; }
.relay-admin-dlg .spacer { flex: 1; }
.relay-admin-dlg .ra-line { display: flex; align-items: center; gap: 8px; margin: 0 0 10px; }
.relay-admin-dlg .ra-filters { display: flex; align-items: center; gap: 8px; margin: 0 0 10px; }
.relay-admin-dlg .ra-filters > .n-input { flex: 1; min-width: 140px; }
.relay-admin-dlg .ra-filters .narrow { flex: none; width: 116px; }
.relay-admin-dlg .ra-chip { display: inline-flex; align-items: center; gap: 6px; margin: 0 0 10px; padding: 2px 4px 2px 10px; border-radius: 999px; background: var(--accent-soft); font-size: 12px; }
.relay-admin-dlg .ra-tag { margin-left: 6px; font-size: 11px; padding: 1px 7px; border-radius: 999px; background: var(--hover); color: var(--muted); }
.relay-admin-dlg .ra-pager { display: flex; align-items: center; gap: 8px; margin: 10px 0 0; }
.relay-admin-dlg .foot { margin: 14px 0 0; }
.relay-admin-dlg .lead { margin: 0 0 14px; font-size: 13px; }
.relay-admin-dlg .ra-setup { max-width: 520px; }

/* 表格在自己的区域里横向滚动，不撑宽窗口。 */
.relay-admin-dlg .ra-scroll { overflow-x: auto; font-size: 13px; }
.relay-admin-dlg table { width: 100%; border-collapse: collapse; }
.relay-admin-dlg th { text-align: left; font-weight: 500; color: var(--muted); font-size: 12px; padding: 4px 12px 6px 0; white-space: nowrap; }
.relay-admin-dlg td { padding: 6px 12px 6px 0; border-top: 1px solid var(--line); white-space: nowrap; vertical-align: middle; }
.relay-admin-dlg td.title { font-weight: 500; }
.relay-admin-dlg td.num { font-variant-numeric: tabular-nums; }
.relay-admin-dlg td.ok { color: var(--ok); }
.relay-admin-dlg td.bad { color: var(--danger); }
.relay-admin-dlg td.ops { padding-right: 0; text-align: right; }
.relay-admin-dlg td.ops > * { vertical-align: middle; margin-left: 2px; }
.relay-admin-dlg tr.off td { color: var(--muted); }
.relay-admin-dlg tr.off td.title, .relay-admin-dlg tr.off td.ops { color: inherit; }
/* 别人填的内容（邮箱、备注、地址）再长也只占一行，截断显示，全文在 title 里。 */
.relay-admin-dlg td.clip, .relay-admin-dlg .who { max-width: 200px; overflow: hidden; text-overflow: ellipsis; }
.relay-admin-dlg td.mono { font-family: var(--mono); font-size: 12px; word-break: normal; }
.relay-admin-dlg .who { display: inline-flex; align-items: center; gap: 4px; max-width: 240px; vertical-align: middle; white-space: nowrap; color: inherit; font-weight: 500; }
.relay-admin-dlg .who > span { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.relay-admin-dlg .sr-only { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; }
.relay-admin-dlg .who > svg { flex: none; transition: transform 0.15s var(--ease); }
.relay-admin-dlg .who > svg.shut { transform: rotate(-90deg); }
.relay-admin-dlg tr.sub > td { white-space: normal; padding: 4px 0 12px 16px; background: color-mix(in srgb, var(--hover) 50%, transparent); }
.relay-admin-dlg table.inner { margin: 4px 0 8px; }
.relay-admin-dlg table.inner td { border-top: 1px solid var(--line); }

/* 概览的指标卡片：宽的时候一行四个，窄了自己换行。 */
.relay-admin-dlg .ra-cards { display: grid; grid-template-columns: repeat(auto-fill, minmax(190px, 1fr)); gap: 10px; margin: 0; }
.relay-admin-dlg .ra-card { margin: 0; padding: 12px 14px; border-radius: 10px; background: var(--hover); min-width: 0; }
.relay-admin-dlg .ra-card dt { color: var(--muted); font-size: 12px; }
.relay-admin-dlg .ra-card dd { margin: 0; }
.relay-admin-dlg .ra-card .value { margin-top: 4px; font-size: 22px; font-weight: 600; font-variant-numeric: tabular-nums; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.relay-admin-dlg .ra-card .sub { margin-top: 2px; color: var(--muted); font-size: 12px; overflow-wrap: anywhere; }

@media (max-width: 720px) {
  .relay-admin-dlg .ra-cards { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .relay-admin-dlg .ra-filters { flex-wrap: wrap; }
  .relay-admin-dlg .ra-filters > .n-input { flex-basis: 100%; }
  .relay-admin-dlg .ra-filters .narrow { flex: 1; width: auto; }
}
@media (max-width: 380px) {
  .relay-admin-dlg .ra-cards { grid-template-columns: minmax(0, 1fr); }
}
</style>
