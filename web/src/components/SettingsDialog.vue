<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, ApiError, type Settings } from '../api'

const emit = defineEmits<{ close: []; changed: [] }>()
const settings = ref<Settings | null>(null)
const error = ref('')
const note = ref('')
const busy = ref(false)

onMounted(async () => {
  try {
    settings.value = await api.settings()
  } catch (e) {
    error.value = (e as ApiError).message
  }
})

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
        <p class="hint">自动更新功能尚未实现，这个开关目前只保存设置。</p>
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
.hint { margin: 0 0 14px; }
dl { display: grid; grid-template-columns: auto 1fr; gap: 4px 14px; margin: 4px 0 0; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; word-break: break-all; }
</style>
