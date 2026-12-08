<script setup lang="ts">
import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { streamURL, type ConnStats } from '../api'
import { copyOutcome, type CopyOutcome } from '../clipboard'
import { MONO, terminalTheme } from '../theme'

// 一个终端标签页：把 xterm.js 附着到 Agent 里的会话。
// 帧格式见 docs/接口与协议.md 第 4 节。
export type PaneState = 'connecting' | 'open' | 'exited' | 'lost'

// active：这个面板现在看得见，可以按显示区域量尺寸。
// focused：键盘焦点应该在这个面板上。一个标签里并排几个终端时，它们都 active，只有一个 focused。
// 不传 focused 时跟着 active 走。
const props = withDefaults(defineProps<{ sessionId: string; active: boolean; focused?: boolean }>(), { focused: undefined })
const wantsFocus = () => props.focused ?? props.active
const emit = defineEmits<{
  // 焦点进了这个面板（用户点了它，或者程序把焦点交给了它）。
  focus: []
  // abnormal：会话不是远端正常退出，而是连接中断。上层据此决定要不要自动重连。
  state: [state: PaneState, detail: string, abnormal?: boolean]
  status: [truncated: boolean]
  // 连接情况，Agent 每 2 秒发一次。
  net: [stats: ConnStats]
}>()

const host = ref<HTMLDivElement>()
const root = ref<HTMLDivElement>()
const banner = ref('')
// notice 是会话还在、但暂时不通时的提示（经出口节点的连接中断，正在重新接上）。
const notice = ref('')
let term: Terminal
let fit: FitAddon
let ws: WebSocket | null = null
let observer: ResizeObserver | null = null
let disposed = false
let ended = false
let retries = 0
let retryTimer = 0
let rendered = 0 // 本次附着以来已渲染的字节数
let acked = 0
let ackTimer = 0
const encoder = new TextEncoder()

function sendJSON(msg: object) {
  if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify(msg))
}

function sendAck() {
  window.clearTimeout(ackTimer)
  ackTimer = 0
  if (rendered !== acked) {
    acked = rendered
    sendJSON({ t: 'ack', bytes: rendered })
  }
}

// 渲染完成后才确认，Agent 据此做流量控制：浏览器来不及画时，Agent 停止读取主机输出。
function onRendered(n: number) {
  rendered += n
  if (rendered - acked >= 64 * 1024) sendAck()
  else if (!ackTimer) ackTimer = window.setTimeout(sendAck, 100)
}

function sendSize() {
  if (!props.active || !host.value?.offsetParent) return
  try {
    fit.fit()
  } catch {
    return
  }
  sendJSON({ t: 'resize', cols: term.cols, rows: term.rows })
}

function attach() {
  if (disposed) return
  emit('state', 'connecting', '')
  rendered = 0
  acked = 0
  const sock = new WebSocket(streamURL(props.sessionId))
  sock.binaryType = 'arraybuffer'
  ws = sock
  let first = true

  sock.onopen = () => {
    retries = 0
    banner.value = ''
    notice.value = ''
    // 重新附着时 Agent 会重放缓冲，先清屏避免重复。
    term.reset()
  }
  sock.onmessage = (ev) => {
    if (typeof ev.data === 'string') {
      const msg = JSON.parse(ev.data)
      if (msg.t === 'status') {
        emit('status', !!msg.truncated)
        emit('state', 'open', '')
        if (msg.truncated) term.write('\x1b[2m[更早的输出已被覆盖]\x1b[0m\r\n')
        // 附着后发一次尺寸，Agent 会让全屏程序重绘。
        nextTick(sendSize)
      } else if (msg.t === 'stats') {
        emit('net', msg as ConnStats)
      } else if (msg.t === 'notice') {
        notice.value = msg.text ?? ''
      } else if (msg.t === 'exit') {
        ended = true
        notice.value = ''
        const detail = msg.error ? msg.error : `退出码 ${msg.code}`
        banner.value = `会话已结束（${detail}）`
        emit('state', 'exited', detail, !!msg.error)
      } else if (msg.t === 'error') {
        banner.value = msg.message ?? msg.code
      }
      return
    }
    const data = new Uint8Array(ev.data as ArrayBuffer)
    if (data[0] !== 0x00) return
    const chunk = data.subarray(1)
    term.write(chunk, () => onRendered(chunk.length))
    if (first) {
      first = false
      if (wantsFocus()) term.focus()
    }
  }
  sock.onclose = (ev) => {
    if (ws === sock) ws = null
    if (disposed || ended) return
    if (ev.code === 4404) {
      ended = true
      banner.value = '会话已不存在（Agent 重启过，或会话已被回收）'
      emit('state', 'lost', banner.value)
      return
    }
    // 网络抖动、Agent 短暂不可达：会话还在 Agent 里，重新附着即可。
    retries += 1
    if (retries > 8) {
      banner.value = '与 Agent 的连接已断开'
      emit('state', 'lost', banner.value)
      return
    }
    banner.value = '连接中断，正在重新附着…'
    emit('state', 'connecting', '')
    retryTimer = window.setTimeout(attach, Math.min(500 * 2 ** (retries - 1), 8000))
  }
}

function reattach() {
  ended = false
  retries = 0
  attach()
}

// 复制终端里选中的文字。快捷键和标签栏上的复制按钮都走这里。
// 不管结果如何都把焦点还给终端：按钮在终端外面，点它会把焦点带走。选区不动。
function copySelection(): CopyOutcome {
  const outcome = copyOutcome(term.getSelection())
  term.focus()
  return outcome
}

onMounted(() => {
  term = new Terminal({
    fontFamily: MONO,
    fontSize: 13,
    cursorBlink: true,
    scrollback: 10000,
    allowProposedApi: false,
    theme: terminalTheme.value,
  })
  fit = new FitAddon()
  term.loadAddon(fit)
  term.open(host.value!)
  term.onData((data) => {
    if (ws?.readyState !== WebSocket.OPEN || ended) return
    const bytes = encoder.encode(data)
    const frame = new Uint8Array(bytes.length + 1)
    frame[0] = 0x01
    frame.set(bytes, 1)
    ws.send(frame)
  })
  term.attachCustomKeyEventHandler((ev) => {
    if (ev.type !== 'keydown') return true
    const mod = ev.ctrlKey && ev.shiftKey
    if (mod && ev.code === 'KeyC') {
      copySelection()
      ev.preventDefault()
      return false
    }
    // 交给浏览器触发粘贴事件，xterm 会接住。
    if (mod && ev.code === 'KeyV') return false
    return true
  })
  observer = new ResizeObserver(() => sendSize())
  observer.observe(host.value!)
  attach()
})

watch(
  () => props.active,
  (on) => {
    if (on)
      nextTick(() => {
        sendSize()
        if (wantsFocus()) term.focus()
      })
  },
)
watch(
  () => props.focused,
  (on) => {
    // 焦点已经在这个面板里（比如刚点了横幅上的按钮）就不抢，否则键盘够不到那些按钮。
    if (on && props.active && !root.value?.contains(document.activeElement)) nextTick(() => term.focus())
  },
)

// 界面主题切换时，终端配色跟着换。
watch(terminalTheme, (theme) => {
  term.options.theme = theme
})

onBeforeUnmount(() => {
  disposed = true
  window.clearTimeout(retryTimer)
  window.clearTimeout(ackTimer)
  observer?.disconnect()
  ws?.close()
  term.dispose()
})

defineExpose({ reattach, copySelection, focus: () => term.focus() })
</script>

<template>
  <div ref="root" class="pane" @focusin="emit('focus')">
    <div ref="host" class="term" />
    <div v-if="notice && !banner" class="banner notice" role="status">
      <span>{{ notice }}</span>
    </div>
    <div v-if="banner" class="banner">
      <span>{{ banner }}</span>
      <slot name="banner-actions" />
    </div>
  </div>
</template>

<style scoped>
.pane { position: absolute; inset: 0; display: flex; flex-direction: column; background: var(--surface); }
.term { flex: 1; min-height: 0; padding: 8px 0 0 12px; }
.banner {
  display: flex; align-items: center; gap: 8px;
  margin: 0 10px 10px; padding: 8px 8px 8px 14px;
  border-radius: 10px;
  background: color-mix(in srgb, var(--warn) 12%, var(--panel));
  box-shadow: 0 0 0 1px var(--line);
  color: var(--warn); font-size: 13px;
  animation: banner-in 0.2s var(--ease) both;
}
.banner span { flex: 1; }
.banner.notice { color: var(--text); background: color-mix(in srgb, var(--accent) 10%, var(--panel)); }
@keyframes banner-in { from { opacity: 0; transform: translateY(6px); } }
</style>
