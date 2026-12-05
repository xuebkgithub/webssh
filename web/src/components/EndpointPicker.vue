<script setup lang="ts">
import { computed, ref } from 'vue'
import { NInput } from 'naive-ui'
import { HardDrive, LoaderCircle, MonitorSmartphone, Search, Server, X } from '@lucide/vue'
import type { Asset, RemoteTerminal } from '../api'
import IconBtn from './IconBtn.vue'

// 双栏时右边那一栏还没打开东西：在这里选一个地方——Agent 所在机器的磁盘、另一台 Agent
// 的磁盘（它允许了的），或者一条资产。
const props = defineProps<{ assets: Asset[]; local: boolean; remotes: RemoteTerminal[]; busy: string }>()
const emit = defineEmits<{ pick: [target: Asset | RemoteTerminal | 'local']; close: [] }>()

const q = ref('')
const shownRemotes = computed(() => {
  const s = q.value.trim().toLowerCase()
  return props.remotes.filter((r) => !s || r.name.toLowerCase().includes(s))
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
    <p class="lead">选一个地方。两栏之间可以互相复制（选中后点工具栏上的箭头、右键，或者直接拖过去），数据由 Agent 直接传，不经过浏览器。</p>
    <NInput v-model:value="q" size="small" clearable placeholder="搜索名称、地址、用户名" aria-label="搜索资产">
      <template #prefix><Search :size="14" /></template>
    </NInput>
    <ul>
      <li v-if="local && !q">
        <button type="button" :disabled="!!busy" @click="emit('pick', 'local')">
          <span class="ico"><LoaderCircle v-if="busy === 'local-files'" :size="15" class="spin" /><HardDrive v-else :size="15" /></span>
          <span class="meta"><span class="name">本机磁盘</span><span class="addr">Agent 所在机器的文件</span></span>
        </button>
      </li>
      <li v-for="r in shownRemotes" :key="r.node">
        <button type="button" :disabled="!!busy" @click="emit('pick', r)">
          <span class="ico"><LoaderCircle v-if="busy === 'node-files:' + r.node" :size="15" class="spin" /><MonitorSmartphone v-else :size="15" /></span>
          <span class="meta"><span class="name">{{ r.name }}</span><span class="addr">另一台 Agent 所在机器的文件</span></span>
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
      <li v-if="!shown.length && !shownRemotes.length && !(local && !q)" class="none">{{ q ? '没有匹配的资产' : '还没有资产' }}</li>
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
</style>
