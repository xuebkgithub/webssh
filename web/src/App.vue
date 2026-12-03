<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { api, type Status } from './api'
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
  <div v-if="!status" class="boot">
    <p v-if="unreachable" class="error">连不上 Agent，它可能已退出或正在重启。</p>
    <p v-else class="hint">正在连接 Agent…</p>
  </div>
  <AuthView v-else-if="!status.configured || !status.authenticated" :status="status" @done="refresh" />
  <Workbench v-else :status="status" :unreachable="unreachable" @refresh="refresh" />
</template>

<style scoped>
.boot { height: 100%; display: flex; align-items: center; justify-content: center; }
</style>
