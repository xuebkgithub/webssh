<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { NModal } from 'naive-ui'
import { ArrowLeftRight, Monitor, SquareTerminal, X } from '@lucide/vue'
import type { RemoteTerminal } from '../api'
import { LOCAL_TARGET, navItems, resolveTarget } from '../sessionsNav'
import type { ForwardRow } from '../forwardsView'
import ForwardsPanel from './ForwardsPanel.vue'
import SessionsPanel, { type LocalView } from './SessionsPanel.vue'

// 会话管理：左侧选"本机"或本账号另一台在线的 Agent，右侧是它的终端会话。
// 这里只管导航，列表本身是 SessionsPanel，各个操作原样交给工作台去做（它们要用到工作台的标签）。
// 右侧的面板按选中项重建，所以任何时候只有选中的那一台在定时刷新。
//
// 选中"本机"时右侧还能切到"端口转发"（ForwardsPanel）。它的数据是工作台已经在定时取的那一份，
// 由 forwards 给进来，这里不另外取。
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
// 端口转发视图现在只有本机有；选中别的 Agent 时一律是终端会话。
const shownView = computed<SessionsViewTab>(() => (isLocal.value ? props.view : 'terminals'))
const title = computed(() =>
  shownView.value === 'forwards' ? '这台 Agent 上的端口转发' : isLocal.value ? '这台 Agent 上的终端会话' : `"${selectedName.value}"上的终端会话`,
)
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
defineExpose({ load: () => panel.value?.load() })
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
        <div v-if="isLocal" class="views" role="tablist" aria-label="选择要看的内容" @keydown="onViewKey">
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
        <div id="sessions-view" class="dlg-content" :role="isLocal ? 'tabpanel' : undefined" :aria-labelledby="isLocal ? `sessions-view-${shownView}` : undefined">
          <ForwardsPanel
            v-if="shownView === 'forwards'"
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
