import { describe, expect, it } from 'vitest'
import { LOCAL_TARGET, navItems, resolveTarget } from './sessionsNav'

const office = { node: 'n-office', name: '办公室' }
const lab = { node: 'n-lab', name: '机房' }

describe('navItems', () => {
  it('第一项是本机，其后按名单的顺序', () => {
    expect(navItems([office, lab])).toEqual([
      { id: LOCAL_TARGET, label: '本机' },
      { id: 'n-office', label: '办公室' },
      { id: 'n-lab', label: '机房' },
    ])
  })

  it('没有其他在线的 Agent 时只有本机', () => {
    expect(navItems([])).toEqual([{ id: LOCAL_TARGET, label: '本机' }])
  })

  it('Agent 没有名称时显示它的节点 ID', () => {
    expect(navItems([{ node: 'n-x', name: '' }])[1]).toEqual({ id: 'n-x', label: 'n-x' })
  })
})

describe('resolveTarget', () => {
  it('本机原样返回', () => {
    expect(resolveTarget(LOCAL_TARGET, [office])).toBe(LOCAL_TARGET)
  })

  it('在名单里的 Agent 原样返回', () => {
    expect(resolveTarget('n-lab', [office, lab])).toBe('n-lab')
  })

  it('选中的 Agent 离线、不在名单里了：回到本机', () => {
    expect(resolveTarget('n-office', [lab])).toBe(LOCAL_TARGET)
    expect(resolveTarget('n-office', [])).toBe(LOCAL_TARGET)
  })
})
