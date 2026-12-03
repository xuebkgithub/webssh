<script setup lang="ts">
import { ref } from 'vue'
import { api, ApiError, type Status } from '../api'
import LoginForm from './LoginForm.vue'

defineProps<{ status: Status }>()
const emit = defineEmits<{ done: [] }>()

const serverUrl = ref('')
const email = ref('')
const error = ref('')
const busy = ref(false)

async function setup() {
  busy.value = true
  error.value = ''
  try {
    await api.setup(serverUrl.value, email.value)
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
      <h1>WebSSH</h1>
      <template v-if="!status.configured">
        <p class="hint">首次使用：填写 Vaultwarden 的地址和 WebSSH 专用账号的邮箱。资产和凭据都保存在这个账号的保险库里。</p>
        <form @submit.prevent="setup">
          <label class="field">
            <span>Vaultwarden 地址</span>
            <input v-model="serverUrl" type="url" placeholder="https://vault.example.com" required autofocus />
          </label>
          <label class="field">
            <span>账号邮箱</span>
            <input v-model="email" type="email" autocomplete="username" required />
          </label>
          <p v-if="error" class="error">{{ error }}</p>
          <div class="actions">
            <button class="primary" type="submit" :disabled="busy">{{ busy ? '正在检查…' : '保存' }}</button>
          </div>
        </form>
      </template>
      <template v-else>
        <p class="hint">{{ status.unlocked ? '保险库已解锁，输入主密码登录这个浏览器。' : '输入主密码解锁保险库。' }}</p>
        <LoginForm submit-label="登录" :retry-after="status.loginRetryAfter" @done="emit('done')" />
      </template>
      <footer class="hint">版本 {{ status.version }}</footer>
    </section>
  </main>
</template>

<style scoped>
.auth { height: 100%; display: flex; align-items: center; justify-content: center; padding: 20px; }
.card { width: min(400px, 100%); background: var(--panel); border: 1px solid var(--line); border-radius: 10px; padding: 28px; }
h1 { margin: 0 0 8px; font-size: 22px; letter-spacing: 0.02em; }
.card > .hint { margin: 0 0 18px; }
.actions { display: flex; justify-content: flex-end; margin-top: 16px; }
footer { margin-top: 20px; }
</style>
