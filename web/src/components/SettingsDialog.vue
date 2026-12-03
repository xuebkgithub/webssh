<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, ApiError, type Settings, type UpdateInfo } from '../api'

const props = defineProps<{ update?: UpdateInfo; sessions: number }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const settings = ref<Settings | null>(null)
const error = ref('')
const note = ref('')
const busy = ref(false)
const checking = ref(false)
const updateNote = ref('')

onMounted(async () => {
  try {
    settings.value = await api.settings()
  } catch (e) {
    error.value = (e as ApiError).message
  }
})

async function checkUpdate() {
  checking.value = true
  updateNote.value = ''
  try {
    const info = await api.checkUpdate()
    updateNote.value = info.available ? '' : '已是最新版本。'
    emit('changed')
  } catch (e) {
    updateNote.value = (e as ApiError).message
  } finally {
    checking.value = false
  }
}

async function applyUpdate() {
  const warn = props.sessions > 0 ? `有 ${props.sessions} 个终端会话，更新会把它们全部断开。` : ''
  if (!window.confirm(`${warn}现在安装 ${props.update?.latest} 并重启 Agent？`)) return
  try {
    await api.applyUpdate()
    updateNote.value = '正在安装并重启，页面稍后会自动恢复…'
  } catch (e) {
    updateNote.value = (e as ApiError).message
  }
}

async function save() {
  if (!settings.value) return
  busy.value = true
  error.value = ''
  try {
    const before = await api.settings()
    const s = settings.value
    settings.value = await api.saveSettings({
      lan: s.lan,
      port: Number(s.port),
      autoLockMinutes: Number(s.autoLockMinutes),
      sessionKeepMinutes: Number(s.sessionKeepMinutes),
      autoUpdate: s.autoUpdate,
    })
    emit('changed')
    if (before.port !== settings.value.port) {
      note.value = `端口已改为 ${settings.value.port}，请用新地址重新打开页面。`
    } else {
      emit('close')
    }
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="backdrop" @mousedown.self="emit('close')">
    <form class="dialog" @submit.prevent="save" @keydown.esc="emit('close')">
      <h2>设置</h2>
      <template v-if="settings">
        <label class="toggle">
          <input v-model="settings.lan" type="checkbox" />
          <span>允许局域网内的其他设备访问</span>
        </label>
        <p class="hint">
          打开后监听所有网卡，其他设备用 http://本机IP:{{ settings.port }} 访问，主密码登录。
          走的是 HTTP，主密码和终端内容在局域网内是明文，只在你信任的网络里打开。
        </p>
        <div class="row">
          <label class="field">
            <span>端口</span>
            <input v-model.number="settings.port" type="number" min="1024" max="65535" />
          </label>
          <label class="field">
            <span>空闲多久自动锁定（分钟，0 为不锁定）</span>
            <input v-model.number="settings.autoLockMinutes" type="number" min="0" max="1440" />
          </label>
        </div>
        <label class="field">
          <span>无人查看的终端会话保留多久（分钟）</span>
          <input v-model.number="settings.sessionKeepMinutes" type="number" min="1" max="10080" />
        </label>
        <label class="toggle">
          <input v-model="settings.autoUpdate" type="checkbox" />
          <span>自动更新</span>
        </label>
        <p class="hint">每 6 小时检查一次。没有终端会话时自动安装并重启；有会话时只下载，等你点"立即更新"。</p>
        <div class="update">
          <span>
            当前版本 {{ update?.current ?? '未知' }}
            <template v-if="update?.available"> · 新版本 {{ update.latest }}{{ update.staged ? '（已下载）' : '' }}</template>
          </span>
          <button type="button" :disabled="checking" @click="checkUpdate">{{ checking ? '检查中…' : '检查更新' }}</button>
          <button v-if="update?.staged" type="button" class="primary" @click="applyUpdate">立即更新</button>
        </div>
        <p v-if="update?.rolledBack" class="warn">上次更新到 {{ update.rolledBack }} 后无法启动，已自动回滚。这个版本不会再安装。</p>
        <p v-if="updateNote || update?.error" class="hint">{{ updateNote || update?.error }}</p>
        <dl>
          <dt>Vaultwarden</dt>
          <dd>{{ settings.serverUrl }}</dd>
          <dt>账号</dt>
          <dd>{{ settings.email }}</dd>
          <dt>数据目录</dt>
          <dd class="mono">{{ settings.dataDir }}</dd>
        </dl>
      </template>
      <p v-if="note" class="warn">{{ note }}</p>
      <p v-if="error" class="error">{{ error }}</p>
      <div class="actions">
        <button type="button" @click="emit('close')">关闭</button>
        <button class="primary" type="submit" :disabled="busy || !settings">保存</button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.toggle { display: flex; align-items: center; gap: 8px; margin-bottom: 4px; }
.update { display: flex; align-items: center; gap: 8px; margin-bottom: 8px; font-size: 13px; }
.update span { flex: 1; }
.hint { margin: 0 0 14px; }
dl { display: grid; grid-template-columns: auto 1fr; gap: 4px 14px; margin: 4px 0 0; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; word-break: break-all; }
</style>
