import { describe, expect, it, vi } from 'vitest'
import type { ForwardInfo } from './api'
import { forwardRows, pollForwards, remoteStartConfirm, remoteStopConfirm, stopConfirm } from './forwardsView'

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

describe('另一台 Agent 的转发', () => {
  it('不能复制本机地址，也不能在浏览器打开：那是对方机器上的地址', () => {
    const [r] = forwardRows([fwd({ web: 'http', state: 'listening', listen: '0.0.0.0:8080', lan: true })], { onAgentMachine: true, remote: true })
    expect(r.canCopy).toBe(false)
    expect(r.canOpen).toBe(false)
  })

  it('其余内容和本机的一样', () => {
    const [r] = forwardRows([fwd({ state: 'listening', listen: '127.0.0.1:5432', conns: 2, total: 9 })], { onAgentMachine: false, remote: true })
    expect(r.listenText).toBe('127.0.0.1:5432')
    expect(r.conns).toBe(2)
    expect(r.stateText).toBe('监听中')
  })
})

describe('remoteStopConfirm', () => {
  it('总是要确认，写明是哪一台 Agent', () => {
    const text = remoteStopConfirm(fwd({ state: 'listening', conns: 0 }), '办公室')
    expect(text).toContain('办公室')
  })

  it('有连接时写明会断开几个', () => {
    expect(remoteStopConfirm(fwd({ state: 'listening', conns: 3 }), '办公室')).toContain('3 个连接')
  })

  it('没有连接时不提连接', () => {
    expect(remoteStopConfirm(fwd({ state: 'listening', conns: 0 }), '办公室')).not.toContain('个连接')
  })

  it('设了自动启动的写明那台机器下次解锁之前不会自己再启动', () => {
    expect(remoteStopConfirm(fwd({ state: 'listening', auto: true }), '办公室')).toContain('那台机器的保险库下次解锁之前不会自己再启动')
    expect(remoteStopConfirm(fwd({ state: 'listening', auto: false }), '办公室')).not.toContain('自己再启动')
  })
})

describe('remoteStartConfirm', () => {
  it('在那台机器上开给局域网的要确认，写明会在它所在的网络上开放端口', () => {
    const text = remoteStartConfirm(fwd({ lan: true, port: 8080 }), '办公室')
    expect(text).toContain('办公室')
    expect(text).toContain('所在的网络上开放端口')
    expect(text).toContain('8080')
  })

  it('只绑那台机器自己的不用确认', () => {
    expect(remoteStartConfirm(fwd({ lan: false }), '办公室')).toBeNull()
  })
})

describe('pollForwards', () => {
  const tick = async (ms: number) => {
    await vi.advanceTimersByTimeAsync(ms)
  }
  const apiError = (code: string) => Object.assign(new Error(code), { code })

  it('马上取一次，之后每 3 秒取一次，停止后不再取', async () => {
    vi.useFakeTimers()
    let calls = 0
    const seen: number[] = []
    const poll = pollForwards(async () => ++calls, { onData: (n) => seen.push(n), onError: () => {} })
    await tick(0)
    expect(seen).toEqual([1])
    await tick(3000)
    await tick(3000)
    expect(seen).toEqual([1, 2, 3])
    poll.stop()
    await tick(9000)
    expect(calls).toBe(3)
    vi.useRealTimers()
  })

  it('对方不允许时不再取', async () => {
    vi.useFakeTimers()
    let calls = 0
    const errors: string[] = []
    pollForwards(
      async () => {
        calls += 1
        throw apiError('PEER_FORWARDS_DISABLED')
      },
      { onData: () => {}, onError: (e) => errors.push((e as { code: string }).code) },
    )
    await tick(0)
    await tick(9000)
    expect(calls).toBe(1)
    expect(errors).toEqual(['PEER_FORWARDS_DISABLED'])
    vi.useRealTimers()
  })

  it('对方版本不支持时不再取', async () => {
    vi.useFakeTimers()
    let calls = 0
    pollForwards(
      async () => {
        calls += 1
        throw apiError('PEER_FORWARDS_UNSUPPORTED')
      },
      { onData: () => {}, onError: () => {} },
    )
    await tick(0)
    await tick(9000)
    expect(calls).toBe(1)
    vi.useRealTimers()
  })

  it('别的错误（比如一时连不上）下一轮照常再取', async () => {
    vi.useFakeTimers()
    let calls = 0
    const seen: number[] = []
    pollForwards(
      async () => {
        calls += 1
        if (calls === 1) throw apiError('NODE_OFFLINE')
        return calls
      },
      { onData: (n) => seen.push(n), onError: () => {} },
    )
    await tick(0)
    await tick(3000)
    expect(seen).toEqual([2])
    vi.useRealTimers()
  })

  it('停止之后才回来的结果不交出去', async () => {
    vi.useFakeTimers()
    const seen: number[] = []
    let release: (n: number) => void = () => {}
    const poll = pollForwards(() => new Promise<number>((r) => (release = r)), { onData: (n) => seen.push(n), onError: () => {} })
    await tick(0)
    poll.stop()
    release(1)
    await tick(0)
    expect(seen).toEqual([])
    vi.useRealTimers()
  })

  it('上一次还没回来时不再发新的', async () => {
    vi.useFakeTimers()
    let calls = 0
    let release: (n: number) => void = () => {}
    const poll = pollForwards(
      () => {
        calls += 1
        return new Promise<number>((r) => (release = r))
      },
      { onData: () => {}, onError: () => {} },
    )
    await tick(0)
    await tick(9000)
    expect(calls).toBe(1)
    release(1)
    await tick(3000)
    expect(calls).toBe(2)
    poll.stop()
    vi.useRealTimers()
  })

  it('refresh 赶上一次还没回来的请求时，等它回来再取一次最新的，旧结果不盖掉新结果', async () => {
    vi.useFakeTimers()
    const pending: ((n: number) => void)[] = []
    const seen: number[] = []
    const poll = pollForwards(() => new Promise<number>((r) => pending.push(r)), { onData: (n) => seen.push(n), onError: () => {} })
    await tick(0)
    expect(pending.length).toBe(1)
    const refreshed = poll.refresh()
    // 操作之前发出去的那一次回来了：它是旧的，不交出去。
    pending[0](1)
    await tick(0)
    expect(seen).toEqual([])
    expect(pending.length).toBe(2)
    pending[1](2)
    await refreshed
    expect(seen).toEqual([2])
    poll.stop()
    vi.useRealTimers()
  })

  it('本机自己的登录失效或保险库锁了时不再取', async () => {
    for (const code of ['UNAUTHORIZED', 'VAULT_LOCKED']) {
      vi.useFakeTimers()
      let calls = 0
      const finals: boolean[] = []
      pollForwards(
        async () => {
          calls += 1
          throw apiError(code)
        },
        { onData: () => {}, onError: (_e, final) => finals.push(final) },
      )
      await tick(0)
      await tick(9000)
      expect(calls).toBe(1)
      expect(finals).toEqual([true])
      vi.useRealTimers()
    }
  })

  it('一时的错误告诉调用方它不是最终的', async () => {
    vi.useFakeTimers()
    const finals: boolean[] = []
    const poll = pollForwards(
      async () => {
        throw apiError('NODE_OFFLINE')
      },
      { onData: () => {}, onError: (_e, final) => finals.push(final) },
    )
    await tick(0)
    expect(finals).toEqual([false])
    poll.stop()
    vi.useRealTimers()
  })

  it('refresh 立刻再取一次', async () => {
    vi.useFakeTimers()
    let calls = 0
    const poll = pollForwards(async () => ++calls, { onData: () => {}, onError: () => {} })
    await tick(0)
    await poll.refresh()
    expect(calls).toBe(2)
    poll.stop()
    vi.useRealTimers()
  })
})
