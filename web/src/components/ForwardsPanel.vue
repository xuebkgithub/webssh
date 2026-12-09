<script setup lang="ts">
import { NButton } from 'naive-ui'
import { Copy, ExternalLink } from '@lucide/vue'
import type { ForwardRow } from '../forwardsView'
import IconBtn from './IconBtn.vue'

// 端口转发列表：放在会话管理窗口（SessionsDialog）的右侧，和会话列表并列。
// 只管显示。数据由外面给（排好序、算好文字的行，见 forwardsView.ts），各个操作只把转发的 ID 交出去。
defineProps<{
  rows: ForwardRow[]
  // 正在启动或停止的那一条的 ID；有值时所有的启停按钮都不能点。
  busy?: string
  // 列表上方的一行说明（例如对方的保险库锁着）。
  notice?: string
  // 取不到列表的原因（对方不允许、版本不支持、连不上）。有值时不显示列表。
  error?: string
  // 还没有取到第一次结果：不显示"还没有端口转发"。
  loading?: boolean
  // 一条都没有时显示的文字。
  emptyText?: string
}>()
const emit = defineEmits<{
  start: [id: string]
  stop: [id: string]
  copy: [id: string]
  open: [id: string]
}>()

const since = (at?: string) => (at ? new Date(at).toLocaleString([], { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }) : '')
</script>

<template>
  <div class="forwards">
    <p v-if="error" class="callout warn">{{ error }}</p>
    <template v-else>
    <p v-if="notice" class="callout warn">{{ notice }}</p>
    <p v-if="!rows.length && !loading" class="empty">{{ emptyText ?? '还没有端口转发。' }}</p>
    <table v-else-if="rows.length">
      <thead>
        <tr>
          <th>名称</th>
          <th>监听 → 目标</th>
          <th>状态</th>
          <th title="现在的连接数 / 开始监听以来累计的连接数。UDP 按来源地址算">连接</th>
          <th title="上行是本机发往目标的，下行是目标发回来的">流量</th>
          <th />
        </tr>
      </thead>
      <tbody>
        <template v-for="r in rows" :key="r.id">
          <tr :class="{ off: r.state === 'stopped' }">
            <td class="title">{{ r.name }}<span class="tag">{{ r.kindText }}</span><span v-if="r.lan" class="tag" title="已开给局域网">局域网</span></td>
            <td class="num">{{ r.listenText }} → {{ r.targetText }}</td>
            <td :class="{ ok: r.state === 'listening', bad: r.state === 'error' }">{{ r.stateText }}</td>
            <td class="num">{{ r.state === 'listening' ? `${r.conns} / ${r.total}` : '—' }}</td>
            <td class="num">{{ r.state === 'listening' ? r.trafficText : '—' }}</td>
            <td class="ops">
              <IconBtn v-if="r.canOpen" :label="`在浏览器打开 ${r.name}`" small @click="emit('open', r.id)"><ExternalLink :size="13" /></IconBtn>
              <IconBtn v-if="r.canCopy" :label="`复制 ${r.name} 的本机地址`" small @click="emit('copy', r.id)"><Copy :size="13" /></IconBtn>
              <NButton v-if="r.state === 'listening'" size="tiny" quaternary type="error" :disabled="!!busy" :loading="busy === r.id" :aria-label="`停止转发 ${r.name}`" @click="emit('stop', r.id)">停止转发</NButton>
              <NButton v-else size="tiny" type="primary" secondary :disabled="!!busy" :loading="busy === r.id" :aria-label="`启动转发 ${r.name}`" @click="emit('start', r.id)">启动转发</NButton>
            </td>
          </tr>
          <!-- 第二行：出口节点和路径、开始监听的时间，出了问题时是原因。紧跟在它说的那一条下面。 -->
          <tr class="sub">
            <td colspan="6">
              <span>经 {{ r.exitText }}<template v-if="r.viaText"> · {{ r.viaText }}</template></span>
              <span v-if="r.state === 'listening' && r.since"> · {{ since(r.since) }} 开始监听</span>
              <span v-if="r.note" class="note" :class="{ bad: r.state === 'error' }"> · {{ r.note }}</span>
            </td>
          </tr>
        </template>
      </tbody>
    </table>
    </template>
  </div>
</template>

<style scoped>
/* 和会话列表（SessionsPanel）同一套表格样式。 */
.forwards { overflow-x: auto; font-size: 13px; }
.empty { color: var(--muted); margin: 8px 0; }
table { width: 100%; border-collapse: collapse; }
th { text-align: left; font-weight: 500; color: var(--muted); font-size: 12px; padding: 4px 8px 6px 0; white-space: nowrap; }
td { padding: 6px 8px 0 0; border-top: 1px solid var(--line); white-space: nowrap; }
td.title { max-width: 220px; overflow: hidden; text-overflow: ellipsis; font-weight: 500; }
td.num { font-variant-numeric: tabular-nums; }
td.ok { color: var(--ok); }
td.bad { color: var(--danger); }
td.ops { padding-right: 0; text-align: right; }
td.ops > * { vertical-align: middle; }
tr.off td { color: var(--muted); }
tr.off td.title { color: inherit; }
tr.sub td { border-top: 0; padding: 0 0 6px; white-space: normal; color: var(--muted); font-size: 12px; }
tr.sub .note { color: var(--warn); }
tr.sub .note.bad { color: var(--danger); }
.tag { margin-left: 6px; padding: 0 6px; border-radius: 999px; background: var(--hover); color: var(--muted); font-size: 11px; font-weight: 400; }
</style>
