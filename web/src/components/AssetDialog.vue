<script setup lang="ts">
import { computed, reactive, ref } from 'vue'
import { api, ApiError, type Asset, type AssetInput, type Folder, type NodeInfo } from '../api'

const props = defineProps<{ asset: Asset | null; folders: Folder[]; online: boolean; nodes: NodeInfo[] }>()
const emit = defineEmits<{ close: []; saved: [] }>()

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

async function save() {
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
    emit('saved')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

async function remove() {
  if (!props.asset || !window.confirm(`把"${props.asset.name}"移入 Vaultwarden 的回收站？`)) return
  busy.value = true
  try {
    await api.deleteAsset(props.asset.id)
    emit('saved')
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
      <h2>{{ editing ? '编辑资产' : '新建资产' }}</h2>
      <p v-if="!online" class="warn">当前离线，不能保存修改。</p>
      <label class="field">
        <span>名称</span>
        <input v-model="form.name" required autofocus />
      </label>
      <div class="row">
        <label class="field" style="flex: 3">
          <span>主机地址</span>
          <input v-model="form.host" required placeholder="10.0.0.5 或 host.example.com" />
        </label>
        <label class="field">
          <span>端口</span>
          <input v-model.number="form.port" type="number" min="1" max="65535" required />
        </label>
      </div>
      <div class="row">
        <label class="field">
          <span>用户名</span>
          <input v-model="form.username" required autocomplete="off" />
        </label>
        <label class="field">
          <span>分组</span>
          <select v-model="form.folderId">
            <option value="">未分组</option>
            <option v-for="f in folders" :key="f.id" :value="f.id">{{ f.name }}</option>
          </select>
        </label>
      </div>
      <label class="field">
        <span>
          密码
          <template v-if="asset?.hasPassword && !cleared.password">
            · 已设置，留空表示不改 <a href="#" @click.prevent="cleared.password = true">清除</a>
          </template>
          <template v-else-if="cleared.password"> · 保存后清除</template>
        </span>
        <input v-model="form.password" type="password" autocomplete="new-password" />
      </label>
      <label class="field">
        <span>
          私钥（OpenSSH 格式）
          <template v-if="asset?.hasPrivateKey && !cleared.privateKey">
            · 已设置，留空表示不改 <a href="#" @click.prevent="cleared.privateKey = true">清除</a>
          </template>
          <template v-else-if="cleared.privateKey"> · 保存后清除</template>
        </span>
        <textarea v-model="form.privateKey" rows="4" spellcheck="false" placeholder="-----BEGIN OPENSSH PRIVATE KEY-----" />
      </label>
      <label class="field">
        <span>
          私钥口令
          <template v-if="asset?.hasPassphrase && !cleared.passphrase">
            · 已设置，留空表示不改 <a href="#" @click.prevent="cleared.passphrase = true">清除</a>
          </template>
          <template v-else-if="cleared.passphrase"> · 保存后清除</template>
        </span>
        <input v-model="form.passphrase" type="password" autocomplete="new-password" />
      </label>
      <label class="field">
        <span>连接方式</span>
        <select v-model="form.route">
          <option value="auto">自动</option>
          <option value="direct">只直连</option>
          <option value="relay">只经出口节点</option>
        </select>
      </label>
      <label v-if="form.route !== 'direct'" class="field">
        <span>出口节点 · 留空则自动探测，连通后会记住</span>
        <select v-model="form.exitNode">
          <option value="">自动探测</option>
          <option v-for="n in nodes" :key="n.id" :value="n.id">{{ n.name }}{{ n.self ? '（本机）' : '' }}{{ n.online ? '' : ' · 离线' }}</option>
          <option v-if="form.exitNode && !nodes.some((n) => n.id === form.exitNode)" :value="form.exitNode">
            {{ form.exitNode }}（已不在节点名单里）
          </option>
        </select>
      </label>
      <label class="field">
        <span>备注</span>
        <input v-model="form.notes" />
      </label>
      <div v-if="asset?.hostKey" class="hostkey">
        <span class="hint">已信任的主机公钥</span>
        <div class="mono">{{ asset.hostKey }}</div>
        <label class="hint"><input v-model="forgetHostKey" type="checkbox" /> 不再信任，下次连接时重新确认指纹</label>
      </div>
      <p v-if="error" class="error">{{ error }}</p>
      <div class="actions">
        <button v-if="editing" type="button" class="danger" :disabled="busy || !online" @click="remove">删除</button>
        <span class="spacer" />
        <button type="button" @click="emit('close')">取消</button>
        <button class="primary" type="submit" :disabled="busy || !online">{{ busy ? '正在保存…' : '保存' }}</button>
      </div>
    </form>
  </div>
</template>

<style scoped>
a { color: var(--accent); }
.hostkey { margin-bottom: 12px; display: grid; gap: 4px; }
</style>
