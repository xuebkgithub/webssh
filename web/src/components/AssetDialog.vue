<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { NButton, NCheckbox, NInput, NInputNumber, NModal, NSelect, type InputInst } from 'naive-ui'
import { TriangleExclamationPoint, X } from '@lucide/vue'
import { useConfirm } from '../ui'
import { api, ApiError, type Asset, type AssetInput, type Folder, type ForwardKind, type ListenNode, type NodeInfo } from '../api'

const props = defineProps<{ asset: Asset | null; folders: Folder[]; online: boolean; offlineReason?: string; nodes: NodeInfo[] }>()
const emit = defineEmits<{ close: []; saved: [] }>()
const confirm = useConfirm()

// 先播完退场动效，再通知外面卸载。
const show = ref(true)
const nameInput = ref<InputInst>()
// 对话框一挂载就是打开的，等它的内容渲染出来再聚焦。
onMounted(() => nextTick(() => nameInput.value?.focus()))
let outcome: 'close' | 'saved' = 'close'
function dismiss(as: 'close' | 'saved') {
  outcome = as
  show.value = false
}
function afterLeave() {
  if (outcome === 'saved') emit('saved')
  else emit('close')
}

const editing = computed(() => props.asset !== null)
const form = reactive({
  name: props.asset?.name ?? '',
  host: props.asset?.host ?? '',
  port: props.asset?.port ?? 22,
  username: props.asset?.username ?? 'root',
  folderId: props.asset?.folderId ?? '',
  notes: props.asset?.notes ?? '',
  route: props.asset?.route ?? 'auto',
  exitNode: props.asset?.exitNode ?? '',
  password: '',
  privateKey: '',
  passphrase: '',
  // 端口转发。kind 为空是 SSH 主机；新建之后类型不能再改。
  kind: (props.asset?.kind ?? '') as ForwardKind | '',
  listenPort: (props.asset?.listenPort || null) as number | null,
  web: props.asset?.web ?? '',
})
const isForward = computed(() => form.kind !== '')
// 新建时在"SSH 主机"和"端口转发"之间选。
function pickType(forward: boolean) {
  if (forward === isForward.value) return
  form.kind = forward ? 'tcp' : ''
  form.port = forward ? 80 : 22
  form.username = forward ? '' : 'root'
  form.exitNode = ''
}
function pickKind(k: ForwardKind) {
  form.kind = k
  if (k !== 'tcp') form.web = ''
}
const kindOptions = [
  { label: 'TCP：一个固定的地址和端口', value: 'tcp' },
  { label: 'UDP：一个固定的地址和端口', value: 'udp' },
  { label: 'SOCKS5：整个内网，目标由客户端指定', value: 'socks5' },
]
const webOptions = [
  { label: '不是网页', value: '' },
  { label: '是，用 http 打开', value: 'http' },
  { label: '是，用 https 打开', value: 'https' },
]
// 没有按节点改写时本机监听的端口，和 Agent 里的算法一样。
const defaultListenPort = computed(() => {
  if (form.listenPort) return form.listenPort
  if (form.kind === 'socks5') return 1080
  const p = Number(form.port) || 0
  return p >= 1024 ? p : p + 10000
})
// 监听节点：每个登记过的节点一行。on 表示选中。
interface ListenRow extends ListenNode { id: string; name: string; self: boolean; online: boolean; on: boolean; gone: boolean }
const listenRows = reactive<ListenRow[]>(
  [...props.nodes]
    .sort((a, b) => Number(b.self) - Number(a.self))
    .map((n) => {
      const cur = props.asset?.listen?.[n.id]
      return { id: n.id, name: n.name, self: n.self, online: n.online, on: !!cur, gone: false, auto: cur?.auto ?? true, port: cur?.port || undefined, lan: !!cur?.lan }
    }),
)
const hasSelfNode = computed(() => props.nodes.some((n) => n.self))
const exitOptions = computed(() => {
  const out = props.nodes.map((n) => ({ label: `${n.name}${n.self ? '（本机）' : ''}${n.online ? '' : ' · 离线'}`, value: n.id }))
  if (form.exitNode && !props.nodes.some((n) => n.id === form.exitNode)) {
    out.push({ label: `${form.exitNode}（已不在节点名单里）`, value: form.exitNode })
  }
  return out
})
// SOCKS5 没有用户名密码时不能开给局域网：那等于把出口节点的整个内网交给局域网里的每一台设备。
const socksHasAuth = computed(() => !!form.username.trim() && (form.password !== '' || (!!props.asset?.hasPassword && !cleared.password)))
const lanBlocked = computed(() => form.kind === 'socks5' && !socksHasAuth.value)
const anyLan = computed(() => listenRows.some((r) => r.on && r.lan))
// 已设置的密码、私钥、口令不会发给浏览器。留空表示不改，点"清除"才会删掉。
const cleared = reactive({ password: false, privateKey: false, passphrase: false })
const forgetHostKey = ref(false)
const error = ref('')
const busy = ref(false)

function secret(key: 'password' | 'privateKey' | 'passphrase'): string | null {
  if (form[key] !== '') return form[key]
  return cleared[key] ? '' : null
}

const folderOptions = computed(() => [{ label: '未分组', value: '' }, ...props.folders.map((f) => ({ label: f.name, value: f.id }))])
const routeOptions = [
  { label: '自动', value: 'auto' },
  { label: '只直连', value: 'direct' },
  { label: '只经出口节点', value: 'relay' },
]
const nodeOptions = computed(() => {
  const out = [{ label: '自动探测', value: '' }]
  for (const n of props.nodes) out.push({ label: `${n.name}${n.self ? '（本机）' : ''}${n.online ? '' : ' · 离线'}`, value: n.id })
  if (form.exitNode && !props.nodes.some((n) => n.id === form.exitNode)) {
    out.push({ label: `${form.exitNode}（已不在节点名单里）`, value: form.exitNode })
  }
  return out
})

async function saveForward() {
  if (!form.name.trim()) return void (error.value = '请填写名称。')
  if (form.kind !== 'socks5' && !form.host.trim()) return void (error.value = '请填写目标地址。')
  if (!form.exitNode) return void (error.value = '请选择出口节点：转发的流量从它所在的网络出去。')
  if (lanBlocked.value && anyLan.value) return void (error.value = 'SOCKS5 转发要先设置用户名和密码，才能允许局域网设备连接。')
  const listen: Record<string, ListenNode> = {}
  for (const r of listenRows) {
    if (r.on) listen[r.id] = { auto: r.auto, port: r.port || 0, lan: !!r.lan }
  }
  const socks = form.kind === 'socks5'
  const input: AssetInput = {
    name: form.name,
    host: socks ? '' : form.host,
    port: socks ? 0 : Number(form.port),
    folderId: form.folderId,
    notes: form.notes,
    exitNode: form.exitNode,
    listenPort: form.listenPort ?? 0,
    web: form.kind === 'tcp' ? form.web : '',
    listen,
    username: socks ? form.username : '',
    password: socks ? secret('password') : '',
  }
  if (!props.asset) input.kind = form.kind as ForwardKind
  busy.value = true
  error.value = ''
  try {
    if (props.asset) await api.updateAsset(props.asset.id, input)
    else await api.createAsset(input)
    dismiss('saved')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

async function save() {
  if (busy.value) return
  if (isForward.value) return saveForward()
  if (!form.name.trim() || !form.host.trim() || !form.username.trim()) {
    error.value = '请填写名称、主机地址和用户名。'
    return
  }
  busy.value = true
  error.value = ''
  const input: AssetInput = {
    name: form.name,
    host: form.host,
    port: Number(form.port),
    username: form.username,
    folderId: form.folderId,
    notes: form.notes,
    route: form.route,
    exitNode: form.route === 'direct' ? undefined : form.exitNode,
    password: secret('password'),
    privateKey: secret('privateKey'),
    passphrase: secret('passphrase'),
  }
  if (forgetHostKey.value) input.hostKey = ''
  try {
    if (props.asset) await api.updateAsset(props.asset.id, input)
    else await api.createAsset(input)
    dismiss('saved')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

async function remove() {
  if (!props.asset) return
  if (!(await confirm({ title: `删除"${props.asset.name}"？`, content: '条目会移入 Vaultwarden 的回收站。', confirmText: '删除', danger: true }))) return
  busy.value = true
  try {
    await api.deleteAsset(props.asset.id)
    dismiss('saved')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <NModal v-model:show="show" :auto-focus="false" @after-leave="afterLeave">
    <div class="dialog" role="dialog" aria-modal="true"><form @submit.prevent="save">
      <header>
        <h2>{{ editing ? (isForward ? '编辑端口转发' : '编辑资产') : '新建资产' }}</h2>
        <button type="button" class="icon-btn" aria-label="关闭" @click="dismiss('close')"><X :size="16" /></button>
      </header>
      <div class="body">
        <p v-if="!online" class="callout warn"><TriangleExclamationPoint :size="15" />本机连不上 Vaultwarden，不能保存修改{{ offlineReason ? `（${offlineReason}）` : '' }}。恢复后这里会自动可用。</p>

        <div v-if="!editing" class="seg" role="tablist" aria-label="资产类型">
          <button type="button" role="tab" :aria-selected="!isForward" :class="{ on: !isForward }" @click="pickType(false)">SSH 主机</button>
          <button type="button" role="tab" :aria-selected="isForward" :class="{ on: isForward }" @click="pickType(true)">端口转发</button>
        </div>

        <h3>基本</h3>
        <label class="field">
          <span class="label">名称</span>
          <NInput ref="nameInput" v-model:value="form.name" placeholder="" />
        </label>
        <template v-if="isForward">
          <p class="hint">在一台机器上开一个端口，连到它的流量经出口节点送到它所在网络里的目标。</p>
          <div class="field">
            <span class="label">类型{{ editing ? '（建好之后不能改）' : '' }}</span>
            <NSelect :value="form.kind" :options="kindOptions" :disabled="editing" @update:value="pickKind" />
          </div>
          <div v-if="form.kind !== 'socks5'" class="row">
            <label class="field" style="flex: 3">
              <span class="label">目标地址（出口节点那边的）</span>
              <NInput v-model:value="form.host" placeholder="10.0.0.5 或内网里的域名" :input-props="{ spellcheck: false, autocapitalize: 'off' }" />
            </label>
            <div class="field">
              <span class="label">目标端口</span>
              <NInputNumber :value="form.port" :min="1" :max="65535" :show-button="false" @update:value="(v: number | null) => (form.port = v ?? 80)" />
            </div>
          </div>
          <div class="row">
            <div class="field">
              <span class="label">出口节点</span>
              <NSelect v-model:value="form.exitNode" :options="exitOptions" placeholder="必选" />
            </div>
            <div class="field">
              <span class="label">分组</span>
              <NSelect v-model:value="form.folderId" :options="folderOptions" />
            </div>
          </div>
          <p v-if="!nodes.length" class="callout warn"><TriangleExclamationPoint :size="15" />还没有登记过节点。先在出口那台机器的"设置 → 节点与中继"里登记本机。</p>
          <div class="row">
            <div class="field">
              <span class="label">默认的本机端口</span>
              <NInputNumber v-model:value="form.listenPort" :min="1" :max="65535" :show-button="false" :placeholder="String(defaultListenPort)" clearable />
            </div>
            <div v-if="form.kind === 'tcp'" class="field">
              <span class="label">这是一个网页吗</span>
              <NSelect v-model:value="form.web" :options="webOptions" />
            </div>
          </div>
          <p v-if="form.kind === 'udp'" class="hint">UDP 的数据报是装在可靠的连接里送的：DNS 这类一问一答没有问题，语音、游戏、在里面再跑一层 VPN 效果会差。</p>
          <p v-if="form.web" class="hint">不改写请求：按域名分站点的服务器可能给出默认站点，https 的证书会和 127.0.0.1 对不上。这类站点改用 SOCKS5 转发配合浏览器的代理设置。</p>
          <label class="field">
            <span class="label">备注</span>
            <NInput v-model:value="form.notes" placeholder="" />
          </label>

          <template v-if="form.kind === 'socks5'">
            <h3>客户端认证</h3>
            <p class="hint">用户名和密码都填了，SOCKS5 客户端就必须用它们认证。都不填则不认证，这时不能开给局域网。</p>
            <div class="row">
              <label class="field">
                <span class="label">用户名</span>
                <NInput v-model:value="form.username" placeholder="" :input-props="{ autocomplete: 'off', spellcheck: false, autocapitalize: 'off' }" />
              </label>
              <div class="field">
                <span class="label">
                  密码
                  <template v-if="asset?.hasPassword && !cleared.password">
                    · 已设置 <button type="button" class="link" @click="cleared.password = true">清除</button>
                  </template>
                  <template v-else-if="cleared.password"> · 保存后清除</template>
                </span>
                <NInput v-model:value="form.password" type="password" placeholder="" show-password-on="click" :input-props="{ autocomplete: 'new-password' }" />
              </div>
            </div>
          </template>

          <h3>监听节点</h3>
          <p class="hint">
            选中的机器才会按下面的设置监听。没选中的机器仍然可以手动启动这条转发：只开给它自己，用默认端口。别的机器上的改动要等它下一次同步才生效。
          </p>
          <p v-if="!hasSelfNode && nodes.length" class="hint">这台机器还没有登记为节点，所以不在下面。要让它自动启动或开给局域网，先在"设置 → 节点与中继"里登记本机。</p>
          <ul class="listen">
            <li v-for="r in listenRows" :key="r.id" :class="{ on: r.on }">
              <NCheckbox v-model:checked="r.on" class="who">{{ r.name }}{{ r.self ? '（本机）' : '' }}<span v-if="!r.online" class="muted"> · 离线</span></NCheckbox>
              <template v-if="r.on">
                <NCheckbox v-model:checked="r.auto">解锁后自动启动</NCheckbox>
                <span class="port">
                  端口
                  <NInputNumber v-model:value="r.port" size="small" :min="1" :max="65535" :show-button="false" :placeholder="String(defaultListenPort)" clearable style="width: 92px" />
                </span>
                <NCheckbox v-model:checked="r.lan" :disabled="lanBlocked && !r.lan" :title="lanBlocked ? '先设置用户名和密码' : ''">允许局域网设备连接</NCheckbox>
              </template>
            </li>
          </ul>
          <p v-if="anyLan" class="callout warn">
            <TriangleExclamationPoint :size="15" />开给局域网的端口没有认证{{ form.kind === 'socks5' ? '以外的保护' : '' }}：那台机器所在网络里的任何设备都能连到{{ form.kind === 'socks5' ? '出口节点的整个内网' : '这个目标' }}。
          </p>
        </template>
        <template v-else>
        <div class="row">
          <label class="field" style="flex: 3">
            <span class="label">主机地址</span>
            <NInput v-model:value="form.host" placeholder="10.0.0.5 或 host.example.com" :input-props="{ spellcheck: false, autocapitalize: 'off' }" />
          </label>
          <div class="field">
            <span class="label">端口</span>
            <NInputNumber
              :value="form.port"
              :min="1"
              :max="65535"
              :show-button="false"
              placeholder="22"
              @update:value="(v: number | null) => (form.port = v ?? 22)"
            />
          </div>
        </div>
        <div class="row">
          <label class="field">
            <span class="label">用户名</span>
            <NInput v-model:value="form.username" placeholder="" :input-props="{ autocomplete: 'off', spellcheck: false, autocapitalize: 'off' }" />
          </label>
          <div class="field">
            <span class="label">分组</span>
            <NSelect v-model:value="form.folderId" :options="folderOptions" />
          </div>
        </div>
        <label class="field">
          <span class="label">备注</span>
          <NInput v-model:value="form.notes" placeholder="" />
        </label>

        <h3>认证</h3>
        <div class="field">
          <span class="label">
            密码
            <template v-if="asset?.hasPassword && !cleared.password">
              · 已设置，留空表示不改 <button type="button" class="link" @click="cleared.password = true">清除</button>
            </template>
            <template v-else-if="cleared.password"> · 保存后清除</template>
          </span>
          <NInput v-model:value="form.password" type="password" placeholder="" show-password-on="click" :input-props="{ autocomplete: 'new-password' }" />
        </div>
        <div class="field">
          <span class="label">
            私钥（OpenSSH 格式）
            <template v-if="asset?.hasPrivateKey && !cleared.privateKey">
              · 已设置，留空表示不改 <button type="button" class="link" @click="cleared.privateKey = true">清除</button>
            </template>
            <template v-else-if="cleared.privateKey"> · 保存后清除</template>
          </span>
          <NInput
            v-model:value="form.privateKey"
            type="textarea"
            class="mono-input"
            :rows="4"
            placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"
            :input-props="{ spellcheck: false }"
          />
        </div>
        <div class="field">
          <span class="label">
            私钥口令
            <template v-if="asset?.hasPassphrase && !cleared.passphrase">
              · 已设置，留空表示不改 <button type="button" class="link" @click="cleared.passphrase = true">清除</button>
            </template>
            <template v-else-if="cleared.passphrase"> · 保存后清除</template>
          </span>
          <NInput v-model:value="form.passphrase" type="password" placeholder="" show-password-on="click" :input-props="{ autocomplete: 'new-password' }" />
        </div>

        <h3>连接</h3>
        <div class="row">
          <div class="field">
            <span class="label">连接方式</span>
            <NSelect v-model:value="form.route" :options="routeOptions" />
          </div>
          <div v-if="form.route !== 'direct'" class="field">
            <span class="label">出口节点</span>
            <NSelect v-model:value="form.exitNode" :options="nodeOptions" />
          </div>
        </div>
        <p v-if="form.route !== 'direct'" class="hint">出口节点选"自动探测"时会逐个尝试，连通后记住。</p>
        <div v-if="asset?.hostKey" class="hostkey">
          <span class="label">已信任的主机公钥</span>
          <div class="mono key">{{ asset.hostKey }}</div>
          <NCheckbox v-model:checked="forgetHostKey">不再信任，下次连接时重新确认指纹</NCheckbox>
        </div>
        </template>
        <p v-if="error" class="callout error" role="alert">{{ error }}</p>
      </div>
      <footer>
        <NButton v-if="editing" type="error" quaternary :disabled="busy || !online" @click="remove">删除</NButton>
        <span class="spacer" />
        <NButton @click="dismiss('close')">取消</NButton>
        <NButton type="primary" attr-type="submit" :loading="busy" :disabled="busy || !online">{{ busy ? '正在保存…' : '保存' }}</NButton>
      </footer>
    </form></div>
  </NModal>
</template>

<style scoped>
.hostkey { display: grid; gap: 6px; margin-bottom: 12px; }
.hostkey .label { color: var(--muted); font-size: 12px; }
.key { padding: 8px 10px; border-radius: var(--radius); background: var(--hover); max-height: 72px; overflow: auto; }
.seg { display: inline-flex; padding: 3px; border-radius: var(--radius); background: var(--hover); margin-bottom: 4px; }
.seg button { padding: 5px 14px; border: 0; border-radius: calc(var(--radius) - 2px); background: transparent; color: var(--muted); font: inherit; font-size: 13px; cursor: pointer; }
.seg button.on { background: var(--panel, var(--bg)); color: var(--text); box-shadow: 0 1px 2px rgb(0 0 0 / 0.12); }
.listen { list-style: none; margin: 0 0 12px; padding: 0; display: grid; gap: 4px; }
.listen li { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 16px; padding: 7px 10px; border-radius: var(--radius); }
.listen li.on { background: var(--hover); }
.listen .who { min-width: 150px; font-weight: 500; }
.listen .port { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; }
.muted { color: var(--muted); }
</style>
