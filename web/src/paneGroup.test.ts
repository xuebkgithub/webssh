import { describe, expect, it } from 'vitest'
import { MAX_PANES, adopt, applyStored, canAdd, detach, hostOf, keepUnseen, membersOf, swapIn, toStored, type PaneTab } from './paneGroup'

// 测试里 uid 都事先给好；key 只是把它取出来。
const key = (t: PaneTab) => t.uid!
const ids = (list: PaneTab[]) => list.map((t) => t.id)

// 一组并排的终端：第一个是主，其余依附于它。uid 从 base 起。
function group(base: number, ...names: string[]): PaneTab[] {
  return names.map((id, i) => ({ uid: base + i, id, mateOf: i ? base : undefined }))
}

describe('membersOf', () => {
  it('单独的标签只有它自己', () => {
    const tabs = group(1, 'a')
    expect(ids(membersOf(tabs, tabs[0]))).toEqual(['a'])
  })

  it('主在前，依附者按数组顺序', () => {
    const tabs = [...group(1, 'a', 'b'), { uid: 9, id: 'x' }, { uid: 10, id: 'c', mateOf: 1 }]
    expect(ids(membersOf(tabs, tabs[0]))).toEqual(['a', 'b', 'c'])
  })

  it('不把别的组的成员算进来', () => {
    const tabs = [...group(1, 'a', 'b'), ...group(5, 'x', 'y')]
    expect(ids(membersOf(tabs, tabs[2]))).toEqual(['x', 'y'])
  })
})

describe('hostOf', () => {
  it('依附者的主是它指向的那个标签', () => {
    const tabs = group(1, 'a', 'b', 'c')
    expect(hostOf(tabs, tabs[2]).id).toBe('a')
  })

  it('主和单独的标签的主是自己', () => {
    const tabs = group(1, 'a', 'b')
    expect(hostOf(tabs, tabs[0]).id).toBe('a')
  })
})

describe('canAdd', () => {
  it('上限是 4', () => {
    expect(MAX_PANES).toBe(4)
  })

  it('3 个面板时还能加', () => {
    const tabs = group(1, 'a', 'b', 'c')
    expect(canAdd(tabs, tabs[0])).toBe(true)
  })

  it('4 个面板时不能加', () => {
    const tabs = group(1, 'a', 'b', 'c', 'd')
    expect(canAdd(tabs, tabs[0])).toBe(false)
  })
})

describe('adopt', () => {
  it('把单独的标签移进来，排在本组最后', () => {
    const tabs = [{ uid: 7, id: 'x' }, ...group(1, 'a', 'b'), { uid: 8, id: 'y' }]
    const host = tabs[1]
    expect(adopt(tabs, host, tabs[0], key)).toBe(true)
    expect(ids(membersOf(tabs, host))).toEqual(['a', 'b', 'x'])
    expect(ids(tabs)).toEqual(['a', 'b', 'x', 'y'])
  })

  it('移进来的标签原来排在后面时也挪到本组后面', () => {
    const tabs = [...group(1, 'a', 'b'), { uid: 8, id: 'y' }, { uid: 7, id: 'x' }]
    expect(adopt(tabs, tabs[0], tabs[3], key)).toBe(true)
    expect(ids(tabs)).toEqual(['a', 'b', 'x', 'y'])
  })

  it('满 4 个时不移入', () => {
    const tabs = [...group(1, 'a', 'b', 'c', 'd'), { uid: 9, id: 'x' }]
    expect(adopt(tabs, tabs[0], tabs[4], key)).toBe(false)
    expect(tabs[4].mateOf).toBeUndefined()
    expect(ids(tabs)).toEqual(['a', 'b', 'c', 'd', 'x'])
  })

  it('不移入自己', () => {
    const tabs = group(1, 'a')
    expect(adopt(tabs, tabs[0], tabs[0], key)).toBe(false)
    expect(tabs[0].mateOf).toBeUndefined()
  })

  it('不移入已经依附于别人的标签', () => {
    const tabs = [...group(1, 'a'), ...group(5, 'x', 'y')]
    expect(adopt(tabs, tabs[0], tabs[2], key)).toBe(false)
    expect(tabs[2].mateOf).toBe(5)
  })

  it('不移入自己还带着依附者的标签', () => {
    const tabs = [...group(1, 'a'), ...group(5, 'x', 'y')]
    expect(adopt(tabs, tabs[0], tabs[1], key)).toBe(false)
    expect(ids(membersOf(tabs, tabs[1]))).toEqual(['x', 'y'])
  })

  it('不能往依附者上移入', () => {
    const tabs = [...group(1, 'a', 'b'), { uid: 9, id: 'x' }]
    expect(adopt(tabs, tabs[1], tabs[2], key)).toBe(false)
    expect(tabs[2].mateOf).toBeUndefined()
  })
})

describe('detach', () => {
  it('拿掉依附者，其余不变，没有接替者', () => {
    const tabs = group(1, 'a', 'b', 'c')
    const host = tabs[0]
    expect(detach(tabs, tabs[1], key)).toBeUndefined()
    expect(ids(membersOf(tabs, host))).toEqual(['a', 'c'])
  })

  it('拿掉主时第一个依附者接替，其余改为依附于它', () => {
    const tabs = [...group(1, 'a', 'b', 'c'), { uid: 9, id: 'x' }]
    const heir = detach(tabs, tabs[0], key)
    expect(heir?.id).toBe('b')
    expect(heir?.mateOf).toBeUndefined()
    expect(ids(membersOf(tabs, heir!))).toEqual(['b', 'c'])
    expect(ids(tabs)).toEqual(['b', 'c', 'x'])
  })

  it('拿掉单独的标签，没有接替者', () => {
    const tabs = [{ uid: 1, id: 'a' }, { uid: 2, id: 'b' }]
    expect(detach(tabs, tabs[0], key)).toBeUndefined()
    expect(ids(tabs)).toEqual(['b'])
  })

  it('不在数组里的标签不改动任何东西', () => {
    const tabs = group(1, 'a', 'b')
    expect(detach(tabs, { uid: 1, id: 'ghost' }, key)).toBeUndefined()
    expect(ids(membersOf(tabs, tabs[0]))).toEqual(['a', 'b'])
  })
})

describe('swapIn', () => {
  it('在原位置替换依附者，并继承它的依附关系', () => {
    const tabs = group(1, 'a', 'b', 'c')
    const fresh: PaneTab = { uid: 20, id: 'b2' }
    expect(swapIn(tabs, tabs[1], fresh, key)).toBe(true)
    expect(ids(tabs)).toEqual(['a', 'b2', 'c'])
    expect(ids(membersOf(tabs, tabs[0]))).toEqual(['a', 'b2', 'c'])
  })

  it('替换主时，依附者改为依附于新的主', () => {
    const tabs = group(1, 'a', 'b', 'c')
    const fresh: PaneTab = { uid: 20, id: 'a2' }
    expect(swapIn(tabs, tabs[0], fresh, key)).toBe(true)
    expect(fresh.mateOf).toBeUndefined()
    expect(ids(membersOf(tabs, fresh))).toEqual(['a2', 'b', 'c'])
  })

  it('替换单独的标签', () => {
    const tabs: PaneTab[] = [{ uid: 1, id: 'a' }, { uid: 2, id: 'b' }]
    expect(swapIn(tabs, tabs[0], { uid: 20, id: 'a2' }, key)).toBe(true)
    expect(ids(tabs)).toEqual(['a2', 'b'])
  })

  it('旧标签已不在数组里时不放入新的', () => {
    const tabs = group(1, 'a', 'b')
    expect(swapIn(tabs, { uid: 3, id: 'gone' }, { uid: 20, id: 'new' }, key)).toBe(false)
    expect(ids(tabs)).toEqual(['a', 'b'])
  })
})

// 存取：浏览器里记的是 { 主的会话 ID: [依附者的会话 ID…] }。
interface KTab extends PaneTab {
  kind?: string
}
const isTerm = (t: KTab) => t.kind !== 'files'
// 刷新之后的样子：每个会话都是单独的标签，uid 现分配。
function fresh(...names: string[]): KTab[] {
  return names.map((id) => ({ id }))
}
function counter() {
  let seq = 100
  return (t: KTab) => (t.uid ??= ++seq)
}
const layout = (tabs: KTab[]) => tabs.filter((t) => t.mateOf === undefined).map((h) => ids(membersOf(tabs, h)).join('|'))

describe('toStored', () => {
  it('只记有依附者的终端标签，保持左右顺序', () => {
    const tabs: KTab[] = [...group(1, 'a', 'b', 'c'), { uid: 9, id: 'x' }]
    expect(toStored(tabs, isTerm)).toEqual({ a: ['b', 'c'] })
  })

  it('文件双栏不记在这里', () => {
    const tabs: KTab[] = [
      { uid: 1, id: 'f1', kind: 'files' },
      { uid: 2, id: 'f2', kind: 'files', mateOf: 1 },
    ]
    expect(toStored(tabs, isTerm)).toEqual({})
  })
})

describe('applyStored', () => {
  it('存下来再取回，分组和顺序不变', () => {
    const before: KTab[] = [...group(1, 'a', 'b', 'c'), { uid: 9, id: 'x' }]
    const after = fresh('x', 'c', 'a', 'b')
    applyStored(after, toStored(before, isTerm), isTerm, counter())
    expect(layout(after).sort()).toEqual(['a|b|c', 'x'])
  })

  it('记录里的会话已不存在时跳过它，其余仍并排', () => {
    const tabs = fresh('a', 'c')
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, counter())
    expect(layout(tabs)).toEqual(['a|c'])
  })

  it('主还可能回来时（没说它不会回来），整条记录先不生效', () => {
    const tabs = fresh('b', 'c')
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, counter())
    expect(layout(tabs)).toEqual(['b', 'c'])
  })

  it('确定主不会回来时，记录里第一个还在的接替它，其余仍并排', () => {
    const tabs = fresh('b', 'x', 'c')
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, counter(), MAX_PANES, true)
    expect(layout(tabs)).toEqual(['b|c', 'x'])
  })

  it('主不会回来、记录里只剩一个时，它就是单独的标签', () => {
    const tabs = fresh('c')
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, counter(), MAX_PANES, true)
    expect(layout(tabs)).toEqual(['c'])
  })

  it('超过 4 个的部分丢弃', () => {
    const tabs = fresh('a', 'b', 'c', 'd', 'e')
    applyStored(tabs, { a: ['b', 'c', 'd', 'e'] }, isTerm, counter())
    expect(layout(tabs)).toEqual(['a|b|c|d', 'e'])
  })

  it('文件标签不参与', () => {
    const tabs: KTab[] = [{ id: 'a' }, { id: 'f', kind: 'files' }, { id: 'b' }]
    applyStored(tabs, { a: ['f', 'b'], f: ['b'] }, isTerm, counter())
    expect(layout(tabs)).toEqual(['a|b', 'f'])
  })

  it('重复执行结果不变', () => {
    const tabs = fresh('a', 'b', 'c')
    const key = counter()
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, key)
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, key)
    expect(layout(tabs)).toEqual(['a|b|c'])
    expect(tabs).toHaveLength(3)
  })

  it('会话陆续回来时，后到的仍排回记录里的位置', () => {
    const tabs = fresh('a', 'c')
    const key = counter()
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, key)
    tabs.push({ id: 'b' })
    applyStored(tabs, { a: ['b', 'c'] }, isTerm, key)
    expect(layout(tabs)).toEqual(['a|b|c'])
  })

  it('浏览器里存的内容不是预期的形状时不出错', () => {
    const tabs = fresh('a', 'b')
    applyStored(tabs, { a: 'b', b: [1, null] } as never, isTerm, counter())
    expect(layout(tabs)).toEqual(['a', 'b'])
  })
})

// Agent 刚重启时会话要过几秒才陆续回来：这段时间里，还没见到的会话在记录里的位置先留着。
describe('keepUnseen', () => {
  it('整组都还没回来时，原记录留着', () => {
    expect(keepUnseen({ a: ['b'] }, {}, new Set(['x']))).toEqual({ a: ['b'] })
  })

  it('主还没回来时，原记录留着', () => {
    expect(keepUnseen({ a: ['b', 'c'] }, {}, new Set(['b', 'c']))).toEqual({ a: ['b', 'c'] })
  })

  it('主回来了、有依附者还没回来时，它的位置留着', () => {
    expect(keepUnseen({ a: ['b', 'c'] }, { a: ['c'] }, new Set(['a', 'c']))).toEqual({ a: ['b', 'c'] })
  })

  it('已经回来但被用户移出去的不再留着', () => {
    expect(keepUnseen({ a: ['b', 'c'] }, { a: ['c'] }, new Set(['a', 'b', 'c']))).toEqual({ a: ['c'] })
  })

  it('新并排进来的排在后面', () => {
    expect(keepUnseen({ a: ['b'] }, { a: ['d'] }, new Set(['a', 'd']))).toEqual({ a: ['b', 'd'] })
  })

  it('以前没有的记录原样保留', () => {
    expect(keepUnseen({}, { x: ['y'] }, new Set(['x', 'y']))).toEqual({ x: ['y'] })
  })

  it('都回来了又都拆开时，记录消失', () => {
    expect(keepUnseen({ a: ['b'] }, {}, new Set(['a', 'b']))).toEqual({})
  })
})
