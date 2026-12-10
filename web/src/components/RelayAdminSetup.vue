<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { NButton, NInput, NSelect } from 'naive-ui'
import { api, ApiError, type NodeInfo, type RelayAdminConfig } from '../api'
import { errorView, tokenRequired } from '../relayAdminView'

// 到 Relay 管理端口的连接设置：经哪台节点、管理端口的地址、管理令牌。
// 保存时 Agent 会用这组设置实际连一次，连不上不保存。令牌存在保险库里，这里不回显。
// tokenRejected：是因为 Relay 不认保存着的令牌才回到这里的，要填一个新的。
const props = defineProps<{ config: RelayAdminConfig | null; nodes: NodeInfo[]; reason?: string; tokenRejected?: boolean }>()
const emit = defineEmits<{ saved: [cfg: RelayAdminConfig]; fatal: [] }>()

// 没选的时候是 null（不是空串），下拉框才会显示占位文字。
const node = ref<string | null>(null)
const addr = ref('')
const token = ref('')
const busy = ref(false)
const error = ref('')
watch(
  () => props.config,
  (c) => {
    node.value = c?.node || node.value
    addr.value = c?.addr || addr.value || '127.0.0.1:8081'
  },
  { immediate: true },
)
const options = computed(() =>
  props.nodes.map((n) => ({ value: n.id, label: `${n.name}${n.self ? '（本机）' : ''}${n.online ? '' : ' · 不在线'}` })),
)
const tokenSet = computed(() => !!props.config?.tokenSet)
// 换了节点或地址就要重新填写令牌：保存着的令牌只发给保存它时验证过的那个地方。
const needToken = computed(() => tokenRequired(props.config, node.value ?? '', addr.value, !!props.tokenRejected))
const tokenHint = computed(() => {
  if (!tokenSet.value) return 'Relay 配置里的 admin_token，至少 16 个字符'
  if (props.tokenRejected) return '保存着的那个不对，请重新填写'
  return needToken.value ? '换了节点或地址，要重新填写' : '已设置，留空表示不改'
})
const canSave = computed(() => {
  const t = token.value.trim()
  return !!node.value && !!addr.value.trim() && (t ? t.length >= 16 : !needToken.value)
})

async function save() {
  if (!canSave.value || busy.value) return
  busy.value = true
  error.value = ''
  try {
    const cfg = await api.saveRelayAdminConfig(node.value ?? '', addr.value.trim(), token.value.trim() ? token.value.trim() : null)
    token.value = ''
    emit('saved', cfg)
  } catch (e) {
    const name = props.nodes.find((n) => n.id === node.value)?.name
    const v = errorView(e as ApiError, name)
    if (v.fatal) emit('fatal')
    else error.value = v.text
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <form class="ra-setup" @submit.prevent="save">
    <p v-if="reason" class="callout warn" role="alert">{{ reason }}</p>
    <p class="hint lead">
      Relay 的管理端口只让它那台机器（或同一个内部网络）访问。Agent 经一台登记过的节点去连它：
      这台节点要和 Relay 在同一台机器上，或者在同一个内部网络里。
    </p>
    <p v-if="!nodes.length" class="callout warn">本账号还没有登记过节点。先在 Relay 那台机器上装一台 Agent、登录这个账号，并在“节点与中继”里把它登记为出口节点。</p>
    <div class="field">
      <span class="label">经哪台节点</span>
      <NSelect v-model:value="node" :options="options" placeholder="选一台和 Relay 在一起的节点" aria-label="经哪台节点" :disabled="busy || !nodes.length" />
    </div>
    <label class="field">
      <span class="label">管理端口的地址 · 从那台节点上看到的，Relay 配置里的 admin_listen</span>
      <NInput v-model:value="addr" class="mono-input" placeholder="127.0.0.1:8081" :disabled="busy" :input-props="{ spellcheck: false }" />
    </label>
    <div class="field">
      <span class="label">管理令牌 · {{ tokenHint }}</span>
      <NInput v-model:value="token" type="password" placeholder="" show-password-on="click" :disabled="busy" :input-props="{ autocomplete: 'new-password', 'aria-label': '管理令牌' }" />
    </div>
    <p class="hint">令牌保存在保险库里，本账号的每台 Agent 解锁后都能用它。只想在这台机器上用的话，用完点“退出登录”。</p>
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>
    <div class="ra-line">
      <span class="spacer" />
      <NButton type="primary" attr-type="submit" :loading="busy" :disabled="busy || !canSave">测试并保存</NButton>
    </div>
  </form>
</template>
