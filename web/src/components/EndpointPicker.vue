<script setup lang="ts">
import { computed, ref } from 'vue'
import { NInput } from 'naive-ui'
import { HardDrive, LoaderCircle, MonitorSmartphone, Search, Server, SquareTerminal, X } from '@lucide/vue'
import type { Asset, RemoteTerminal } from '../api'
import IconBtn from './IconBtn.vue'

// 双栏时右边那一栏还没打开东西：在这里选一个地方——Agent 所在机器的磁盘、另一台 Agent
// 的磁盘（它允许了的），或者一条资产。
//
// mode 为 terminal 时用在终端分屏上：选的是要并排打开的终端。这时还多一组 opened，是别的
// 已经开着的终端标签，选它是把那个终端挪过来（pick 给出 { tab: 会话 ID }），不新建会话。
export interface OpenedTerminal {
  id: string
  title: string
  note: string
}
const props = withDefaults(
  defineProps<{ assets: Asset[]; local: boolean; remotes: RemoteTerminal[]; busy: string; mode?: 'files' | 'terminal'; opened?: OpenedTerminal[] }>(),
  { mode: 'files', opened: () => [] },
)
const emit = defineEmits<{ pick: [target: Asset | RemoteTerminal | 'local' | { tab: string }]; close: [] }>()
const term = computed(() => props.mode === 'terminal')
// 正在连接时 busy 的取值，文件和终端不一样（见 Workbench 里的 connecting）。
const localBusy = computed(() => (term.value ? 'local' : 'local-files'))
const remoteBusy = (node: string) => (term.value ? 'remote:' : 'node-files:') + node

const q = ref('')
const shownRemotes = computed(() => {
  const s = q.value.trim().toLowerCase()
  return props.remotes.filter((r) => !s || r.name.toLowerCase().includes(s))
})
const shownOpened = computed(() => {
  const s = q.value.trim().toLowerCase()
  return props.opened.filter((o) => !s || o.title.toLowerCase().includes(s))
})
const shown = computed(() => {
  const s = q.value.trim().toLowerCase()
  return props.assets.filter((a) => !s || [a.name, a.host, a.username].some((v) => v.toLowerCase().includes(s)))
})
</script>

<template>
  <div class="picker">
    <header>
      <strong>在这一栏打开</strong>
      <span class="spacer" />
      <IconBtn label="关闭这一栏" @click="emit('close')"><X :size="16" /></IconBtn>
    </header>
    <p v-if="term" class="lead">选一个终端并排放在这里。选资产、本机或另一台 Agent 会新开一个会话；选"已打开的终端"是把它挪过来，会话不变。</p>
    <p v-else class="lead">选一个地方。两栏之间可以互相复制（选中后点工具栏上的箭头、右键，或者直接拖过去），数据由 Agent 直接传，不经过浏览器。</p>
    <NInput v-model:value="q" size="small" clearable placeholder="搜索名称、地址、用户名" aria-label="搜索资产">
      <template #prefix><Search :size="14" /></template>
    </NInput>
    <ul>
      <li v-if="shownOpened.length" class="sep">已打开的终端</li>
      <li v-for="o in shownOpened" :key="'tab:' + o.id">
        <button type="button" :disabled="!!busy" @click="emit('pick', { tab: o.id })">
          <span class="ico"><SquareTerminal :size="15" /></span>
          <span class="meta"><span class="name">{{ o.title }}</span><span class="addr">{{ o.note }} · 挪到这里，会话不变</span></span>
        </button>
      </li>
      <li v-if="shownOpened.length" class="sep">新开一个</li>
      <li v-if="local && !q">
        <button type="button" :disabled="!!busy" @click="emit('pick', 'local')">
          <span class="ico"><LoaderCircle v-if="busy === localBusy" :size="15" class="spin" /><SquareTerminal v-else-if="term" :size="15" /><HardDrive v-else :size="15" /></span>
          <span class="meta"><span class="name">{{ term ? '本机终端' : '本机磁盘' }}</span><span class="addr">Agent 所在机器的{{ term ? ' shell' : '文件' }}</span></span>
        </button>
      </li>
      <li v-for="r in shownRemotes" :key="r.node">
        <button type="button" :disabled="!!busy" @click="emit('pick', r)">
          <span class="ico"><LoaderCircle v-if="busy === remoteBusy(r.node)" :size="15" class="spin" /><MonitorSmartphone v-else :size="15" /></span>
          <span class="meta"><span class="name">{{ r.name }}</span><span class="addr">另一台 Agent 所在机器的{{ term ? ' shell' : '文件' }}</span></span>
        </button>
      </li>
      <li v-for="a in shown" :key="a.id">
        <button type="button" :disabled="!!busy" @click="emit('pick', a)">
          <span class="ico"><LoaderCircle v-if="busy === a.id" :size="15" class="spin" /><Server v-else :size="15" /></span>
          <span class="meta">
            <span class="name">{{ a.name }}</span>
            <span class="addr">{{ a.username }}@{{ a.host }}<template v-if="a.port !== 22">:{{ a.port }}</template></span>
          </span>
        </button>
      </li>
      <li v-if="!shown.length && !shownRemotes.length && !shownOpened.length && !(local && !q)" class="none">{{ q ? '没有匹配的资产' : '还没有资产' }}</li>
    </ul>
  </div>
</template>

<style scoped>
.picker { position: absolute; inset: 0; display: flex; flex-direction: column; padding: 10px 14px; background: var(--surface); font-size: 13px; }
header { display: flex; align-items: center; min-height: 30px; }
.spacer { flex: 1; }
.lead { margin: 4px 0 10px; color: var(--muted); line-height: 1.6; }
ul { flex: 1; min-height: 0; overflow: auto; margin: 10px -6px 0; padding: 0; list-style: none; }
li button { display: flex; align-items: center; gap: 10px; width: 100%; padding: 7px 8px; border: 0; border-radius: 6px; background: none; color: inherit; font: inherit; text-align: left; cursor: pointer; }
li button:hover:not(:disabled), li button:focus-visible { background: var(--hover); outline: none; }
li button:disabled { opacity: 0.6; cursor: default; }
.ico { flex: none; display: grid; place-items: center; width: 28px; height: 28px; border-radius: 6px; background: var(--hover); color: var(--muted); }
.meta { display: flex; flex-direction: column; min-width: 0; }
.name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.addr { color: var(--faint); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.none { padding: 16px 8px; color: var(--faint); }
.sep { padding: 8px 8px 4px; color: var(--faint); font-size: 12px; }
</style>
