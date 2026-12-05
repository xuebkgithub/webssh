<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { NButton, NCheckbox, NInput, NInputNumber, NModal, NSelect, type InputInst } from 'naive-ui'
import { TriangleExclamationPoint, X } from '@lucide/vue'
import { useConfirm } from '../ui'
import { api, ApiError, type Asset, type AssetInput, type Folder, type NodeInfo } from '../api'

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
})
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

async function save() {
  if (busy.value) return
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
        <h2>{{ editing ? '编辑资产' : '新建资产' }}</h2>
        <button type="button" class="icon-btn" aria-label="关闭" @click="dismiss('close')"><X :size="16" /></button>
      </header>
      <div class="body">
        <p v-if="!online" class="callout warn"><TriangleExclamationPoint :size="15" />本机连不上 Vaultwarden，不能保存修改{{ offlineReason ? `（${offlineReason}）` : '' }}。恢复后这里会自动可用。</p>

        <h3>基本</h3>
        <label class="field">
          <span class="label">名称</span>
          <NInput ref="nameInput" v-model:value="form.name" placeholder="" />
        </label>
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
</style>
