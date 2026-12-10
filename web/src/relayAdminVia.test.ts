import { describe, expect, it } from 'vitest'
import type { RelayAdminConfig } from './api'
import { disableConfirm, kickConfirm } from './relayAdminView'
import { canSaveSetup, minTokenLength, needsSetup, ownLinkNodes, setupReason, tokenNeeded, viaChoice, viaErrorView } from './relayAdminVia'

const unsaved: RelayAdminConfig = { via: 'node', node: '', addr: '', tokenSet: false }
const nodeSaved: RelayAdminConfig = { via: 'node', node: 'n-relayhost01', addr: '127.0.0.1:8081', tokenSet: true }
const relaySaved: RelayAdminConfig = { via: 'relay', node: 'n-relayhost01', addr: '127.0.0.1:8081', tokenSet: true, relayChanged: false }
const WSS = 'wss://relay.example.com'
const WS = 'ws://192.0.2.10:8080'

describe('管理窗口的连接方式', () => {
  it('默认的连接方式：wss 地址、没有保存过时选经 Relay 地址', () => {
    expect(viaChoice(WSS, unsaved)).toEqual({ via: 'relay', relayAllowed: true, relayNote: '' })
    expect(viaChoice(WSS, null).via).toBe('relay')
    expect(viaChoice('WSS://Relay.example.com', unsaved).via).toBe('relay')
  })
  it('ws 地址时不能选，并说明要先给 Relay 开 TLS（『管理窗口的入口与设置』的"第一次打开"）', () => {
    const c = viaChoice(WS, unsaved)
    expect(c.via).toBe('node')
    expect(c.relayAllowed).toBe(false)
    expect(c.relayNote).toContain('TLS')
    expect(viaChoice('', unsaved).relayAllowed).toBe(false)
    expect(viaChoice('', unsaved).relayNote).toContain('Relay 地址')
  })
  it('保存过的设置沿用它的方式', () => {
    expect(viaChoice(WSS, nodeSaved).via).toBe('node')
    expect(viaChoice(WSS, relaySaved).via).toBe('relay')
    // 节点和地址填过、令牌退出登录了，也算保存过。
    expect(viaChoice(WSS, { ...nodeSaved, tokenSet: false }).via).toBe('node')
    // 经 Relay 地址保存过，后来 Relay 地址成了 ws://：只能经出口节点。
    expect(viaChoice(WS, relaySaved).via).toBe('node')
  })
  it('经 Relay 地址时令牌至少 32 个字符，经出口节点时 16 个', () => {
    expect(minTokenLength('relay')).toBe(32)
    expect(minTokenLength('node')).toBe(16)
  })
})

describe('管理窗口的入口与设置', () => {
  it('没有设置好时显示表单', () => {
    expect(needsSetup(unsaved)).toBe(true)
    expect(needsSetup(nodeSaved)).toBe(false)
    expect(needsSetup(relaySaved)).toBe(false)
    expect(needsSetup({ ...relaySaved, tokenSet: false })).toBe(true)
    expect(needsSetup(null)).toBe(true)
  })
  it('Relay 地址变了之后：回到表单，说明要重新填写管理令牌', () => {
    const c = { ...relaySaved, relayChanged: true }
    expect(needsSetup(c)).toBe(true)
    expect(setupReason(c)).toMatch(/Relay 地址或证书.*变了.*重新填写管理令牌/)
    expect(tokenNeeded(c, 'relay', '', '', false)).toBe(true)
    expect(setupReason(relaySaved)).toBe('')
    expect(setupReason(nodeSaved)).toBe('')
  })
  it('换了连接方式、节点或地址要重新填写令牌；被拒绝过也要', () => {
    expect(tokenNeeded(nodeSaved, 'node', 'n-relayhost01', '127.0.0.1:8081', false)).toBe(false)
    expect(tokenNeeded(nodeSaved, 'node', 'n-laptop00001', '127.0.0.1:8081', false)).toBe(true)
    expect(tokenNeeded(nodeSaved, 'node', 'n-relayhost01', '127.0.0.1:9999', false)).toBe(true)
    expect(tokenNeeded(nodeSaved, 'relay', '', '', false)).toBe(true)
    expect(tokenNeeded(relaySaved, 'relay', '', '', false)).toBe(false)
    expect(tokenNeeded(relaySaved, 'node', 'n-relayhost01', '127.0.0.1:8081', false)).toBe(true)
    expect(tokenNeeded(relaySaved, 'relay', '', '', true)).toBe(true)
    expect(tokenNeeded(unsaved, 'relay', '', '', false)).toBe(true)
  })
  it('经 Relay 地址时只要令牌；经出口节点时要节点、地址和令牌', () => {
    const tok32 = 'x'.repeat(32)
    expect(canSaveSetup({ via: 'relay', node: '', addr: '', token: tok32, needToken: true, relayAllowed: true })).toBe(true)
    expect(canSaveSetup({ via: 'relay', node: '', addr: '', token: 'x'.repeat(31), needToken: true, relayAllowed: true })).toBe(false)
    expect(canSaveSetup({ via: 'relay', node: '', addr: '', token: tok32, needToken: true, relayAllowed: false })).toBe(false)
    expect(canSaveSetup({ via: 'relay', node: '', addr: '', token: '', needToken: false, relayAllowed: true })).toBe(true)
    expect(canSaveSetup({ via: 'node', node: 'n-a', addr: '127.0.0.1:8081', token: 'x'.repeat(16), needToken: true, relayAllowed: false })).toBe(true)
    expect(canSaveSetup({ via: 'node', node: '', addr: '127.0.0.1:8081', token: 'x'.repeat(16), needToken: true, relayAllowed: false })).toBe(false)
    expect(canSaveSetup({ via: 'node', node: 'n-a', addr: '', token: 'x'.repeat(16), needToken: true, relayAllowed: false })).toBe(false)
  })
})

describe('经 Relay 地址时的错误', () => {
  it('Relay 没有开：说明 admin_on_relay_port，给出改用经出口节点的入口', () => {
    const v = viaErrorView({ code: 'RELAY_ADMIN_NOT_ENABLED', message: 'x' }, 'relay')
    expect(v?.text).toContain('admin_on_relay_port')
    expect(v?.useNode).toBe(true)
    expect(v?.toSetup).toBe(true)
  })
  it('证书错误码各有说明', () => {
    expect(viaErrorView({ code: 'RELAY_CERT_MISMATCH' }, 'relay')?.text).toContain('指纹')
    expect(viaErrorView({ code: 'RELAY_CERT_UNTRUSTED' }, 'relay')?.text).toContain('不受系统信任')
  })
  it('地址或指纹变了：回到表单', () => {
    const v = viaErrorView({ code: 'RELAY_ADMIN_NOT_CONFIGURED', data: { reason: 'relay_changed' } }, 'relay')
    expect(v?.toSetup).toBe(true)
    expect(v?.text).toMatch(/重新填写管理令牌/)
  })
  it('经 Relay 地址时连不上，不说"节点在线"', () => {
    const v = viaErrorView({ code: 'RELAY_ADMIN_UNREACHABLE', message: '连不上 Relay 的管理端口：Relay 地址有应答（HTTP 403）' }, 'relay')
    expect(v?.text).not.toContain('节点')
    expect(v?.text).toContain('HTTP 403')
  })
  it('经出口节点时交给原来的说明', () => {
    expect(viaErrorView({ code: 'RELAY_ADMIN_UNREACHABLE' }, 'node')).toBeNull()
    expect(viaErrorView({ code: 'NODE_OFFLINE' }, 'relay')).toBeNull()
  })
})

describe('管理操作的确认与结果', () => {
  const u = { label: 'admin@example.com', nodes: 1, relays: 0, shared: false }
  it('停用管理连接自己用的用户：经出口节点时有特别提示', () => {
    const own = ownLinkNodes(nodeSaved, 'n-self0000001')
    expect(own).toEqual(['n-relayhost01', 'n-self0000001'])
    const ownLink = ['n-self0000001'].some((id) => own.includes(id))
    expect(disableConfirm(u, false, ownLink).content).toContain('webssh-relay user enable')
  })
  it('经 Relay 地址时没有特别提示', () => {
    const own = ownLinkNodes(relaySaved, 'n-self0000001')
    expect(own).toEqual([])
    const ownLink = ['n-self0000001'].some((id) => own.includes(id))
    expect(disableConfirm(u, false, ownLink).content).not.toContain('这个窗口')
    expect(kickConfirm(u, ownLink).content).not.toContain('这个窗口')
  })
})

describe('窗口各页的出错说明跟着连接方式', () => {
  it('经 Relay 地址时 errorView 用这里的说法，并且停止轮询', async () => {
    const { errorView, isFinalCode } = await import('./relayAdminView')
    const { setActiveVia } = await import('./relayAdminVia')
    setActiveVia('relay')
    try {
      const v = errorView({ code: 'RELAY_ADMIN_NOT_ENABLED', message: 'x' })
      expect(v.toSetup).toBe(true)
      expect(v.useNode).toBe(true)
      expect(errorView({ code: 'RELAY_ADMIN_UNREACHABLE', message: '连不上 Relay 的管理端口：超时' }).text).not.toContain('节点')
      expect(errorView({ code: 'RELAY_ADMIN_NOT_CONFIGURED', data: { reason: 'relay_changed' } }).text).toContain('重新填写管理令牌')
      for (const c of ['RELAY_ADMIN_NOT_ENABLED', 'RELAY_CERT_MISMATCH', 'RELAY_CERT_UNTRUSTED']) expect(isFinalCode(c)).toBe(true)
    } finally {
      setActiveVia('node')
    }
    expect(errorView({ code: 'RELAY_ADMIN_UNREACHABLE', message: '连不上 Relay 的管理端口：超时' }, '甲').text).toContain('"甲"在线')
  })
})
