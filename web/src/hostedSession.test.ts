import { describe, expect, it } from 'vitest'
import { autoOpens, readOpened, rememberOpened, type OpenedStore } from './hostedSession'

function memStore(init: Record<string, string> = {}): OpenedStore & { data: Record<string, string> } {
  const data = { ...init }
  return { data, getItem: (k) => data[k] ?? null, setItem: (k, v) => void (data[k] = v) }
}
const broken: OpenedStore = {
  getItem: () => {
    throw new Error('no storage')
  },
  setItem: () => {
    throw new Error('no storage')
  },
}

describe('autoOpens', () => {
  it('自己这台 Agent 的会话照常自动开标签', () => {
    expect(autoOpens({ id: 'a' }, new Set())).toBe(true)
    expect(autoOpens({ id: 'a', opener: '' }, new Set())).toBe(true)
  })

  it('另一台 Agent 打开的本机终端不自动开标签', () => {
    expect(autoOpens({ id: 'a', opener: 'n-1' }, new Set())).toBe(false)
    expect(autoOpens({ id: 'a', opener: 'n-1' }, new Set(['b']))).toBe(false)
  })

  it('这个浏览器标签页主动打开过的，刷新之后还开着', () => {
    expect(autoOpens({ id: 'a', opener: 'n-1' }, new Set(['a']))).toBe(true)
  })
})

describe('readOpened / rememberOpened', () => {
  it('记下之后读得回来', () => {
    const store = memStore()
    rememberOpened(store, 'a', ['a', 'b'])
    rememberOpened(store, 'b', ['a', 'b'])
    expect([...readOpened(store)].sort()).toEqual(['a', 'b'])
  })

  it('已经不存在的会话顺手清掉', () => {
    const store = memStore()
    rememberOpened(store, 'old', ['old'])
    const now = rememberOpened(store, 'new', ['new'])
    expect([...now]).toEqual(['new'])
    expect([...readOpened(store)]).toEqual(['new'])
  })

  it('存的内容看不懂时当作没有', () => {
    expect(readOpened(memStore({ 'webssh.hostedOpened': '{oops' })).size).toBe(0)
    expect(readOpened(memStore({ 'webssh.hostedOpened': '{"a":1}' })).size).toBe(0)
    expect([...readOpened(memStore({ 'webssh.hostedOpened': '["a",3,null]' }))]).toEqual(['a'])
  })

  it('存储用不了时不报错，这次调用仍然算数', () => {
    expect(readOpened(broken).size).toBe(0)
    expect([...rememberOpened(broken, 'a', ['a'])]).toEqual(['a'])
  })
})
