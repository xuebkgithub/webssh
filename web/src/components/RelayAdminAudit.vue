<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton } from 'naive-ui'
import { RotateCcw } from '@lucide/vue'
import { api, ApiError, type RelayAdminAudit } from '../api'
import { auditRows, errorView, listQuery, pageInfo } from '../relayAdminView'
import RelayAdminPager from './RelayAdminPager.vue'

// 操作记录：Relay 上最近的管理操作，从新到旧。"自报的邮箱"是请求自己写的，Relay 没有验证过。
const emit = defineEmits<{ problem: [err: unknown] }>()
const pageSize = 50
const page = ref(1)
const items = ref<RelayAdminAudit[]>([])
const total = ref(0)
const loaded = ref(false)
const loading = ref(false)
const error = ref('')
let seq = 0
async function load() {
  const mine = ++seq
  loading.value = true
  try {
    const r = await api.relayAdminAudit(listQuery({ page: page.value, pageSize }))
    if (mine !== seq) return
    items.value = r.items
    total.value = r.total
    error.value = ''
    loaded.value = true
    // 翻到后面之后记录少了（Relay 重启过）：回到最后一页。
    const pages = pageInfo(r.total, page.value, pageSize).pages
    if (page.value > pages) {
      page.value = pages
      return void load()
    }
  } catch (e) {
    if (mine !== seq) return
    const v = errorView(e as ApiError)
    if (v.toSetup || v.fatal) return emit('problem', e)
    error.value = v.text
    loaded.value = true
  } finally {
    if (mine === seq) loading.value = false
  }
}
onMounted(load)
onBeforeUnmount(() => seq++)
const rows = computed(() => auditRows(items.value))
const info = computed(() => pageInfo(total.value, page.value, pageSize))
function turn(step: number) {
  page.value += step
  void load()
}
</script>

<template>
  <div class="ra-page">
    <div class="ra-line">
      <span class="hint">Relay 保留最近 500 条。经这台 Agent 做的操作，它自己的连接日志里也有一份。</span>
      <span class="spacer" />
      <NButton size="tiny" :loading="loading" aria-label="刷新" @click="load"><template #icon><RotateCcw :size="13" /></template>刷新</NButton>
    </div>
    <p v-if="error" class="callout error" role="alert">{{ error }} <button type="button" class="link" @click="load">重试</button></p>
    <p v-if="!loaded" class="empty">正在读取…</p>
    <p v-else-if="!rows.length && !error" class="empty">还没有管理操作的记录。</p>
    <div v-else-if="rows.length" class="ra-scroll">
      <table>
        <thead>
          <tr><th>时间</th><th>操作</th><th>目标</th><th>结果</th><th>来源地址</th><th title="请求自己写的邮箱，Relay 没有验证过">邮箱（自报，未经验证）</th></tr>
        </thead>
        <tbody>
          <tr v-for="(r, i) in rows" :key="i">
            <td>{{ r.timeText }}</td>
            <td>{{ r.actionText }}</td>
            <td class="title clip" :title="r.targetText">{{ r.targetText }}</td>
            <td :class="r.ok ? 'ok' : 'bad'">{{ r.resultText }}</td>
            <td class="mono clip" :title="r.source">{{ r.source }}</td>
            <td class="clip" :title="r.claimedByText">{{ r.claimedByText }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <RelayAdminPager v-if="loaded && total > 0" :info="info" :busy="loading" @prev="turn(-1)" @next="turn(1)" />
  </div>
</template>
