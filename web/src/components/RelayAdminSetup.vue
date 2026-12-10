<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { NButton, NInput, NRadio, NRadioGroup, NSelect } from 'naive-ui'
import { api, ApiError, type NodeInfo, type RelayAdminConfig } from '../api'
import { errorView } from '../relayAdminView'
import { canSaveSetup, minTokenLength, tokenNeeded, viaChoice, type Via } from '../relayAdminVia'

// 管理连接的设置。两种方式：
//   经 Relay 地址：直接请求“节点与中继”里那个 Relay 地址上的管理接口，只要管理令牌；
//   经出口节点：经哪台节点、管理端口的地址、管理令牌。
// 保存时 Agent 会用这组设置实际连一次，连不上不保存。令牌存在保险库里，这里不回显。
// tokenRejected：是因为 Relay 不认保存着的令牌才回到这里的，要填一个新的。
// offerNode：Relay 没有在中继端口上开管理接口，原因旁边给一个“改用经出口节点”。
const props = defineProps<{
  config: RelayAdminConfig | null
  nodes: NodeInfo[]
  relayUrl: string
  reason?: string
  tokenRejected?: boolean
  offerNode?: boolean
}>()
const emit = defineEmits<{ saved: [cfg: RelayAdminConfig]; fatal: [] }>()

const choice = computed(() => viaChoice(props.relayUrl, props.config))
const via = ref<Via>('node')
// 没选的时候是 null（不是空串），下拉框才会显示占位文字。
const node = ref<string | null>(null)
const addr = ref('')
const token = ref('')
const busy = ref(false)
const error = ref('')
// 保存时得到 RELAY_ADMIN_NOT_ENABLED：错误旁边也给“改用经出口节点”。
const errorOfferNode = ref(false)
watch(
  () => props.config,
  (c) => {
    node.value = c?.node || node.value
    addr.value = c?.addr || addr.value || '127.0.0.1:8081'
    via.value = choice.value.via
  },
  { immediate: true },
)
watch(via, () => {
  error.value = ''
  errorOfferNode.value = false
})
const options = computed(() =>
  props.nodes.map((n) => ({ value: n.id, label: `${n.name}${n.self ? '（本机）' : ''}${n.online ? '' : ' · 不在线'}` })),
)
const tokenSet = computed(() => !!props.config?.tokenSet && props.config.via === via.value)
// 换了方式、节点或地址就要重新填写令牌：保存着的令牌只发给保存它时验证过的那个地方。
const needToken = computed(() => tokenNeeded(props.config, via.value, node.value ?? '', addr.value, !!props.tokenRejected))
const tokenHint = computed(() => {
  const min = minTokenLength(via.value)
  if (!tokenSet.value) return `Relay 配置里的 admin_token，至少 ${min} 个字符`
  if (props.tokenRejected) return '保存着的那个不对，请重新填写'
  if (needToken.value) return via.value === 'relay' ? 'Relay 地址或证书变了，要重新填写' : '换了节点或地址，要重新填写'
  return '已设置，留空表示不改'
})
const canSave = computed(() =>
  canSaveSetup({ via: via.value, node: node.value ?? '', addr: addr.value, token: token.value, needToken: needToken.value, relayAllowed: choice.value.relayAllowed }),
)

function useNode() {
  via.value = 'node'
}

async function save() {
  if (!canSave.value || busy.value) return
  busy.value = true
  error.value = ''
  errorOfferNode.value = false
  try {
    const t = token.value.trim() ? token.value.trim() : null
    const cfg = via.value === 'relay' ? await api.saveRelayAdminConfig('relay', '', '', t) : await api.saveRelayAdminConfig('node', node.value ?? '', addr.value.trim(), t)
    token.value = ''
    emit('saved', cfg)
  } catch (e) {
    const name = props.nodes.find((n) => n.id === node.value)?.name
    const v = errorView(e as ApiError, name, via.value)
    if (v.fatal) emit('fatal')
    else {
      error.value = v.text
      errorOfferNode.value = !!v.useNode
    }
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <form class="ra-setup" @submit.prevent="save">
    <p v-if="reason" class="callout warn" role="alert">
      {{ reason }}
      <button v-if="offerNode && via === 'relay'" type="button" class="link" @click="useNode">改用经出口节点</button>
    </p>
    <div class="field">
      <span class="label">连接方式</span>
      <NRadioGroup v-model:value="via" name="relay-admin-via" :disabled="busy">
        <NRadio value="relay" :disabled="!choice.relayAllowed">经 Relay 地址</NRadio>
        <NRadio value="node">经出口节点</NRadio>
      </NRadioGroup>
      <p v-if="!choice.relayAllowed" class="hint">“经 Relay 地址”不可选：{{ choice.relayNote }}</p>
    </div>

    <template v-if="via === 'relay'">
      <p class="hint lead">
        直接请求 Relay 地址 <span class="mono">{{ relayUrl }}</span> 上的管理接口，不需要 Relay 旁边的节点。
        Relay 要在 relay.toml 里打开 admin_on_relay_port（管理令牌至少 32 个字符）。
        请求带上 Relay 设置里的附加请求头，不带中继令牌；管理令牌只发给这个地址和它此刻的证书。
      </p>
    </template>
    <template v-else>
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
    </template>
    <div class="field">
      <span class="label">管理令牌 · {{ tokenHint }}</span>
      <NInput v-model:value="token" type="password" placeholder="" show-password-on="click" :disabled="busy" :input-props="{ autocomplete: 'new-password', 'aria-label': '管理令牌' }" />
    </div>
    <p class="hint">令牌保存在保险库里，本账号的每台 Agent 解锁后都能用它。只想在这台机器上用的话，用完点“退出登录”。</p>
    <p v-if="error" class="callout error" role="alert">
      {{ error }}
      <button v-if="errorOfferNode" type="button" class="link" @click="useNode">改用经出口节点</button>
    </p>
    <div class="ra-line">
      <span class="spacer" />
      <NButton type="primary" attr-type="submit" :loading="busy" :disabled="busy || !canSave">测试并保存</NButton>
    </div>
  </form>
</template>
