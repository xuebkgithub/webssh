<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { NModal } from 'naive-ui'
import { Monitor, SquareTerminal, X } from '@lucide/vue'
import type { RemoteTerminal } from '../api'
import { LOCAL_TARGET, navItems, resolveTarget } from '../sessionsNav'
import SessionsPanel, { type LocalView } from './SessionsPanel.vue'

// 会话管理：左侧选"本机"或本账号另一台在线的 Agent，右侧是它的终端会话。
// 这里只管导航，列表本身是 SessionsPanel，各个操作原样交给工作台去做（它们要用到工作台的标签）。
// 右侧的面板按选中项重建，所以任何时候只有选中的那一台在定时刷新。
const props = defineProps<{ show: boolean; target: string; remotes: RemoteTerminal[]; local: Record<string, LocalView> }>()
const emit = defineEmits<{
  'update:target': [id: string]
  close: []
  goto: [id: string]
  take: [id: string]
  closeSession: [id: string]
  attach: [node: string, session: string]
  end: [node: string, session: string, title: string]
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
const title = computed(() => (isLocal.value ? '这台 Agent 上的终端会话' : `"${selectedName.value}"上的终端会话`))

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
        <div class="dlg-content">
          <SessionsPanel
            v-if="isLocal"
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
@media (max-width: 720px) {
  .sessions-dlg { height: calc(100vh - 32px); }
}
</style>
