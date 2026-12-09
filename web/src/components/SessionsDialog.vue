<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { NModal } from 'naive-ui'
import { ArrowLeftRight, Monitor, SquareTerminal, X } from '@lucide/vue'
import { api, type ForwardInfo, type RemoteTerminal } from '../api'
import { LOCAL_TARGET, navItems, resolveTarget } from '../sessionsNav'
import { forwardRows, pollForwards, type ForwardPoll, type ForwardRow } from '../forwardsView'
import ForwardsPanel from './ForwardsPanel.vue'
import SessionsPanel, { type LocalView } from './SessionsPanel.vue'

// 会话管理：左侧选"本机"或本账号另一台在线的 Agent，右侧是它的终端会话。
// 这里只管导航，列表本身是 SessionsPanel，各个操作原样交给工作台去做（它们要用到工作台的标签）。
// 右侧的面板按选中项重建，所以任何时候只有选中的那一台在定时刷新。
//
// 右侧还能切到"端口转发"（ForwardsPanel）。本机的数据是工作台已经在定时取的那一份，由 forwards
// 给进来，这里不另外取；另一台 Agent 的由这里向它取，只在选中它并且看着端口转发时才取。
export type SessionsViewTab = 'terminals' | 'forwards'
const props = defineProps<{
  show: boolean
  target: string
  remotes: RemoteTerminal[]
  local: Record<string, LocalView>
  view: SessionsViewTab
  forwards: ForwardRow[]
  forwardBusy?: string
}>()
const emit = defineEmits<{
  'update:target': [id: string]
  'update:view': [view: SessionsViewTab]
  close: []
  goto: [id: string]
  take: [id: string]
  closeSession: [id: string]
  attach: [node: string, session: string]
  end: [node: string, session: string, title: string]
  startForward: [id: string]
  stopForward: [id: string]
  copyForward: [id: string]
  openForward: [id: string]
  // 另一台 Agent 上的转发：启动、停止由工作台去问、去做，做完调 load() 让这里马上再取一次。
  startRemoteForward: [node: string, nodeName: string, forward: ForwardInfo]
  stopRemoteForward: [node: string, nodeName: string, forward: ForwardInfo]
}>()

const items = computed(() => navItems(props.remotes))
// 选中的 Agent 离线、从名单里消失时回到本机。
const selected = computed(() => resolveTarget(props.target, props.remotes))
watch(
  () => [props.show, selected.value, props.target] as const,
  ([show, id, target]) => show && id !== target && emit('update:target', id),
  { immediate: true },
)
const isLocal = computed(() => selected.value === LOCAL_TARGET)
const selectedName = computed(() => items.value.find((i) => i.id === selected.value)?.label ?? '')
const shownView = computed<SessionsViewTab>(() => props.view)
const title = computed(() => {
  const what = shownView.value === 'forwards' ? '端口转发' : '终端会话'
  return isLocal.value ? `这台 Agent 上的${what}` : `"${selectedName.value}"上的${what}`
})

// ---- 另一台 Agent 的端口转发 ----

const remoteList = ref<ForwardInfo[]>([])
const remoteLocked = ref(false)
const remoteError = ref('')
const remoteLoaded = ref(false)
// 一时取不到最新情况的原因；有值时列表是上一次的。
const remoteStale = ref('')
let poll: ForwardPoll | undefined
const remoteWanted = computed(() => (props.show && !isLocal.value && shownView.value === 'forwards' ? selected.value : ''))
watch(
  remoteWanted,
  (node) => {
    poll?.stop()
    poll = undefined
    remoteList.value = []
    remoteLocked.value = false
    remoteError.value = ''
    remoteStale.value = ''
    remoteLoaded.value = false
    if (!node) return
    poll = pollForwards(() => api.nodeForwards(node), {
      onData: (r) => {
        remoteList.value = r.forwards
        remoteLocked.value = r.locked
        remoteError.value = ''
        remoteStale.value = ''
        remoteLoaded.value = true
      },
      onError: (e, final) => {
        // 对方不允许、版本不支持：不显示列表。一时取不到（超时、它刚离线）：留着上一次的列表，
        // 在上面说明，下一轮照常再取。
        const msg = (e as Error).message
        if (final) remoteError.value = msg
        else remoteStale.value = `取不到最新的情况：${msg}`
        remoteLoaded.value = true
      },
    })
  },
  { immediate: true },
)
onBeforeUnmount(() => poll?.stop())
const remoteRows = computed(() => forwardRows(remoteList.value, { onAgentMachine: false, remote: true }))
const remoteNotice = computed(
  () => remoteStale.value || (remoteLocked.value ? `"${selectedName.value}"的保险库锁着：这里只列出了正在运行的转发，要先在那台机器上解锁才能启动别的。` : ''),
)
function remoteAct(kind: 'start' | 'stop', id: string) {
  const f = remoteList.value.find((x) => x.id === id)
  if (!f) return
  if (kind === 'start') emit('startRemoteForward', selected.value, selectedName.value, f)
  else emit('stopRemoteForward', selected.value, selectedName.value, f)
}
const views: { id: SessionsViewTab; label: string }[] = [
  { id: 'terminals', label: '终端' },
  { id: 'forwards', label: '端口转发' },
]
// 左右方向键在两个视图之间移动。
function onViewKey(ev: KeyboardEvent) {
  if (ev.key !== 'ArrowLeft' && ev.key !== 'ArrowRight') return
  ev.preventDefault()
  emit('update:view', shownView.value === 'terminals' ? 'forwards' : 'terminals')
  const bar = ev.currentTarget as HTMLElement
  requestAnimationFrame(() => bar.querySelector<HTMLElement>('[aria-selected="true"]')?.focus())
}

// 上下方向键在导航项之间移动，和设置里的一样。
function onNavKey(ev: KeyboardEvent) {
  const step = ev.key === 'ArrowDown' ? 1 : ev.key === 'ArrowUp' ? -1 : 0
  if (!step) return
  ev.preventDefault()
  const all = items.value
  const i = all.findIndex((s) => s.id === selected.value)
  emit('update:target', all[(i + step + all.length) % all.length].id)
  const nav = ev.currentTarget as HTMLElement
  requestAnimationFrame(() => nav.querySelector<HTMLElement>('[aria-selected="true"]')?.focus())
}

const panel = ref<InstanceType<typeof SessionsPanel>>()
defineExpose({ load: () => (poll ? poll.refresh() : panel.value?.load()) })
</script>

<template>
  <NModal :show="show" :auto-focus="false" @update:show="(v: boolean) => v || emit('close')">
    <div class="dialog dlg-split sessions-dlg" role="dialog" aria-modal="true" aria-label="会话管理">
      <nav class="dlg-nav" aria-label="选择 Agent">
        <h2>会话管理</h2>
        <div role="tablist" aria-orientation="vertical" class="dlg-tabs" @keydown="onNavKey">
          <button
            v-for="s in items"
            :id="`sessions-tab-${s.id}`"
            :key="s.id"
            type="button"
            role="tab"
            :aria-selected="selected === s.id"
            :tabindex="selected === s.id ? 0 : -1"
            aria-controls="sessions-pane"
            :class="{ on: selected === s.id }"
            @click="emit('update:target', s.id)"
          >
            <component :is="s.id === LOCAL_TARGET ? Monitor : SquareTerminal" :size="15" />
            <span class="label">{{ s.label }}</span>
          </button>
        </div>
      </nav>

      <section id="sessions-pane" class="dlg-pane" role="tabpanel" :aria-labelledby="`sessions-tab-${selected}`">
        <header>
          <h2>{{ title }}</h2>
          <button type="button" class="icon-btn" aria-label="关闭" @click="emit('close')"><X :size="16" /></button>
        </header>
        <div class="views" role="tablist" aria-label="选择要看的内容" @keydown="onViewKey">
          <button
            v-for="v in views"
            :key="v.id"
            type="button"
            role="tab"
            :id="`sessions-view-${v.id}`"
            :aria-selected="shownView === v.id"
            :tabindex="shownView === v.id ? 0 : -1"
            aria-controls="sessions-view"
            :class="{ on: shownView === v.id }"
            @click="emit('update:view', v.id)"
          >
            <component :is="v.id === 'terminals' ? SquareTerminal : ArrowLeftRight" :size="14" />{{ v.label }}
          </button>
        </div>
        <div id="sessions-view" class="dlg-content" role="tabpanel" :aria-labelledby="`sessions-view-${shownView}`">
          <ForwardsPanel
            v-if="shownView === 'forwards' && !isLocal"
            :key="selected"
            :rows="remoteRows"
            :busy="forwardBusy"
            :notice="remoteNotice"
            :error="remoteError"
            :loading="!remoteLoaded || !!remoteStale"
            :empty-text="remoteLocked ? '那台 Agent 上现在没有正在运行的转发。' : undefined"
            @start="(id) => remoteAct('start', id)"
            @stop="(id) => remoteAct('stop', id)"
          />
          <ForwardsPanel
            v-else-if="shownView === 'forwards'"
            :rows="forwards"
            :busy="forwardBusy"
            @start="(id) => emit('startForward', id)"
            @stop="(id) => emit('stopForward', id)"
            @copy="(id) => emit('copyForward', id)"
            @open="(id) => emit('openForward', id)"
          />
          <SessionsPanel
            v-else-if="isLocal"
            ref="panel"
            key="local"
            :local="local"
            @goto="(id) => emit('goto', id)"
            @take="(id) => emit('take', id)"
            @close="(id) => emit('closeSession', id)"
          />
          <SessionsPanel
            v-else
            ref="panel"
            :key="selected"
            :node="selected"
            :node-name="selectedName"
            :local="local"
            @goto="(id) => emit('goto', id)"
            @attach="(sid) => emit('attach', selected, sid)"
            @end="(sid, t) => emit('end', selected, sid, t)"
          />
        </div>
      </section>
    </div>
  </NModal>
</template>

<style scoped>
.sessions-dlg { width: min(880px, calc(100vw - 32px)); height: min(640px, calc(100vh - 48px)); }
.views { flex: none; display: flex; gap: 4px; padding: 0 24px 8px; }
.views button {
  display: inline-flex; align-items: center; gap: 6px; padding: 4px 12px; border: 0; border-radius: 999px;
  background: none; color: var(--muted); font: inherit; font-size: 13px; cursor: pointer;
}
.views button:hover { background: var(--hover); color: var(--text); }
.views button.on { background: var(--accent-soft); color: var(--text); }
.views button.on > svg { color: var(--accent); }
.views button:focus-visible { outline: 2px solid var(--accent); outline-offset: -1px; }
@media (max-width: 720px) {
  .sessions-dlg { height: calc(100vh - 32px); }
  .views { padding: 0 16px 8px; }
}
</style>
