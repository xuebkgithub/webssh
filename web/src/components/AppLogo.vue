<script setup lang="ts">
withDefaults(defineProps<{ size?: number }>(), { size: 28 })
</script>

<template>
  <svg :width="size" :height="size" viewBox="0 0 64 64" aria-hidden="true">
    <defs>
      <linearGradient id="app-logo-g" x1="0" y1="0" x2="1" y2="1">
        <stop offset="0" stop-color="#3d9dff" />
        <stop offset="1" stop-color="#0064d2" />
      </linearGradient>
    </defs>
    <rect width="64" height="64" rx="15" fill="url(#app-logo-g)" />
    <path d="M18 23l11 9-11 9" fill="none" stroke="#fff" stroke-width="5" stroke-linecap="round" stroke-linejoin="round" />
    <path d="M34 42h13" fill="none" stroke="#fff" stroke-width="5" stroke-linecap="round" opacity=".85" />
  </svg>
</template>
