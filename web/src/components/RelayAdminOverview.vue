<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton } from 'naive-ui'
import { RotateCcw, TriangleExclamationPoint } from '@lucide/vue'
import { api, type ApiError, type RelayAdminOverview } from '../api'
import { cpuPercent, errorView, overviewCards, poll, sharedTokenWarning, type CpuSample, type Poll } from '../relayAdminView'

// 概览：一组指标卡片，看着的时候每 5 秒刷新一次，离开（组件卸载）就停。
const emit = defineEmits<{ problem: [err: unknown]; data: [o: RelayAdminOverview] }>()

const data = ref<RelayAdminOverview | null>(null)
const cpu = ref<number | null>(null)
const stale = ref('')
const refreshing = ref(false)
let last: CpuSample | undefined
let poller: Poll | undefined

onMounted(() => {
  poller = poll(() => api.relayAdminOverview(), {
    onData: (o) => {
      const sample = { cpuSeconds: o.resources.cpuSeconds, at: Date.now() }
      const v = cpuPercent(last, sample)
      // 算不出来（第一次、Relay 重启过）时留空，不沿用上一次的数。
      cpu.value = v
      last = sample
      data.value = o
      stale.value = ''
      emit('data', o)
    },
    onError: (e, final) => {
      // 没设置好、令牌不对：交给窗口去显示设置表单。其余的留着上一次的数，说明没刷新成功。
      if (final || !data.value) emit('problem', e)
      if (!final) stale.value = errorView(e as ApiError).text || '没有刷新成功'
    },
  })
})
onBeforeUnmount(() => poller?.stop())

const cards = computed(() => (data.value ? overviewCards(data.value, cpu.value) : []))
const warn = computed(() => !!data.value && sharedTokenWarning(data.value))
async function refresh() {
  refreshing.value = true
  await poller?.refresh()
  refreshing.value = false
}
</script>

<template>
  <div class="ra-overview">
    <div class="ra-line">
      <span class="hint">每 5 秒刷新一次</span>
      <span class="spacer" />
      <NButton size="tiny" :loading="refreshing" :disabled="refreshing" aria-label="立即刷新" @click="refresh"><template #icon><RotateCcw :size="13" /></template>刷新</NButton>
    </div>
    <p v-if="stale && data" class="callout warn" role="status">没有刷新成功，下面是上一次的数据：{{ stale }}</p>
    <p v-if="!data && !stale" class="empty">正在读取…</p>
    <p v-if="warn" class="callout warn">
      <TriangleExclamationPoint :size="15" />
      <span>这台 Relay 已经有用户，同时还接受共享令牌：被停用的用户换回共享令牌仍然能连。全部账号迁移完后，在 Relay 上换掉共享令牌并关掉它。</span>
    </p>
    <dl v-if="data" class="ra-cards">
      <div v-for="c in cards" :key="c.id" class="ra-card">
        <dt>{{ c.label }}</dt>
        <dd class="value">{{ c.value }}</dd>
        <dd v-if="c.sub" class="sub">{{ c.sub }}</dd>
      </div>
    </dl>
  </div>
</template>
