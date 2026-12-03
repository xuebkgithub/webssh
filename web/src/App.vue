<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { darkTheme, NConfigProvider, NDialogProvider, NMessageProvider, zhCN } from 'naive-ui'
import { LoaderCircle, TriangleExclamationPoint } from '@lucide/vue'
import { api, type Status } from './api'
import { isDark, naiveOverrides } from './theme'
import AuthView from './components/AuthView.vue'
import Workbench from './components/Workbench.vue'

const status = ref<Status | null>(null)
const unreachable = ref(false)
let timer = 0

async function refresh() {
  try {
    status.value = await api.status()
    unreachable.value = false
  } catch {
    unreachable.value = true
  }
}

onMounted(() => {
  refresh()
  timer = window.setInterval(refresh, 5000)
})
onBeforeUnmount(() => window.clearInterval(timer))
</script>

<template>
  <NConfigProvider abstract :theme="isDark ? darkTheme : null" :theme-overrides="naiveOverrides" :locale="zhCN">
    <NMessageProvider placement="top-right" :max="4" keep-alive-on-hover>
      <NDialogProvider>
        <div v-if="!status" class="boot">
          <template v-if="unreachable">
            <TriangleExclamationPoint :size="22" class="error" />
            <p class="error">连不上 Agent，它可能已退出或正在重启。</p>
          </template>
          <template v-else>
            <LoaderCircle :size="22" class="spin muted" />
            <p class="hint">正在连接 Agent…</p>
          </template>
        </div>
        <AuthView v-else-if="!status.configured || !status.authenticated" :status="status" @done="refresh" />
        <Workbench v-else :status="status" :unreachable="unreachable" @refresh="refresh" />
      </NDialogProvider>
    </NMessageProvider>
  </NConfigProvider>
</template>

<style scoped>
.boot { height: 100%; display: flex; flex-direction: column; gap: 10px; align-items: center; justify-content: center; }
.boot p { margin: 0; }
</style>
