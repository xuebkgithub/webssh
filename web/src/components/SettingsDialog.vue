<script setup lang="ts">
import { computed, onMounted, ref, type Component } from 'vue'
import { NButton, NInputNumber, NModal, NSwitch } from 'naive-ui'
import { Activity, CircleArrowUp, Globe, Info, KeyRound, LoaderCircle, Monitor, Moon, Network, Palette, ScrollText, Sun, Timer, X } from '@lucide/vue'
import { setThemeMode, themeMode, type ThemeMode } from '../theme'
import { api, ApiError, type Settings, type Status, type VaultRoute } from '../api'
import { updateInfo, updateRunning } from '../updateTask'
import DiagPane from './DiagPane.vue'
import LogsPane from './LogsPane.vue'
import NodesPane from './NodesPane.vue'
import UpdatePane from './UpdatePane.vue'

export type SettingsSection = 'appearance' | 'access' | 'session' | 'vault' | 'nodes' | 'diag' | 'logs' | 'update' | 'about'

const props = defineProps<{ status: Status; section?: SettingsSection }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const show = ref(true)

// 左侧按类型分组，右侧只显示选中的那一类。
const sections: { id: SettingsSection; label: string; icon: Component }[] = [
  { id: 'appearance', label: '外观', icon: Palette },
  { id: 'access', label: '访问', icon: Globe },
  { id: 'session', label: '会话', icon: Timer },
  { id: 'vault', label: '保险库', icon: KeyRound },
  { id: 'nodes', label: '节点与中继', icon: Network },
  { id: 'diag', label: '网络诊断', icon: Activity },
  { id: 'logs', label: '日志', icon: ScrollText },
  { id: 'update', label: '更新', icon: CircleArrowUp },
  { id: 'about', label: '关于', icon: Info },
]
const current = ref<SettingsSection>(props.section ?? 'appearance')
const title = computed(() => sections.find((s) => s.id === current.value)?.label)
const updateAvailable = computed(() => (updateInfo.value ?? props.status.update)?.available)

// 上下方向键在导航项之间移动，和竖排的标签页一致。
function onNavKey(ev: KeyboardEvent) {
  const step = ev.key === 'ArrowDown' ? 1 : ev.key === 'ArrowUp' ? -1 : 0
  if (!step) return
  ev.preventDefault()
  const i = sections.findIndex((s) => s.id === current.value)
  current.value = sections[(i + step + sections.length) % sections.length].id
  const nav = ev.currentTarget as HTMLElement
  requestAnimationFrame(() => nav.querySelector<HTMLElement>('[aria-selected="true"]')?.focus())
}

// 外观只影响这个浏览器，选了立刻生效。
const themes: { value: ThemeMode; label: string; icon: typeof Sun }[] = [
  { value: 'system', label: '跟随系统', icon: Monitor },
  { value: 'light', label: '浅色', icon: Sun },
  { value: 'dark', label: '深色', icon: Moon },
]

// saved 是 Agent 上的值，draft 是正在改的。访问和会话各自保存自己那几项。
const saved = ref<Settings | null>(null)
const draft = ref<Settings | null>(null)
const error = ref('')
const note = ref('')
const busy = ref(false)

type VaultKey = 'vaultConnectSeconds' | 'vaultTimeoutSeconds' | 'vaultRetries' | 'vaultSyncMinutes' | 'vaultRetrySeconds'
type Key = 'lan' | 'port' | 'autoLockMinutes' | 'sessionKeepMinutes' | 'autoUpdate' | 'localShell' | 'localShellLan' | 'remoteShell' | 'peerSessions' | 'vaultRoute' | VaultKey

// 保险库的几个参数。范围和 Agent 的校验一致（internal/config 的 VaultLimits）。
const VAULT_FIELDS: { key: VaultKey; title: string; hint: string; min: number; max: number }[] = [
  { key: 'vaultConnectSeconds', title: '连接超时', hint: '秒，3 到 60。连接加 TLS 握手，每个地址单独计；一个地址迟迟连不上时会自动换下一个。', min: 3, max: 60 },
  { key: 'vaultTimeoutSeconds', title: '请求超时', hint: '秒，5 到 300。单次请求连同读完响应的时间。保险库很大或网络很慢时调大。', min: 5, max: 300 },
  { key: 'vaultRetries', title: '同步失败后重试', hint: '次，0 到 5。连不上时再试几次，都失败才转为离线（只读）。', min: 0, max: 5 },
  { key: 'vaultSyncMinutes', title: '定时同步间隔', hint: '分钟，1 到 1440。', min: 1, max: 1440 },
  { key: 'vaultRetrySeconds', title: '离线后重试间隔', hint: '秒，10 到 600。因为连不上而离线时，隔这么久再试一次。', min: 10, max: 600 },
]
// 到 Vaultwarden 的线路。
const ROUTES: { value: VaultRoute; label: string }[] = [
  { value: 'auto', label: '自动' },
  { value: 'direct', label: '只直连' },
  { value: 'relay', label: '只经 Relay' },
]
const routeInfo = computed(() => saved.value?.vaultRouteInfo)
const KEYS: Partial<Record<SettingsSection, Key[]>> = {
  access: ['lan', 'port', 'localShell', 'localShellLan', 'remoteShell', 'peerSessions'],
  session: ['autoLockMinutes', 'sessionKeepMinutes'],
  vault: ['vaultRoute', ...VAULT_FIELDS.map((f) => f.key)],
}
const dirty = computed(() => (KEYS[current.value] ?? []).some((k) => draft.value?.[k] !== saved.value?.[k]))

onMounted(async () => {
  try {
    saved.value = await api.settings()
    draft.value = { ...saved.value }
  } catch (e) {
    error.value = (e as ApiError).message
  }
})

function go(id: SettingsSection) {
  current.value = id
  error.value = ''
  note.value = ''
}

async function put(keys: Key[]) {
  if (!draft.value || !saved.value) return
  busy.value = true
  error.value = ''
  note.value = ''
  try {
    const before = saved.value
    const patch: Partial<Settings> = {}
    // 只提交改过的项：本机终端的开关在别的设备上不能改，原样带上也会被拒绝。
    for (const k of keys) if (draft.value[k] !== before[k]) (patch as Record<Key, unknown>)[k] = draft.value[k]
    const now = await api.saveSettings(patch)
    saved.value = now
    // 别的分类里没保存的改动留着。
    for (const k of keys) (draft.value as Record<Key, unknown>)[k] = now[k]
    emit('changed')
    if (before.port !== now.port && location.port === String(before.port)) {
      // Agent 马上换到新端口监听，等它换好再跳过去。登录状态按主机名保存，换端口不用重新登录。
      note.value = `端口已改为 ${now.port}，正在转到新地址…`
      window.setTimeout(() => (location.href = `${location.protocol}//${location.hostname}:${now.port}/`), 1200)
    } else {
      note.value = before.port !== now.port ? `端口已改为 ${now.port}，请用新地址重新打开页面。` : '已保存。'
    }
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

const save = () => put(KEYS[current.value] ?? [])

// 保险库分区里的"立即同步"。结果由上层刷新后的 status 反映出来。
const syncing = ref(false)
async function syncNow() {
  syncing.value = true
  error.value = ''
  try {
    await api.sync()
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    syncing.value = false
    emit('changed')
  }
}
const lastSyncText = computed(() => {
  const s = props.status
  if (!s.lastSync) return '尚未同步'
  const took = s.lastSyncMs == null ? '' : `，用了 ${s.lastSyncMs < 1000 ? `${s.lastSyncMs} 毫秒` : `${(s.lastSyncMs / 1000).toFixed(1)} 秒`}`
  return `${new Date(s.lastSync).toLocaleString()}${took}`
})

// 自动更新是个开关，拨了就生效。
async function setAutoUpdate(v: boolean) {
  if (!draft.value) return
  draft.value.autoUpdate = v
  await put(['autoUpdate'])
  if (error.value && saved.value) draft.value.autoUpdate = saved.value.autoUpdate
  else note.value = ''
}
</script>

<template>
  <NModal v-model:show="show" @after-leave="emit('close')">
    <div class="dialog settings" role="dialog" aria-modal="true" aria-label="设置">
      <nav class="nav" aria-label="设置分类">
        <h2>设置</h2>
        <div role="tablist" aria-orientation="vertical" class="tabs" @keydown="onNavKey">
          <button
            v-for="s in sections"
            :id="`settings-tab-${s.id}`"
            :key="s.id"
            type="button"
            role="tab"
            :aria-selected="current === s.id"
            :tabindex="current === s.id ? 0 : -1"
            aria-controls="settings-pane"
            :class="{ on: current === s.id }"
            @click="go(s.id)"
          >
            <component :is="s.icon" :size="15" />
            <span class="label">{{ s.label }}</span>
            <LoaderCircle v-if="s.id === 'update' && updateRunning" :size="13" class="spin mark" aria-label="任务执行中" />
            <span v-else-if="s.id === 'update' && updateAvailable" class="mark dot-new" aria-label="有新版本" />
          </button>
        </div>
      </nav>

      <section id="settings-pane" class="pane" role="tabpanel" :aria-labelledby="`settings-tab-${current}`">
        <header>
          <h2>{{ title }}</h2>
          <button type="button" class="icon-btn" aria-label="关闭" @click="show = false"><X :size="16" /></button>
        </header>

        <div class="content">
          <template v-if="current === 'appearance'">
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
            <p class="hint after">主题只保存在这个浏览器里。</p>
          </template>

          <NodesPane v-else-if="current === 'nodes' && status.unlocked" :online="status.online" @changed="emit('changed')" />
          <p v-else-if="current === 'nodes'" class="callout warn">保险库已锁定。节点和 Relay 的设置保存在保险库里，解锁后才能查看和修改。</p>

          <DiagPane v-else-if="current === 'diag'" @nodes="go('nodes')" />
          <LogsPane v-else-if="current === 'logs'" />

          <UpdatePane
            v-else-if="current === 'update'"
            :auto-update="draft?.autoUpdate"
            :sessions="status.sessions ?? 0"
            @update:auto-update="setAutoUpdate"
            @minimize="show = false"
            @changed="emit('changed')"
          />

          <template v-else-if="draft">
            <template v-if="current === 'access'">
              <div class="setting">
                <div>
                  <div class="title">允许局域网内的其他设备访问</div>
                  <p class="hint">
                    打开后监听所有网卡，其他设备用
                    <template v-if="saved?.lanAddrs?.length">
                      <template v-for="(ip, i) in saved.lanAddrs" :key="ip"><template v-if="i"> 或 </template><code>http://{{ ip }}:{{ saved.port }}</code></template>
                    </template>
                    <template v-else>http://本机IP:{{ draft.port }}</template>
                    访问，主密码登录。
                    走的是 HTTP，主密码和终端内容在局域网内是明文，只在你信任的网络里打开。
                  </p>
                </div>
                <NSwitch v-model:value="draft.lan" />
              </div>
              <div class="setting">
                <div>
                  <div class="title">端口</div>
                  <p class="hint">1024 到 65535。改了以后要用新地址重新打开页面。</p>
                </div>
                <NInputNumber
                  :value="draft.port"
                  :min="1024"
                  :max="65535"
                  :show-button="false"
                  class="num"
                  @update:value="(v: number | null) => v !== null && (draft!.port = v)"
                />
              </div>
              <div class="setting">
                <div>
                  <div class="title">本机终端和文件</div>
                  <p class="hint">
                    打开后，资产列表顶部多出"本机终端"，可以直接打开这台机器的 shell，也可以浏览、读写这台机器的文件
                    （文件面板的双栏里选"本机磁盘"，和主机之间互传），身份是运行 Agent 的用户。
                    默认关闭。
                    <template v-if="!draft.localShellEditable">这一项只能在 Agent 所在机器自己的浏览器里修改。</template>
                  </p>
                </div>
                <NSwitch
                  :value="draft.localShell"
                  :disabled="!draft.localShellEditable"
                  @update:value="(v: boolean) => ((draft!.localShell = v), v || (draft!.localShellLan = false))"
                />
              </div>
              <div class="setting">
                <div>
                  <div class="title">允许局域网设备使用本机终端和文件</div>
                  <p class="hint">
                    关闭时只有这台机器自己的浏览器能用本机终端、访问本机的文件。打开后，能登录这个界面的局域网设备都能
                    拿到这台机器的 shell 和文件，而且内容在局域网内是明文。
                  </p>
                </div>
                <NSwitch
                  v-model:value="draft.localShellLan"
                  :disabled="!draft.localShellEditable || !draft.localShell || !draft.lan"
                />
              </div>
              <div class="setting">
                <div>
                  <div class="title">允许其他 Agent 打开本机终端和文件</div>
                  <p class="hint">
                    打开后，登录了同一个账号的其他 Agent 会在"终端"里看到这台机器，可以经隧道打开它的
                    shell、读写它的文件。这台机器要先登记为出口节点。注意：拿到账号隧道密钥就等于拿到这台机器的 shell
                    和文件。关掉时已经打开的一并断开。默认关闭。
                    <template v-if="!draft.localShellEditable">这一项只能在 Agent 所在机器自己的浏览器里修改。</template>
                  </p>
                </div>
                <NSwitch v-model:value="draft.remoteShell" :disabled="!draft.localShellEditable" />
              </div>
              <div class="setting">
                <div>
                  <div class="title">允许其他 Agent 查看和接入本机的终端会话</div>
                  <p class="hint">
                    打开时，登录了同一个账号的其他 Agent 能看到这台机器上正在运行的终端会话，接入进来旁观或接管，也能结束它们。
                    本机终端的会话只在上面一项也打开时才对它们可见；文件会话不可见。这台机器要先登记为出口节点。
                    每次被接入、被接管都记在日志的"登录与账号"里，但认不出是哪一台 Agent。关掉时已有的接入一并断开，会话本身不受影响。默认打开。
                    <template v-if="!draft.localShellEditable">这一项只能在 Agent 所在机器自己的浏览器里修改。</template>
                  </p>
                </div>
                <NSwitch v-model:value="draft.peerSessions" :disabled="!draft.localShellEditable" />
              </div>
            </template>

            <template v-else-if="current === 'session'">
              <div class="setting">
                <div>
                  <div class="title">空闲自动锁定</div>
                  <p class="hint">分钟，0 为不锁定</p>
                </div>
                <NInputNumber
                  :value="draft.autoLockMinutes"
                  :min="0"
                  :max="1440"
                  :show-button="false"
                  class="num"
                  @update:value="(v: number | null) => v !== null && (draft!.autoLockMinutes = v)"
                />
              </div>
              <div class="setting">
                <div>
                  <div class="title">无人查看的终端会话保留</div>
                  <p class="hint">分钟</p>
                </div>
                <NInputNumber
                  :value="draft.sessionKeepMinutes"
                  :min="1"
                  :max="10080"
                  :show-button="false"
                  class="num"
                  @update:value="(v: number | null) => v !== null && (draft!.sessionKeepMinutes = v)"
                />
              </div>
            </template>

            <template v-else-if="current === 'vault'">
              <dl>
                <dt>Vaultwarden</dt>
                <dd>{{ draft.serverUrl }}</dd>
                <dt>账号</dt>
                <dd>{{ draft.email }}</dd>
                <dt>状态</dt>
                <dd>
                  <template v-if="!status.unlocked">已锁定</template>
                  <template v-else-if="status.online">
                    <span class="dot ok" /> 在线<template v-if="status.vaultVia === 'relay'">，经 Relay 中转</template>
                  </template>
                  <template v-else><span class="dot warn" /> 离线（只读）。{{ status.offlineReason }}</template>
                </dd>
                <dt>上次同步</dt>
                <dd>
                  {{ lastSyncText }}
                  <NButton size="tiny" class="sync-now" :loading="syncing" :disabled="syncing || !status.unlocked" @click="syncNow">立即同步</NButton>
                </dd>
              </dl>
              <div class="setting">
                <div>
                  <div class="title">线路</div>
                  <p class="hint">
                    自动：先直连 Vaultwarden，连不上时改经 Relay 中转，直连恢复后换回来。
                    <template v-if="routeInfo?.relayKnown">备用的 Relay 是 {{ routeInfo.relayHost }}。</template>
                    <template v-else>这台机器还不知道 Relay 的地址，现在只能直连；在"节点与中继"里配置 Relay 并同步一次之后才有备用线路。</template>
                    Relay 那边还要配置了保险库上游才行，可以到网络诊断里看备用线路通不通。
                  </p>
                </div>
                <div class="segmented route" role="radiogroup" aria-label="线路">
                  <button
                    v-for="r in ROUTES"
                    :key="r.value"
                    type="button"
                    role="radio"
                    :aria-checked="draft.vaultRoute === r.value"
                    :class="{ on: draft.vaultRoute === r.value }"
                    @click="draft.vaultRoute = r.value"
                  >
                    {{ r.label }}
                  </button>
                </div>
              </div>
              <div v-for="f in VAULT_FIELDS" :key="f.key" class="setting">
                <div>
                  <div class="title">{{ f.title }}</div>
                  <p class="hint">{{ f.hint }}</p>
                </div>
                <NInputNumber
                  :value="draft[f.key]"
                  :min="f.min"
                  :max="f.max"
                  :show-button="false"
                  class="num"
                  @update:value="(v: number | null) => v !== null && (draft![f.key] = v)"
                />
              </div>
              <p class="hint after">
                这几项只影响这台机器，保存后立即生效，不用重启。连不上时可以
                <a href="#" @click.prevent="go('diag')">到网络诊断里测试连接</a>，看卡在哪一步。
              </p>
            </template>

            <dl v-else-if="current === 'about'">
              <dt>版本</dt>
              <dd class="mono">{{ status.version }}</dd>
              <dt>Vaultwarden</dt>
              <dd>{{ draft.serverUrl }}</dd>
              <dt>账号</dt>
              <dd>{{ draft.email }}</dd>
              <dt>数据目录</dt>
              <dd class="mono">{{ draft.dataDir }}</dd>
            </dl>
          </template>
          <p v-else-if="!error" class="loading hint"><LoaderCircle :size="16" class="spin" />正在读取设置…</p>

          <template v-if="current !== 'nodes'">
            <p v-if="note" class="callout" :class="note === '已保存。' ? 'ok' : 'warn'">{{ note }}</p>
            <p v-if="error" class="callout error" role="alert">{{ error }}</p>
          </template>
        </div>

        <footer v-if="KEYS[current]">
          <span v-if="dirty" class="hint">有未保存的改动</span>
          <NButton type="primary" :loading="busy" :disabled="busy || !dirty" @click="save">保存</NButton>
        </footer>
      </section>
    </div>
  </NModal>
</template>

<style scoped>
.settings { flex-direction: row; width: min(880px, calc(100vw - 32px)); height: min(640px, calc(100vh - 48px)); }

.nav { flex: none; width: 184px; display: flex; flex-direction: column; padding: 16px 10px; background: var(--hover); border-right: 1px solid var(--line); }
.nav h2 { margin: 0 0 12px; padding: 0 10px; font-size: 15px; font-weight: 600; }
.tabs { display: flex; flex-direction: column; gap: 2px; }
.tabs button {
  display: flex; align-items: center; gap: 9px; height: 32px; padding: 0 10px; border: 0; border-radius: 7px;
  background: transparent; color: var(--muted); font: inherit; font-size: 13px; text-align: left; cursor: pointer;
  transition: background 0.15s var(--ease), color 0.15s var(--ease);
}
.tabs button > svg { flex: none; }
.tabs button:hover { background: var(--hover); color: var(--text); }
.tabs button.on { background: var(--accent-soft); color: var(--text); }
.tabs button.on > svg:first-child { color: var(--accent); }
.tabs button:focus-visible { outline: 2px solid var(--accent); outline-offset: -1px; }
.tabs .label { flex: 1; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.tabs .mark { flex: none; color: var(--accent); }
.dot-new { width: 7px; height: 7px; border-radius: 50%; background: var(--accent); }

.pane { flex: 1; min-width: 0; display: flex; flex-direction: column; }
.pane > header { flex: none; display: flex; align-items: center; gap: 10px; padding: 14px 14px 10px 24px; }
.pane > header h2 { flex: 1; margin: 0; font-size: 15px; font-weight: 600; }
.content { flex: 1; min-height: 0; overflow-y: auto; padding: 4px 24px 20px; }
.pane > footer { flex: none; display: flex; align-items: center; justify-content: flex-end; gap: 12px; padding: 12px 24px 16px; border-top: 1px solid var(--line); }
.pane > footer .hint { margin: 0; }

.segmented { display: flex; gap: 2px; padding: 3px; border-radius: 10px; background: var(--hover); }
.segmented button {
  flex: 1; display: flex; align-items: center; justify-content: center; gap: 6px; height: 28px;
  border: 0; border-radius: 7px; background: transparent; color: var(--muted);
  font: inherit; font-size: 13px; cursor: pointer; transition: background 0.15s var(--ease), color 0.15s var(--ease);
}
.segmented.route { flex: none; }
.segmented.route button { white-space: nowrap; }
.segmented button:hover { color: var(--text); }
.segmented button.on { background: var(--panel); color: var(--text); box-shadow: 0 0 0 1px var(--line), 0 1px 3px rgba(0, 0, 0, 0.18); }
:root[data-theme='dark'] .segmented button.on { background: var(--active); }
.segmented button:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
.after { margin-top: 10px; }

.setting { display: flex; align-items: center; justify-content: space-between; gap: 20px; padding: 10px 0; }
.setting + .setting { border-top: 1px solid var(--line); }
.setting .title { font-size: 13px; }
.setting .hint { margin: 2px 0 0; }
.setting > :last-child { flex: none; }
.num { width: 96px; }
.sync-now { margin-left: 10px; }
dl { display: grid; grid-template-columns: auto 1fr; gap: 8px 20px; margin: 4px 0 8px; font-size: 13px; }
dt { color: var(--muted); }
dd { margin: 0; word-break: break-all; }
.loading { display: flex; align-items: center; gap: 8px; padding: 20px 0; }
.content > .callout { margin-top: 12px; }

/* 窄屏：导航横到上面，可以左右滑。 */
@media (max-width: 720px) {
  .settings { flex-direction: column; height: calc(100vh - 32px); }
  .nav { width: auto; padding: 12px 10px 8px; border-right: 0; border-bottom: 1px solid var(--line); }
  .nav h2 { display: none; }
  .tabs { flex-direction: row; overflow-x: auto; scrollbar-width: none; }
  .tabs button { flex: none; }
  .tabs .label { flex: none; }
  .pane { min-height: 0; }
  .pane > header { padding-left: 16px; }
  .content { padding: 4px 16px 16px; }
  .pane > footer { padding: 12px 16px; }
}
</style>
