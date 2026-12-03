import { createApp } from 'vue'
import '@xterm/xterm/css/xterm.css'
import './style.css'
import App from './App.vue'
import { installTheme } from './theme'

// 挂载前先把色板写到根元素上，避免首屏闪一下未着色的页面。
installTheme()
createApp(App).mount('#app')
