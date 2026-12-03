<script setup lang="ts">
import { NTooltip } from 'naive-ui'

// 只有图标的按钮：悬停显示说明，说明同时作为无障碍名称。
defineProps<{ label: string; disabled?: boolean; small?: boolean; danger?: boolean; accent?: boolean }>()
defineEmits<{ click: [ev: MouseEvent] }>()
</script>

<template>
  <NTooltip :delay="500" :show-arrow="false">
    <template #trigger>
      <button
        type="button"
        class="icon-btn"
        :class="{ small, danger, accent }"
        :aria-label="label"
        :disabled="disabled"
        @click="$emit('click', $event)"
      >
        <slot />
      </button>
    </template>
    {{ label }}
  </NTooltip>
</template>
