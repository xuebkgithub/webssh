import { describe, expect, it } from 'vitest'
import { exitAbnormal } from './exitState'

describe('会话结束后要不要自动重新连接', () => {
  it('正常退出：不重连', () => {
    expect(exitAbnormal({ code: 0 })).toBe(false)
    expect(exitAbnormal({ code: 1, error: '' })).toBe(false)
  })
  it('带错误的是连接中断：重连', () => {
    expect(exitAbnormal({ code: -1, error: '连接中断' })).toBe(true)
  })
  it('被有意关掉的（例如 Relay 的管理员断开了它）：有原因，但不重连', () => {
    expect(exitAbnormal({ code: -1, error: 'Relay 管理员断开了这个会话', final: true })).toBe(false)
  })
  it('旧版的 Agent 不带 final：和原来一样', () => {
    expect(exitAbnormal({ code: -1, error: '连接中断', final: undefined })).toBe(true)
  })
})
