<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton, NInput, type InputInst } from 'naive-ui'
import { Clock } from '@lucide/vue'
import { api, ApiError } from '../api'

// 主密码表单：登录页和"保险库已锁定"的提示共用。
const props = defineProps<{ submitLabel: string; retryAfter?: number }>()
const emit = defineEmits<{ done: [] }>()

const password = ref('')
const input = ref<InputInst>()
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
      <span class="label">主密码（即 Vaultwarden 账号的主密码）</span>
      <NInput
        ref="input"
        v-model:value="password"
        type="password"
        size="large"
        placeholder=""
        show-password-on="click"
        :input-props="{ autocomplete: 'current-password' }"
      />
    </label>
    <label v-if="needTotp" class="field">
      <span class="label">两步验证码</span>
      <NInput
        v-model:value="totp"
        size="large"
        placeholder=""
        class="mono-input"
        :input-props="{ inputmode: 'numeric', autocomplete: 'one-time-code' }"
      />
    </label>
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>
    <p v-if="wait > 0" class="callout warn countdown">
      <Clock :size="15" />
      <span>请等待 <strong>{{ wait }}</strong> 秒后再试</span>
    </p>
    <div class="actions">
      <slot name="extra" />
      <NButton type="primary" size="large" attr-type="submit" block :loading="busy" :disabled="busy || wait > 0 || !password">
        {{ busy ? '正在校验…' : submitLabel }}
      </NButton>
    </div>
  </form>
</template>

<style scoped>
.actions { display: flex; gap: 8px; margin-top: 6px; }
.countdown { align-items: center; }
.countdown > svg { margin-top: 0; }
.countdown strong { font-variant-numeric: tabular-nums; font-size: 15px; }
</style>
