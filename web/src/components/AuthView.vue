<script setup lang="ts">
import { ref } from 'vue'
import { NButton, NInput } from 'naive-ui'
import { api, ApiError, type Status } from '../api'
import AppLogo from './AppLogo.vue'
import LoginForm from './LoginForm.vue'

defineProps<{ status: Status }>()
const emit = defineEmits<{ done: [] }>()

const serverUrl = ref('')
const email = ref('')
const error = ref('')
const busy = ref(false)
// 这台机器直连不上 Vaultwarden 时，经 Relay 中转。
const viaRelay = ref(false)
const relayUrl = ref('')
const relayToken = ref('')

async function setup() {
  if (!serverUrl.value.trim() || !email.value.trim()) {
    error.value = '请填写 Vaultwarden 地址和账号邮箱。'
    return
  }
  if (viaRelay.value && (!relayUrl.value.trim() || !relayToken.value.trim())) {
    error.value = '经 Relay 连接要同时填 Relay 的地址和令牌。'
    return
  }
  busy.value = true
  error.value = ''
  try {
    const relay = viaRelay.value ? { url: relayUrl.value.trim(), token: relayToken.value.trim() } : undefined
    await api.setup(serverUrl.value.trim(), email.value.trim(), relay)
    emit('done')
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <main class="auth">
    <section class="card">
      <div class="brand">
        <AppLogo :size="56" />
        <h1>WebSSH</h1>
      </div>
      <template v-if="!status.configured">
        <p class="lead">首次使用：填写 Vaultwarden 的地址和 WebSSH 专用账号的邮箱。资产和凭据都保存在这个账号的保险库里。</p>
        <form @submit.prevent="setup">
          <label class="field">
            <span class="label">Vaultwarden 地址</span>
            <NInput
              v-model:value="serverUrl"
              size="large"
              placeholder="https://vault.example.com"
              autofocus
              :input-props="{ spellcheck: false, autocapitalize: 'off' }"
            />
          </label>
          <label class="field">
            <span class="label">账号邮箱</span>
            <NInput v-model:value="email" size="large" placeholder="" :input-props="{ autocomplete: 'username', spellcheck: false }" />
          </label>
          <template v-if="viaRelay">
            <label class="field">
              <span class="label">Relay 地址</span>
              <NInput v-model:value="relayUrl" size="large" placeholder="https://relay.example.com" :input-props="{ spellcheck: false, autocapitalize: 'off' }" />
            </label>
            <label class="field">
              <span class="label">Relay 令牌</span>
              <NInput v-model:value="relayToken" type="password" show-password-on="click" size="large" placeholder="" :input-props="{ autocomplete: 'off', spellcheck: false }" />
            </label>
            <p class="hint relay-hint">Relay 那边要配置了保险库上游才能中转。地址和令牌只保存在这台机器上，解锁之后改用保险库里的那份。</p>
          </template>
          <p v-if="error" class="callout error" role="alert">{{ error }}</p>
          <NButton type="primary" size="large" attr-type="submit" block :loading="busy" :disabled="busy">
            {{ busy ? '正在检查…' : '保存' }}
          </NButton>
          <p class="alt">
            <a href="#" @click.prevent="viaRelay = !viaRelay">{{ viaRelay ? '不用 Relay，直接连接' : '这台机器连不上 Vaultwarden？经 Relay 连接' }}</a>
          </p>
        </form>
      </template>
      <template v-else>
        <p class="lead">{{ status.unlocked ? '保险库已解锁，输入主密码登录这个浏览器。' : '输入主密码解锁保险库。' }}</p>
        <LoginForm submit-label="登录" :retry-after="status.loginRetryAfter" @done="emit('done')" />
      </template>
    </section>
    <footer class="hint">版本 {{ status.version }}</footer>
  </main>
</template>

<style scoped>
.auth { height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 18px; padding: 20px; overflow: auto; }
.card {
  width: min(380px, 100%);
  background: var(--panel);
  border-radius: 18px;
  padding: 34px 30px 28px;
  box-shadow: var(--shadow);
  animation: rise 0.35s var(--ease) both;
}
.brand { display: flex; flex-direction: column; align-items: center; gap: 12px; margin-bottom: 14px; }
.brand svg { filter: drop-shadow(0 6px 14px rgba(0, 100, 210, 0.35)); }
h1 { margin: 0; font-size: 21px; font-weight: 600; letter-spacing: 0.01em; }
.lead { margin: 0 0 22px; text-align: center; color: var(--muted); font-size: 13px; }
.alt { margin: 14px 0 0; text-align: center; font-size: 12.5px; }
.relay-hint { margin: -4px 0 14px; }
@keyframes rise { from { opacity: 0; transform: translateY(8px) scale(0.985); } }
</style>
