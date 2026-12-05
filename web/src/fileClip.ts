import { ref } from 'vue'

// 文件面板之间共用的"剪贴板"：在一个面板里复制，可以到任何一个面板里粘贴，包括
// 另一台机器的面板——那就是跨机器传输，数据由 Agent 直接搬，不经过浏览器。
export interface FileClip {
  // 来源在哪：'local' 是 Agent 所在机器的磁盘，'asset:<ID>' 是一条资产。
  from: string
  fromName: string
  paths: string[]
}

export const fileClip = ref<FileClip | null>(null)

// 正在拖着的那一批文件（面板之间拖放）。拖放过程中浏览器不让读数据，所以放在这里。
export const fileDrag: { current: FileClip | null } = { current: null }
export const DRAG_TYPE = 'application/x-webssh-files'
