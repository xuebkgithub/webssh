import { afterEach, describe, expect, it, vi } from 'vitest'
import type { RelayAdminAudit, RelayAdminOverview, RelayAdminRelay, RelayAdminUser } from './api'
import {
  auditRows,
  cleanText,
  closeRelayConfirm,
  cpuPercent,
  disableConfirm,
  errorView,
  fmtAgo,
  fmtDuration,
  kickConfirm,
  listQuery,
  opFailedText,
  opResultText,
  overviewCards,
  pageInfo,
  poll,
  relayRows,
  sharedTokenWarning,
  tokenRequired,
  userRows,
} from './relayAdminView'

function user(over: Partial<RelayAdminUser>): RelayAdminUser {
  return {
    email: 'alice@example.com',
    disabled: false,
    created: '2026-12-01T00:00:00Z',
    note: '',
    online: false,
    nodes: 0,
    relays: 0,
    bytesUp: 0,
    bytesDown: 0,
    firstSeen: null,
    lastSeen: null,
    ...over,
  }
}

function relay(over: Partial<RelayAdminRelay>): RelayAdminRelay {
  return {
    id: '0123456789abcdef',
    kind: 'tunnel',
    user: 'alice@example.com',
    node: 'n-aaaa1111',
    source: '203.0.113.7',
    state: 'active',
    since: '2026-12-10T10:00:00Z',
    lastActive: '2026-12-10T10:05:00Z',
    bytesUp: 0,
    bytesDown: 0,
    ...over,
  }
}

function overview(over: Partial<RelayAdminOverview>): RelayAdminOverview {
  return {
    version: '0.9.11',
    latest: '',
    started: '2026-12-10T08:00:00Z',
    uptimeSeconds: 7200,
    users: { total: 3, online: 1, disabled: 1 },
    nodesOnline: 1,
    relays: { active: 1, pairing: 0, max: 64 },
    vault: { mode: '', active: 0, max: 16 },
    traffic: { bytesUp: 1572864, bytesDown: 300 },
    sharedToken: true,
    resources: { goroutines: 12, heapBytes: 4 * 1024 * 1024, sysBytes: 16 * 1024 * 1024, cpuSeconds: 1.5 },
    ...over,
  }
}

describe('格式化', () => {
  it('时长', () => {
    expect(fmtDuration(0)).toBe('0 秒')
    expect(fmtDuration(45)).toBe('45 秒')
    expect(fmtDuration(60)).toBe('1 分钟')
    expect(fmtDuration(59 * 60 + 59)).toBe('59 分钟')
    expect(fmtDuration(7200)).toBe('2 小时')
    expect(fmtDuration(7200 + 5 * 60)).toBe('2 小时 5 分钟')
    expect(fmtDuration(3 * 86400 + 4 * 3600 + 120)).toBe('3 天 4 小时')
    expect(fmtDuration(-5)).toBe('0 秒')
  })

  it('相对时间', () => {
    const now = Date.parse('2026-12-10T12:00:00Z')
    expect(fmtAgo(null, now)).toBe('从未')
    expect(fmtAgo('', now)).toBe('从未')
    expect(fmtAgo('不是时间', now)).toBe('从未')
    expect(fmtAgo('2026-12-10T11:59:50Z', now)).toBe('刚刚')
    expect(fmtAgo('2026-12-10T11:55:00Z', now)).toBe('5 分钟前')
    expect(fmtAgo('2026-12-10T09:00:00Z', now)).toBe('3 小时前')
    expect(fmtAgo('2026-12-07T12:00:00Z', now)).toBe('3 天前')
    // 两台机器的钟差一点：未来的时间也是"刚刚"。
    expect(fmtAgo('2026-12-10T12:00:03Z', now)).toBe('刚刚')
  })
})

describe('概览', () => {
  it('CPU 占用率要两次读数', () => {
    const a = { cpuSeconds: 10, at: 1000 }
    expect(cpuPercent(undefined, a)).toBeNull()
    expect(cpuPercent(a, { cpuSeconds: 10.5, at: 6000 })).toBeCloseTo(10)
    // 这个系统上取不到 CPU 时间。
    expect(cpuPercent({ at: 1000 }, { at: 6000 })).toBeNull()
    expect(cpuPercent(a, { at: 6000 })).toBeNull()
    // Relay 重启过：CPU 时间变小了，这一次不算。
    expect(cpuPercent(a, { cpuSeconds: 0.2, at: 6000 })).toBeNull()
    // 两次读数是同一时刻。
    expect(cpuPercent(a, { cpuSeconds: 11, at: 1000 })).toBeNull()
  })

  it('卡片上的数字和文字', () => {
    const cards = overviewCards(overview({}), null)
    const by = (id: string) => cards.find((c) => c.id === id)!
    expect(by('users').value).toBe('3')
    expect(by('users').sub).toBe('在线 1 · 停用 1')
    expect(by('nodes').value).toBe('1')
    expect(by('relays').value).toBe('1')
    expect(by('relays').sub).toBe('配对中 0 · 上限 64')
    expect(by('vault').value).toBe('没有开启')
    expect(by('up').value).toBe('1.5 MB')
    expect(by('down').value).toBe('300 B')
    expect(by('uptime').value).toBe('2 小时')
    expect(by('uptime').sub).toBe('版本 0.9.11')
    expect(by('memory').value).toBe('4.0 MB')
    expect(by('memory').sub).toBe('向系统申请 16.0 MB · 12 个协程')
    // 第一次读数时 CPU 是空缺，不是 0。
    expect(by('cpu').value).toBe('—')
    expect(overviewCards(overview({}), 9.96).find((c) => c.id === 'cpu')!.value).toBe('10.0%')
  })

  it('保险库中转和新版本', () => {
    const cards = overviewCards(overview({ vault: { mode: 'pipe', active: 2, max: 16 }, latest: '0.9.12' }), null)
    expect(cards.find((c) => c.id === 'vault')!.value).toBe('2')
    expect(cards.find((c) => c.id === 'vault')!.sub).toBe('盲管道 · 上限 16')
    expect(cards.find((c) => c.id === 'uptime')!.sub).toBe('版本 0.9.11（有新版本 0.9.12）')
    expect(overviewCards(overview({ vault: { mode: 'http', active: 0, max: 8 } }), null).find((c) => c.id === 'vault')!.sub).toBe('反向代理 · 上限 8')
  })

  it('共享令牌的提示：有用户并且共享令牌还接受', () => {
    expect(sharedTokenWarning(overview({}))).toBe(true)
    expect(sharedTokenWarning(overview({ sharedToken: false }))).toBe(false)
    expect(sharedTokenWarning(overview({ users: { total: 0, online: 0, disabled: 0 } }))).toBe(false)
  })
})

describe('用户行', () => {
  const now = Date.parse('2026-12-10T12:00:00Z')
  it('状态和各行的操作', () => {
    const rows = userRows(
      [
        user({ email: 'alice@example.com', online: true, nodes: 2, relays: 3, bytesUp: 2048, lastSeen: '2026-12-10T12:00:00Z' }),
        user({ email: 'bob@example.com', lastSeen: '2026-12-10T09:00:00Z', note: '办公室' }),
        user({ email: 'carol@example.com', disabled: true }),
        user({ email: '', shared: true, created: null, online: true, nodes: 1 }),
      ],
      now,
    )
    expect(rows.map((r) => r.stateText)).toEqual(['在线', '离线', '停用', '在线'])
    expect(rows.map((r) => r.state)).toEqual(['online', 'offline', 'disabled', 'online'])
    expect(rows[0].actions).toEqual(['kick', 'disable'])
    expect(rows[1].actions).toEqual(['kick', 'disable'])
    expect(rows[2].actions).toEqual(['kick', 'enable'])
    // "共享令牌"一组不是用户：只有断开。
    expect(rows[3].actions).toEqual(['kick'])
    expect(rows[3].label).toBe('共享令牌')
    expect(rows[3].target).toBe('shared')
    expect(rows[3].shared).toBe(true)
    expect(rows[0].target).toBe('alice@example.com')
    expect(rows[0].upText).toBe('2.0 KB')
    expect(rows[0].lastSeenText).toBe('刚刚')
    expect(rows[1].lastSeenText).toBe('3 小时前')
    expect(rows[2].lastSeenText).toBe('从未')
    expect(rows[1].note).toBe('办公室')
  })

  it('停用的用户即使还显示在线，状态也是停用', () => {
    expect(userRows([user({ disabled: true, online: true })], now)[0].stateText).toBe('停用')
  })
})

describe('中转行', () => {
  it('种类、状态和"共享令牌"', () => {
    const rows = relayRows(
      [
        relay({ bytesUp: 1572864 }),
        relay({ id: 'b', kind: 'vault', user: '', node: '', state: 'pairing' }),
      ],
      Date.parse('2026-12-10T10:05:30Z'),
    )
    expect(rows[0]).toMatchObject({ kindText: '隧道', userText: 'alice@example.com', nodeText: 'n-aaaa1111', stateText: '已连接', upText: '1.5 MB', lastActiveText: '刚刚' })
    expect(rows[1]).toMatchObject({ kindText: '保险库', userText: '共享令牌', nodeText: '—', stateText: '配对中' })
  })
})

describe('操作记录行', () => {
  it('操作、结果和目标写成给人看的文字', () => {
    const items: RelayAdminAudit[] = [
      { time: '2026-12-10T10:00:00Z', action: 'user.disable', target: 'alice@example.com', result: 'ok', source: '127.0.0.1', claimedBy: 'admin@example.com' },
      { time: '2026-12-10T09:00:00Z', action: 'relay.close', target: 'ffffffffffffffff', result: 'not_found', source: '127.0.0.1', claimedBy: '' },
      { time: '2026-12-10T08:00:00Z', action: 'user.kick', target: 'shared', result: 'ok', source: '10.0.0.2', claimedBy: '' },
      { time: '2026-12-10T07:00:00Z', action: 'user.enable', target: '<invalid>', result: 'bad_request', source: '10.0.0.2', claimedBy: '' },
      { time: '2026-12-10T06:00:00Z', action: 'something.new', target: 'x', result: 'weird', source: '', claimedBy: '' },
    ]
    const rows = auditRows(items)
    expect(rows.map((r) => r.actionText)).toEqual(['停用用户', '关闭中转', '断开连接', '启用用户', 'something.new'])
    expect(rows.map((r) => r.resultText)).toEqual(['成功', '目标不存在', '成功', '请求无效', 'weird'])
    expect(rows.map((r) => r.ok)).toEqual([true, false, true, false, false])
    expect(rows.map((r) => r.targetText)).toEqual(['alice@example.com', 'ffffffffffffffff', '共享令牌', '（写法不对的目标）', 'x'])
    expect(rows[0].claimedByText).toBe('admin@example.com')
    expect(rows[1].claimedByText).toBe('—')
  })
})

describe('查询参数和分页', () => {
  it('搜索、筛选、页码', () => {
    expect(listQuery({ page: 1, pageSize: 50 })).toBe('?offset=0&limit=50')
    expect(listQuery({ q: ' ali ', state: 'online', page: 1, pageSize: 50 })).toBe('?q=ali&state=online&offset=0&limit=50')
    // 第 3 页、每页 50 个：从第 101 个开始。
    expect(listQuery({ page: 3, pageSize: 50 })).toBe('?offset=100&limit=50')
    expect(listQuery({ q: 'a&b=c d', page: 1, pageSize: 10 })).toBe('?q=a%26b%3Dc+d&offset=0&limit=10')
    expect(listQuery({ user: 'bob@example.com', kind: 'tunnel', state: 'active', page: 2, pageSize: 20 })).toBe(
      '?user=bob%40example.com&kind=tunnel&state=active&offset=20&limit=20',
    )
    // 空的筛选不带出去。
    expect(listQuery({ q: '  ', state: '', kind: '', user: '', page: 1, pageSize: 50 })).toBe('?offset=0&limit=50')
  })

  it('这一页是第几个到第几个', () => {
    expect(pageInfo(120, 3, 50)).toEqual({ from: 101, to: 120, pages: 3, hasPrev: true, hasNext: false, text: '第 101 到 120 个，共 120 个' })
    expect(pageInfo(120, 1, 50)).toMatchObject({ from: 1, to: 50, hasPrev: false, hasNext: true })
    expect(pageInfo(0, 1, 50)).toEqual({ from: 0, to: 0, pages: 1, hasPrev: false, hasNext: false, text: '共 0 个' })
    expect(pageInfo(50, 1, 50)).toMatchObject({ pages: 1, hasNext: false })
    // 翻到后面之后数据少了：页码超出时回到最后一页的范围。
    expect(pageInfo(30, 5, 50)).toMatchObject({ from: 1, to: 30, pages: 1, hasPrev: true, hasNext: false })
  })
})

describe('确认框和结果', () => {
  it('断开连接：写明节点数、中转数，以及会自己重连', () => {
    const c = kickConfirm({ label: 'alice@example.com', nodes: 2, relays: 3, shared: false })
    expect(c.title).toBe('断开 alice@example.com 的全部连接？')
    expect(c.content).toContain('2 个在线节点')
    expect(c.content).toContain('3 条中转')
    expect(c.content).toContain('重连')
    expect(c.danger).toBe(true)
    const s = kickConfirm({ label: '共享令牌', nodes: 1, relays: 0, shared: true })
    expect(s.title).toBe('断开所有用共享令牌的连接？')
    expect(s.content).toContain('1 个在线节点')
  })

  it('停用：全部连接断开、启用之前连不上；共享令牌还接受时另外提醒', () => {
    const c = disableConfirm({ label: 'alice@example.com', nodes: 2, relays: 3, shared: false }, true)
    expect(c.title).toBe('停用 alice@example.com？')
    expect(c.content).toContain('这个用户的全部连接')
    expect(c.content).toContain('启用之前')
    expect(c.content).toContain('共享令牌')
    expect(c.confirmText).toBe('停用')
    expect(c.danger).toBe(true)
    expect(disableConfirm({ label: 'alice@example.com', nodes: 0, relays: 0, shared: false }, false).content).not.toContain('共享令牌')
  })

  it('关闭中转：写明对方可以马上重连', () => {
    const c = closeRelayConfirm({ kindText: '隧道', userText: 'alice@example.com', nodeText: 'n-aaaa1111' })
    expect(c.title).toBe('关闭这条中转？')
    expect(c.content).toContain('alice@example.com')
    expect(c.content).toContain('n-aaaa1111')
    expect(c.content).toContain('马上重连')
    expect(closeRelayConfirm({ kindText: '保险库', userText: '共享令牌', nodeText: '—' }).content).not.toContain('—')
  })

  it('成功的反馈写明断开了多少条', () => {
    expect(opResultText('kick', 'alice@example.com', { closed: 5 })).toBe('已断开 alice@example.com 的 5 条连接')
    expect(opResultText('kick', 'alice@example.com', { closed: 0 })).toBe('alice@example.com 现在没有连接')
    expect(opResultText('disable', 'alice@example.com', { closed: 2 })).toBe('已停用 alice@example.com，断开了 2 条连接')
    expect(opResultText('enable', 'alice@example.com', {})).toBe('已启用 alice@example.com')
    expect(opResultText('close', '', { closed: true })).toBe('这条中转已关闭')
    // 审计没有写进 Relay 的文件时说明一下。
    expect(opResultText('enable', 'alice@example.com', { auditSaved: false })).toContain('没有写进 Relay 的审计文件')
  })

  it('失败的反馈', () => {
    expect(opFailedText('close', { code: 'NOT_FOUND', message: '没有这条中转，可能已经结束了' })).toBe('这条中转已经结束了')
    expect(opFailedText('kick', { code: 'NOT_FOUND', message: '没有这个用户' })).toBe('没有这个用户')
    expect(opFailedText('kick', { code: 'RATE_LIMITED', message: '管理操作太频繁，请稍后再试' })).toBe('操作太频繁，请稍后再试')
    expect(opFailedText('disable', { code: 'INTERNAL', message: 'Relay 写不了用户表' })).toBe('Relay 写不了用户表')
    expect(opFailedText('disable', { code: 'X', message: '' })).toBe('操作没有成功（X）')
  })
})

describe('出错时显示什么', () => {
  it('没有设置、令牌不对：回到设置表单', () => {
    expect(errorView({ code: 'RELAY_ADMIN_NOT_CONFIGURED', message: 'x' })).toMatchObject({ toSetup: true })
    const v = errorView({ code: 'RELAY_ADMIN_UNAUTHORIZED', message: 'x' })
    expect(v.toSetup).toBe(true)
    expect(v.text).toContain('管理令牌')
  })

  it('节点不在线、管理端口不通：写明是哪一段', () => {
    const offline = errorView({ code: 'NODE_OFFLINE', message: '出口节点不在线' }, '机房')
    expect(offline.toSetup).toBe(false)
    expect(offline.text).toContain('机房')
    expect(offline.text).toContain('不在线')
    const down = errorView({ code: 'RELAY_ADMIN_UNREACHABLE', message: '连不上 Relay 的管理端口：connection refused' }, '机房')
    expect(down.toSetup).toBe(false)
    // Agent 的说明开头那句和这里重复，只留后面的原因。
    expect(down.text).toBe('"机房"在线，但没有连上管理端口：connection refused')
    expect(errorView({ code: 'RELAY_ADMIN_UNREACHABLE' }).text).toBe('设置里的那台节点在线，但没有连上管理端口。')
  })

  it('保险库锁了、登录失效：交给上层', () => {
    expect(errorView({ code: 'VAULT_LOCKED', message: 'x' })).toMatchObject({ toSetup: false, fatal: true })
    expect(errorView({ code: 'UNAUTHORIZED', message: 'x' })).toMatchObject({ fatal: true })
    expect(errorView({ code: 'AGENT_UNREACHABLE', message: '连不上 Agent' })).toMatchObject({ fatal: false, toSetup: false, text: '连不上 Agent' })
  })
})

describe('定时刷新', () => {
  afterEach(() => vi.useRealTimers())

  it('马上取一次，之后每 5 秒一次，停了就不再取', async () => {
    vi.useFakeTimers()
    const fetch = vi.fn().mockResolvedValue(1)
    const onData = vi.fn()
    const p = poll(fetch, { onData, onError: vi.fn() })
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(4999)
    expect(fetch).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(onData).toHaveBeenCalledTimes(2)
    p.stop()
    await vi.advanceTimersByTimeAsync(15000)
    expect(fetch).toHaveBeenCalledTimes(2)
  })

  it('上一次还没回来时不叠着发；停下之后回来的结果不交出去', async () => {
    vi.useFakeTimers()
    let release!: (v: number) => void
    const fetch = vi.fn(() => new Promise<number>((r) => (release = r)))
    const onData = vi.fn()
    const p = poll(fetch, { onData, onError: vi.fn() })
    await vi.advanceTimersByTimeAsync(12000)
    expect(fetch).toHaveBeenCalledTimes(1)
    p.stop()
    release(1)
    await vi.advanceTimersByTimeAsync(0)
    expect(onData).not.toHaveBeenCalled()
  })

  it('一时失败：下一轮照常再取；没有设置好、令牌不对、锁了：不再取', async () => {
    vi.useFakeTimers()
    const fetch = vi.fn().mockRejectedValueOnce({ code: 'RELAY_ADMIN_UNREACHABLE' }).mockResolvedValueOnce(1).mockRejectedValue({ code: 'RELAY_ADMIN_UNAUTHORIZED' })
    const onError = vi.fn()
    const onData = vi.fn()
    poll(fetch, { onData, onError })
    await vi.advanceTimersByTimeAsync(0)
    expect(onError).toHaveBeenLastCalledWith({ code: 'RELAY_ADMIN_UNREACHABLE' }, false)
    await vi.advanceTimersByTimeAsync(5000)
    expect(onData).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(5000)
    expect(onError).toHaveBeenLastCalledWith({ code: 'RELAY_ADMIN_UNAUTHORIZED' }, true)
    await vi.advanceTimersByTimeAsync(20000)
    expect(fetch).toHaveBeenCalledTimes(3)
  })

  it('refresh 立刻再取；正在路上的那一次作废', async () => {
    vi.useFakeTimers()
    const releases: ((v: string) => void)[] = []
    const fetch = vi.fn(() => new Promise<string>((r) => releases.push(r)))
    const onData = vi.fn()
    const p = poll(fetch, { onData, onError: vi.fn() })
    await vi.advanceTimersByTimeAsync(0)
    const done = p.refresh()
    releases[0]('旧的')
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledTimes(2)
    releases[1]('新的')
    await done
    expect(onData).toHaveBeenCalledTimes(1)
    expect(onData).toHaveBeenCalledWith('新的')
    p.stop()
  })
})

describe('审查之后补的', () => {
  afterEach(() => vi.useRealTimers())

  it('来自 Relay 的文字：去掉控制字符和改变书写方向的字符，过长的截短', () => {
    const [u] = userRows([user({ email: 'a‮b@example.com', note: `x\u0007y⁦${'长'.repeat(1000)}` })], NOW_FOR_CLEAN)
    expect(u.label).toBe('ab@example.com')
    // 发给接口的标识不动：它得和 Relay 上的一致。
    expect(u.target).toBe('a‮b@example.com')
    expect(u.note.startsWith('xy长')).toBe(true)
    expect([...u.note].length).toBeLessThanOrEqual(301)
    expect(cleanText('正常的备注 with spaces')).toBe('正常的备注 with spaces')
  })

  it('停用管理连接自己用的那个用户：说明会把自己关在外面', () => {
    const u = { label: 'admin@example.com', nodes: 2, relays: 1, shared: false }
    expect(disableConfirm(u, false).content).not.toContain('webssh-relay user enable')
    const c = disableConfirm(u, false, true)
    expect(c.content).toContain('管理连接')
    expect(c.content).toContain('webssh-relay user enable')
    expect(kickConfirm(u, true).content).toContain('管理连接')
  })

  it('操作发出去之后连接断了：结果未知，以刷新后的列表为准', () => {
    const text = opFailedText('disable', { code: 'RELAY_ADMIN_RESULT_UNKNOWN', message: '请求发出去之后没有等到应答（EOF）。' })
    expect(text).toContain('多半已经执行')
    expect(text).toContain('刷新')
    expect(errorView({ code: 'RELAY_ADMIN_RESULT_UNKNOWN' }).toSetup).toBe(false)
    expect(errorView({ code: 'RELAY_ADMIN_RESULT_UNKNOWN' }).fatal).toBe(false)
  })

  it('什么时候要重新填写令牌：没存过、被拒绝了、换了节点或地址', () => {
    const saved = { node: 'n-1', addr: '127.0.0.1:8081', tokenSet: true }
    expect(tokenRequired(saved, 'n-1', ' 127.0.0.1:8081 ', false)).toBe(false)
    expect(tokenRequired(saved, 'n-2', '127.0.0.1:8081', false)).toBe(true)
    expect(tokenRequired(saved, 'n-1', '127.0.0.1:9000', false)).toBe(true)
    expect(tokenRequired(saved, 'n-1', '127.0.0.1:8081', true)).toBe(true)
    expect(tokenRequired({ ...saved, tokenSet: false }, 'n-1', '127.0.0.1:8081', false)).toBe(true)
    expect(tokenRequired(null, 'n-1', '127.0.0.1:8081', false)).toBe(true)
  })

  it('onError 里出了异常，轮询照常继续', async () => {
    vi.useFakeTimers()
    const fetch = vi.fn().mockRejectedValueOnce({ code: 'NODE_OFFLINE' }).mockResolvedValue(1)
    const onData = vi.fn()
    const p = poll(fetch, {
      onData,
      onError: () => {
        throw new Error('界面里的错')
      },
    })
    await vi.advanceTimersByTimeAsync(0)
    await vi.advanceTimersByTimeAsync(5000)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(onData).toHaveBeenCalledTimes(1)
    p.stop()
  })

  it('页码超出总页数时按最后一页算', () => {
    expect(pageInfo(60, 9, 50)).toMatchObject({ from: 51, to: 60, pages: 2, hasNext: false })
  })
})
const NOW_FOR_CLEAN = Date.parse('2026-12-10T00:00:00Z')
