import { describe, expect, it } from 'vitest'
import type { ForwardInfo } from './api'
import { forwardRows, stopConfirm } from './forwardsView'

function fwd(over: Partial<ForwardInfo>): ForwardInfo {
  return {
    id: 'f1',
    name: '内网库',
    kind: 'tcp',
    target: 'db:5432',
    exitNode: 'n-exit',
    exitName: '机房',
    state: 'stopped',
    listener: true,
    auto: false,
    port: 5432,
    lan: false,
    conns: 0,
    total: 0,
    bytesUp: 0,
    bytesDown: 0,
    ready: false,
    ...over,
  }
}
const onAgent = { onAgentMachine: true }
const offAgent = { onAgentMachine: false }

describe('forwardRows', () => {
  it('空列表得到空数组', () => {
    expect(forwardRows([], onAgent)).toEqual([])
  })

  it('监听中的排在前面，其后是出错的，最后是未运行的', () => {
    const rows = forwardRows(
      [
        fwd({ id: 'a', name: '代理', state: 'stopped' }),
        fwd({ id: 'b', name: '监控', state: 'error', error: '端口被占用' }),
        fwd({ id: 'c', name: '内网库', state: 'listening', listen: '127.0.0.1:5432' }),
      ],
      onAgent,
    )
    expect(rows.map((r) => r.id)).toEqual(['c', 'b', 'a'])
  })

  it('同一状态内按名称排', () => {
    const rows = forwardRows([fwd({ id: 'a', name: 'web' }), fwd({ id: 'b', name: 'api' })], onAgent)
    expect(rows.map((r) => r.name)).toEqual(['api', 'web'])
  })

  it('SOCKS5 的目标显示为 SOCKS5', () => {
    const [r] = forwardRows([fwd({ kind: 'socks5', target: undefined })], onAgent)
    expect(r.targetText).toBe('SOCKS5')
    expect(r.kindText).toBe('SOCKS5')
  })

  it('TCP 的目标是它的地址', () => {
    const [r] = forwardRows([fwd({})], onAgent)
    expect(r.targetText).toBe('db:5432')
    expect(r.kindText).toBe('TCP')
  })

  it('监听中的用实际的监听地址，其余只有端口', () => {
    const [on] = forwardRows([fwd({ state: 'listening', listen: '0.0.0.0:5432', lan: true })], onAgent)
    expect(on.listenText).toBe('0.0.0.0:5432')
    const [off] = forwardRows([fwd({ state: 'stopped' })], onAgent)
    expect(off.listenText).toBe(':5432')
  })

  it('状态文字', () => {
    const text = (state: ForwardInfo['state']) => forwardRows([fwd({ state })], onAgent)[0].stateText
    expect(text('listening')).toBe('监听中')
    expect(text('error')).toBe('没能启动')
    expect(text('stopped')).toBe('未运行')
  })

  it('没能启动的带原因', () => {
    const [r] = forwardRows([fwd({ state: 'error', error: '本机的端口 9090 已经被别的程序占用，换一个端口再试' })], onAgent)
    expect(r.note).toBe('本机的端口 9090 已经被别的程序占用，换一个端口再试')
  })

  it('监听中而最近有连接失败的带那次失败的原因', () => {
    const [r] = forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432', lastError: '出口节点连不上目标（连接被拒绝或不可达）' })], onAgent)
    expect(r.note).toBe('最近一次失败：出口节点连不上目标（连接被拒绝或不可达）')
  })

  it('一切正常时没有备注', () => {
    const [r] = forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432' })], onAgent)
    expect(r.note).toBe('')
  })

  it('到出口节点的路径', () => {
    const via = (v?: string) => forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432', via: v })], onAgent)[0].viaText
    expect(via('local')).toBe('本机直连')
    expect(via('relay')).toBe('Relay')
    expect(via('p2p')).toBe('P2P')
    expect(via('derp:tok')).toBe('DERP(tok)')
    expect(via(undefined)).toBe('')
  })

  it('出口节点显示名称，没有名称时显示节点 ID', () => {
    expect(forwardRows([fwd({})], onAgent)[0].exitText).toBe('机房')
    expect(forwardRows([fwd({ exitName: undefined })], onAgent)[0].exitText).toBe('n-exit')
  })

  it('网页类的转发监听中、浏览器在 Agent 那台机器上时能打开', () => {
    const [r] = forwardRows([fwd({ web: 'http', state: 'listening', listen: '127.0.0.1:8080' })], onAgent)
    expect(r.canOpen).toBe(true)
  })

  it('浏览器不在 Agent 那台机器上、转发又没开给局域网时不能打开', () => {
    const [r] = forwardRows([fwd({ web: 'http', state: 'listening', listen: '127.0.0.1:8080' })], offAgent)
    expect(r.canOpen).toBe(false)
  })

  it('开给局域网的网页转发在别的设备上也能打开', () => {
    const [r] = forwardRows([fwd({ web: 'http', state: 'listening', listen: '0.0.0.0:8080', lan: true })], offAgent)
    expect(r.canOpen).toBe(true)
  })

  it('不是网页、或者没在监听的不能打开', () => {
    expect(forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432' })], onAgent)[0].canOpen).toBe(false)
    expect(forwardRows([fwd({ web: 'http', state: 'stopped' })], onAgent)[0].canOpen).toBe(false)
  })

  it('只有监听中的能复制本机地址', () => {
    expect(forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432' })], onAgent)[0].canCopy).toBe(true)
    expect(forwardRows([fwd({ state: 'stopped' })], onAgent)[0].canCopy).toBe(false)
    expect(forwardRows([fwd({ state: 'error', error: 'x' })], onAgent)[0].canCopy).toBe(false)
  })

  it('带上连接数和流量', () => {
    const [r] = forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432', conns: 2, total: 17, bytesUp: 2048, bytesDown: 5 * 1024 * 1024, since: '2026-12-09T08:00:00Z' })], onAgent)
    expect(r.conns).toBe(2)
    expect(r.total).toBe(17)
    expect(r.trafficText).toBe('↑ 2.0 KB ↓ 5.0 MB')
    expect(r.since).toBe('2026-12-09T08:00:00Z')
  })
})

describe('stopConfirm', () => {
  it('没有连接时不用确认', () => {
    expect(stopConfirm(fwd({ state: 'listening', conns: 0, auto: true }))).toBeNull()
  })

  it('有连接时写明会断开几个', () => {
    const text = stopConfirm(fwd({ state: 'listening', conns: 2 }))
    expect(text).toContain('2 个连接')
  })

  it('设了自动启动的多一句', () => {
    expect(stopConfirm(fwd({ state: 'listening', conns: 2, auto: true }))).toContain('下次解锁之前不会自己再启动')
  })

  it('没设自动启动的没有那一句', () => {
    expect(stopConfirm(fwd({ state: 'listening', conns: 2, auto: false }))).not.toContain('自己再启动')
  })
})
