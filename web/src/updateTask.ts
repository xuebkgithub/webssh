import { computed, ref } from 'vue'
import { api, ApiError, type UpdateInfo, type UpdateLog } from './api'

// 更新任务的状态和日志。任务在 Agent 后台执行，这里只是把它的状态取回来：
// 设置对话框关掉（最小化）之后轮询照常进行，状态栏和重新打开的对话框看到的是同一份数据。
// 页面刷新后从序号 0 重新取，历史日志由 Agent 保存。

export const updateInfo = ref<UpdateInfo | null>(null)
export const updateLogs = ref<UpdateLog[]>([])
// 任务执行中连不上 Agent：安装的最后一步是重启，这段时间属于正常现象。
export const updateOffline = ref(false)
export const updateTask = computed(() => updateInfo.value?.task ?? null)
export const updateRunning = computed(() => updateTask.value?.state === 'running')

const FAST = 500 // 任务执行中
const SLOW = 3000 // 只是开着更新页面，留意自动更新有没有开始

let taskId = ''
let lastSeq = 0
let timer = 0
let viewers = 0
let pulling = false
let onAuthLost: (() => void) | null = null

// 登录失效时（Agent 重启后必然如此）通知外面回到登录页。
export function setUpdateAuthLost(fn: (() => void) | null) {
  onAuthLost = fn
}

// accept 采用一份新的状态。sentAfter 是取它时带的日志序号。
async function accept(info: UpdateInfo, sentAfter: number) {
  const id = info.task?.id ?? ''
  if (id !== taskId) {
    // 换了一个任务：旧日志作废；这份响应是按旧序号截的，要重新取全。
    taskId = id
    lastSeq = 0
    updateLogs.value = []
    if (id && sentAfter > 0) info = await api.update(0)
  }
  const fresh = (info.task?.logs ?? []).filter((l) => l.seq > lastSeq)
  if (fresh.length) {
    updateLogs.value = updateLogs.value.concat(fresh)
    lastSeq = fresh[fresh.length - 1].seq
  }
  if (info.task) delete info.task.logs
  updateInfo.value = info
}

async function pull() {
  if (pulling) return
  pulling = true
  try {
    const after = lastSeq
    await accept(await api.update(after), after)
    updateOffline.value = false
  } catch (e) {
    const err = e as ApiError
    if (err.code === 'AGENT_UNREACHABLE') updateOffline.value = true
    else if (err.code === 'UNAUTHORIZED') {
      stop()
      onAuthLost?.()
      return
    }
  } finally {
    pulling = false
  }
  schedule()
}

function stop() {
  window.clearTimeout(timer)
  timer = 0
}

function schedule() {
  stop()
  const delay = updateRunning.value ? FAST : viewers > 0 ? SLOW : 0
  if (delay) timer = window.setTimeout(pull, delay)
}

// 更新页面打开期间调用 watchUpdate，关闭时调用返回的函数。
export function watchUpdate() {
  viewers++
  pull()
  return () => {
    viewers--
    if (!updateRunning.value) schedule()
  }
}

// 状态接口每几秒带回一份不含日志的任务。借它发现任务开始了（比如自动更新，或刷新页面前就在执行的），
// 然后切到快速轮询。
export function noticeUpdate(info: UpdateInfo | undefined) {
  if (!info) return
  if (!updateInfo.value) updateInfo.value = info
  const t = info.task
  if (t && (t.id !== taskId || t.state !== updateTask.value?.state) && !timer) pull()
}

// 开始或取消任务之后，把接口返回的状态立刻用上。
export async function adoptUpdate(info: UpdateInfo) {
  await accept(info, 0)
  updateOffline.value = false
  schedule()
}

export function resetUpdate() {
  stop()
  taskId = ''
  lastSeq = 0
  updateLogs.value = []
  updateInfo.value = null
  updateOffline.value = false
}
