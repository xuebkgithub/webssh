import { describe, expect, it } from 'vitest'
import { addRow, checkCommands, findError, MAX_COMMANDS, moveRow, removeRow, toCommands, toRows, type CommandRow } from './startupCommands'

const rows = (...cmds: string[]): CommandRow[] => cmds.map((cmd) => ({ cmd, seconds: 1 }))

describe('toRows / toCommands', () => {
  it('毫秒和秒互转，顺序不变', () => {
    const r = toRows([{ cmd: 'cd /data', waitMs: 1000 }, { cmd: 'ls', waitMs: 500 }])
    expect(r).toEqual([{ cmd: 'cd /data', seconds: 1 }, { cmd: 'ls', seconds: 0.5 }])
    expect(toCommands(r)).toEqual([{ cmd: 'cd /data', waitMs: 1000 }, { cmd: 'ls', waitMs: 500 }])
  })

  it('资产没有 commands 时是空列表', () => {
    expect(toRows(undefined)).toEqual([])
  })

  it('空行在保存时被忽略，命令去掉首尾空白', () => {
    expect(toCommands([{ cmd: '  ls ', seconds: 0 }, { cmd: '   ', seconds: 3 }])).toEqual([{ cmd: 'ls', waitMs: 0 }])
  })

  it('秒数四舍五入到毫秒，没填按 0', () => {
    expect(toCommands([{ cmd: 'a', seconds: 0.0004 }, { cmd: 'b', seconds: 1.2345 }, { cmd: 'c', seconds: NaN }])).toEqual([
      { cmd: 'a', waitMs: 0 },
      { cmd: 'b', waitMs: 1235 },
      { cmd: 'c', waitMs: 0 },
    ])
  })
})

describe('checkCommands', () => {
  it('合乎要求时返回空串', () => {
    expect(checkCommands([])).toBe('')
    expect(checkCommands(rows('cd /data', 'ls'))).toBe('')
    expect(checkCommands([{ cmd: 'a'.repeat(500), seconds: 60 }])).toBe('')
  })

  it('空行不算错', () => {
    expect(checkCommands(rows('ls', ''))).toBe('')
  })

  it('超过 500 个字符', () => {
    expect(checkCommands(rows('a'.repeat(501)))).toContain('第 1 条')
    expect(checkCommands(rows('好'.repeat(500)))).toBe('')
  })

  it('控制字符', () => {
    expect(checkCommands(rows('ls', 'echo a\necho b'))).toContain('第 2 条')
    expect(checkCommands(rows('echo\ta'))).not.toBe('')
  })

  it('看不见的格式字符和行分隔符', () => {
    expect(checkCommands(rows('echo \u202eabc'))).not.toBe('')
    expect(checkCommands(rows('ec\u200bho'))).not.toBe('')
    expect(checkCommands(rows('echo a\u2028echo b'))).not.toBe('')
  })

  it('等待时间超出 0 到 60 秒', () => {
    expect(checkCommands([{ cmd: 'ls', seconds: 60.001 }])).not.toBe('')
    expect(checkCommands([{ cmd: 'ls', seconds: -1 }])).not.toBe('')
  })

  it('合计超过 2000 字节', () => {
    expect(checkCommands(rows('a'.repeat(500), 'a'.repeat(500), 'a'.repeat(500), 'a'.repeat(500)))).toBe('')
    expect(checkCommands(rows('a'.repeat(500), 'a'.repeat(500), 'a'.repeat(500), 'a'.repeat(500), 'a'))).not.toBe('')
    // 汉字每个 3 字节。
    expect(checkCommands(rows('好'.repeat(400), '好'.repeat(300)))).not.toBe('')
  })
})

describe('增删和移动', () => {
  it('添加的一行命令为空，等待 1 秒', () => {
    expect(addRow(rows('ls'))).toEqual([{ cmd: 'ls', seconds: 1 }, { cmd: '', seconds: 1 }])
  })

  it('已有 10 条时不再添加', () => {
    const full = rows(...Array.from({ length: MAX_COMMANDS }, (_, i) => `c${i}`))
    expect(addRow(full)).toHaveLength(MAX_COMMANDS)
  })

  it('删除', () => {
    expect(removeRow(rows('a', 'b', 'c'), 1).map((r) => r.cmd)).toEqual(['a', 'c'])
  })

  it('上移和下移', () => {
    expect(moveRow(rows('cd /data', 'ls'), 1, -1).map((r) => r.cmd)).toEqual(['ls', 'cd /data'])
    expect(moveRow(rows('a', 'b', 'c'), 0, 1).map((r) => r.cmd)).toEqual(['b', 'a', 'c'])
  })

  it('第一条不能上移，最后一条不能下移', () => {
    expect(moveRow(rows('a', 'b'), 0, -1).map((r) => r.cmd)).toEqual(['a', 'b'])
    expect(moveRow(rows('a', 'b'), 1, 1).map((r) => r.cmd)).toEqual(['a', 'b'])
  })

  it('不改动传进来的数组', () => {
    const src = rows('a', 'b')
    moveRow(src, 1, -1)
    removeRow(src, 0)
    addRow(src)
    expect(src.map((r) => r.cmd)).toEqual(['a', 'b'])
  })
})

describe('findError', () => {
  const ok = { name: 'web-1', host: '10.0.0.5', username: 'root', rows: rows('ls') }

  it('都填好时没有错误', () => {
    expect(findError(ok)).toBeNull()
  })

  it('基本信息没填全：指向"基本"分区', () => {
    expect(findError({ ...ok, host: '  ' })).toEqual({ section: 'basic', message: '请填写名称、主机地址和用户名。' })
    expect(findError({ ...ok, name: '' })?.section).toBe('basic')
    expect(findError({ ...ok, username: '' })?.section).toBe('basic')
  })

  it('命令不合要求：指向"命令"分区', () => {
    const e = findError({ ...ok, rows: rows('a\nb') })
    expect(e?.section).toBe('commands')
    expect(e?.message).toContain('第 1 条')
  })

  it('两处都有问题时先报"基本"', () => {
    expect(findError({ ...ok, host: '', rows: rows('a\nb') })?.section).toBe('basic')
  })
})
