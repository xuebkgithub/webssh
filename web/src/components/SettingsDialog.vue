<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { NButton, NInputNumber, NModal, NSwitch } from 'naive-ui'
import { LoaderCircle, Monitor, Moon, Sun, X } from '@lucide/vue'
import { setThemeMode, themeMode, type ThemeMode } from '../theme'
import { useConfirm } from '../ui'
import { api, ApiError, type Settings, type UpdateInfo } from '../api'

const props = defineProps<{ update?: UpdateInfo; sessions: number }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const confirm = useConfirm()
const show = ref(true)

// 外观只影响这个浏览器，选了立刻生效，不需要点保存。
const themes: { value: ThemeMode; label: string; icon: typeof Sun }[] = [
  { value: 'system', label: '跟随系统', icon: Monitor },
  { value: 'light', label: '浅色', icon: Sun },
  { value: 'dark', label: '深色', icon: Moon },
]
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
  const warn = props.sessions > 0 ? `有 ${props.sessions} 个终端会话，更新会把它们全部断开。` : undefined
  if (!(await confirm({ title: `现在安装 ${props.update?.latest} 并重启 Agent？`, content: warn, confirmText: '安装并重启', danger: props.sessions > 0 }))) return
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
      show.value = false
    }
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <NModal v-model:show="show" @after-leave="emit('close')">
    <div class="dialog" role="dialog" aria-modal="true"><form @submit.prevent="save">
      <header>
        <h2>设置</h2>
        <button type="button" class="icon-btn" aria-label="关闭" @click="show = false"><X :size="16" /></button>
      </header>
      <div class="body">
        <h3>外观</h3>
        <div class="segmented" role="radiogroup" aria-label="主题">
          <button
            v-for="t in themes"
            :key="t.value"
            type="button"
            role="radio"
            :aria-checked="themeMode === t.value"
            :class="{ on: themeMode === t.value }"
            @click="setThemeMode(t.value)"
          >
            <component :is="t.icon" :size="14" />
            {{ t.label }}
          </button>
        </div>

        <template v-if="settings">
          <h3>访问</h3>
          <div class="setting">
            <div>
              <div class="title">允许局域网内的其他设备访问</div>
              <p class="hint">
                打开后监听所有网卡，其他设备用 http://本机IP:{{ settings.port }} 访问，主密码登录。
                走的是 HTTP，主密码和终端内容在局域网内是明文，只在你信任的网络里打开。
              </p>
            </div>
            <NSwitch v-model:value="settings.lan" />
          </div>
          <div class="setting">
            <div class="title">端口</div>
            <NInputNumber
              :value="settings.port"
              :min="1024"
              :max="65535"
              :show-button="false"
              class="num"
              @update:value="(v: number | null) => v !== null && (settings!.port = v)"
            />
          </div>

          <h3>会话</h3>
          <div class="setting">
            <div>
              <div class="title">空闲自动锁定</div>
              <p class="hint">分钟，0 为不锁定</p>
            </div>
            <NInputNumber
              :value="settings.autoLockMinutes"
              :min="0"
              :max="1440"
              :show-button="false"
              class="num"
              @update:value="(v: number | null) => v !== null && (settings!.autoLockMinutes = v)"
            />
          </div>
          <div class="setting">
            <div>
              <div class="title">无人查看的终端会话保留</div>
              <p class="hint">分钟</p>
            </div>
            <NInputNumber
              :value="settings.sessionKeepMinutes"
              :min="1"
              :max="10080"
              :show-button="false"
              class="num"
              @update:value="(v: number | null) => v !== null && (settings!.sessionKeepMinutes = v)"
            />
          </div>

          <h3>更新</h3>
          <div class="setting">
            <div>
              <div class="title">自动更新</div>
              <p class="hint">每 6 小时检查一次。没有终端会话时自动安装并重启；有会话时只下载，等你点"立即更新"。</p>
            </div>
            <NSwitch v-model:value="settings.autoUpdate" />
          </div>
          <div class="setting">
            <div>
              <div class="title">当前版本 {{ update?.current ?? '未知' }}</div>
              <p v-if="update?.available" class="hint new">新版本 {{ update.latest }}{{ update.staged ? '（已下载）' : '' }}</p>
              <p v-if="updateNote || update?.error" class="hint">{{ updateNote || update?.error }}</p>
            </div>
            <div class="btns">
              <NButton size="small" :loading="checking" :disabled="checking" @click="checkUpdate">{{ checking ? '检查中…' : '检查更新' }}</NButton>
              <NButton v-if="update?.staged" size="small" type="primary" @click="applyUpdate">立即更新</NButton>
            </div>
          </div>
          <p v-if="update?.rolledBack" class="callout warn">上次更新到 {{ update.rolledBack }} 后无法启动，已自动回滚。这个版本不会再安装。</p>

          <h3>关于</h3>
          <dl>
            <dt>Vaultwarden</dt>
            <dd>{{ settings.serverUrl }}</dd>
            <dt>账号</dt>
            <dd>{{ settings.email }}</dd>
            <dt>数据目录</dt>
            <dd class="mono">{{ settings.dataDir }}</dd>
          </dl>
        </template>
        <p v-else-if="!error" class="loading hint"><LoaderCircle :size="16" class="spin" />正在读取设置…</p>
        <p v-if="note" class="callout warn">{{ note }}</p>
        <p v-if="error" class="callout error" role="alert">{{ error }}</p>
      </div>
      <footer>
        <NButton @click="show = false">关闭</NButton>
        <NButton type="primary" attr-type="submit" :loading="busy" :disabled="busy || !settings">保存</NButton>
      </footer>
    </form></div>
  </NModal>
</template>

<style scoped>
.segmented { display: flex; gap: 2px; padding: 3px; border-radius: 10px; background: var(--hover); }
.segmented button {
  flex: 1; display: flex; align-items: center; justify-content: center; gap: 6px; height: 28px;
  border: 0; border-radius: 7px; background: transparent; color: var(--muted);
  font: inherit; font-size: 13px; cursor: pointer; transition: background 0.15s var(--ease), color 0.15s var(--ease);
}
.segmented button:hover { color: var(--text); }
.segmented button.on { background: var(--panel); color: var(--text); box-shadow: 0 0 0 1px var(--line), 0 1px 3px rgba(0, 0, 0, 0.18); }
:root[data-theme='dark'] .segmented button.on { background: var(--active); }
.segmented button:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }

.setting { display: flex; align-items: center; justify-content: space-between; gap: 20px; padding: 9px 0; }
.setting + .setting { border-top: 1px solid var(--line); }
.setting .title { font-size: 13px; }
.setting .hint { margin: 2px 0 0; }
.setting .new { color: var(--accent); }
.setting > :last-child { flex: none; }
.num { width: 96px; }
.btns { display: flex; gap: 8px; }
dl { display: grid; grid-template-columns: auto 1fr; gap: 6px 16px; margin: 0 0 8px; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; word-break: break-all; }
.loading { display: flex; align-items: center; gap: 8px; padding: 20px 0; }
</style>
