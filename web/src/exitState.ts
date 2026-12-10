// 终端和文件的数据流上，会话结束时 Agent 发来的消息。
export interface ExitMessage {
  code?: number
  // 有 error 的不是远端正常退出。
  error?: string
  // final 为真：会话是被有意关掉的（例如 Relay 的管理员断开了它），error 是原因，不是连接中断。
  final?: boolean
}

// 会话是不是因为连接中断而结束的。是的话上层会自动重新连接；被有意关掉的不能替用户再连回去。
export function exitAbnormal(msg: ExitMessage) {
  return !!msg.error && !msg.final
}
