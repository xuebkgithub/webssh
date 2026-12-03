import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// 开发时把接口转发给本机运行的 Agent。Agent 会校验 Origin 与 Host 一致，
// 所以转发时把 Origin 改写成 Agent 自己的地址。
const agent = process.env.WEBSSH_AGENT ?? 'http://127.0.0.1:8722'

export default defineConfig({
  plugins: [vue()],
  // public/.gitkeep 会被复制进 dist，保证没构建前端时 Go 的嵌入目录也存在。
  build: { outDir: 'dist', emptyOutDir: true, chunkSizeWarningLimit: 1000 },
  server: {
    proxy: {
      '/api': { target: agent, ws: true, changeOrigin: true, headers: { Origin: agent } },
    },
  },
})
