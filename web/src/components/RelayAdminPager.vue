<script setup lang="ts">
import { NButton } from 'naive-ui'
import type { PageInfo } from '../relayAdminView'

// 列表下面的翻页：上一页、下一页，和"第 a 到 b 个，共 n 个"。
defineProps<{ info: PageInfo; busy?: boolean }>()
const emit = defineEmits<{ prev: []; next: [] }>()
</script>

<template>
  <div class="ra-pager">
    <span class="hint">{{ info.text }}</span>
    <span class="spacer" />
    <NButton size="tiny" :disabled="busy || !info.hasPrev" @click="emit('prev')">上一页</NButton>
    <NButton size="tiny" :disabled="busy || !info.hasNext" @click="emit('next')">下一页</NButton>
  </div>
</template>
