<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { api, ApiError } from '../api'

// 主密码表单：登录页和"保险库已锁定"的提示共用。
const props = defineProps<{ submitLabel: string; retryAfter?: number }>()
const emit = defineEmits<{ done: [] }>()

const password = ref('')
const input = ref<HTMLInputElement>()
onMounted(() => input.value?.focus())
const totp = ref('')
const needTotp = ref(false)
const error = ref('')
const busy = ref(false)
const wait = ref(props.retryAfter ?? 0)
let timer = 0

function startCountdown(seconds: number) {
  wait.value = seconds
  window.clearInterval(timer)
  timer = window.setInterval(() => {
    wait.value -= 1
    if (wait.value <= 0) window.clearInterval(timer)
  }, 1000)
}
if (wait.value > 0) startCountdown(wait.value)
onBeforeUnmount(() => window.clearInterval(timer))

async function submit() {
  if (busy.value || wait.value > 0 || !password.value) return
  busy.value = true
  error.value = ''
  try {
    await api.login(password.value, totp.value)
    password.value = ''
    emit('done')
  } catch (e) {
    const err = e as ApiError
    error.value = err.message
    if (err.code === 'TWO_FACTOR_REQUIRED') needTotp.value = true
    const retry = Number(err.data.retryAfter)
    if (retry > 0) startCountdown(retry)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <form @submit.prevent="submit">
    <label class="field">
      <span>主密码（即 Vaultwarden 账号的主密码）</span>
      <input ref="input" v-model="password" type="password" autocomplete="current-password" />
    </label>
    <label v-if="needTotp" class="field">
      <span>两步验证码</span>
      <input v-model="totp" inputmode="numeric" autocomplete="one-time-code" />
    </label>
    <p v-if="error" class="error">{{ error }}</p>
    <p v-if="wait > 0" class="hint">请等待 {{ wait }} 秒后再试。</p>
    <div class="actions">
      <slot name="extra" />
      <button class="primary" type="submit" :disabled="busy || wait > 0 || !password">
        {{ busy ? '正在校验…' : submitLabel }}
      </button>
    </div>
  </form>
</template>

<style scoped>
.actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 16px; }
</style>
