import { describe, expect, it } from 'vitest'
import { clientId, initialControl, reduceControl, type ControlState } from './control'

// 只实现 clientId 用到的两个方法的假存储。
function fakeStore(init: Record<string, string> = {}) {
  const data = { ...init }
  return { data, getItem: (k: string) => data[k] ?? null, setItem: (k: string, v: string) => void (data[k] = v) }
}

describe('clientId', () => {
  it('空存储时生成 32 个十六进制字符并存下', () => {
    const store = fakeStore()
    const id = clientId(store)
    expect(id).toMatch(/^[0-9a-f]{32}$/)
    expect(Object.values(store.data)).toEqual([id])
  })

  it('同一个存储里两次取到的相同', () => {
    const store = fakeStore()
    expect(clientId(store)).toBe(clientId(store))
  })

  it('不同的存储取到的不同', () => {
    expect(clientId(fakeStore())).not.toBe(clientId(fakeStore()))
  })

  it('存储里的值不像标识时重新生成', () => {
    const store = fakeStore({ 'webssh.clientId': 'a b<script>' })
    const id = clientId(store)
    expect(id).toMatch(/^[0-9a-f]{32}$/)
    expect(store.data['webssh.clientId']).toBe(id)
  })

  it('存储不可用时仍然给出一个标识', () => {
    const broken = {
      getItem(): string | null {
        throw new Error('denied')
      },
      setItem() {
        throw new Error('denied')
      },
    }
    expect(clientId(broken)).toMatch(/^[0-9a-f]{32}$/)
  })
})

describe('reduceControl', () => {
  const viewer: ControlState = { control: false, held: true, cols: 120, rows: 30 }
  const controller: ControlState = { control: true, held: true, cols: 120, rows: 30 }

  it('附着之前当作控制端，不显示旁观提示', () => {
    expect(initialControl.control).toBe(true)
  })

  it('status 帧给出角色和尺寸', () => {
    const r = reduceControl(initialControl, { t: 'status', control: false, controlled: true, cols: 100, rows: 40 })
    expect(r.state).toEqual({ control: false, held: true, cols: 100, rows: 40 })
    expect(r.taken).toBe(false)
  })

  it('status 帧里没有角色（旧版 Agent）时当作控制端', () => {
    const r = reduceControl(viewer, { t: 'status' })
    expect(r.state.control).toBe(true)
    expect(r.state.held).toBe(true)
  })

  it('重新附着后的 status 说是旁观端，不算被接管', () => {
    expect(reduceControl(controller, { t: 'status', control: false, controlled: true, cols: 120, rows: 30 }).taken).toBe(false)
  })

  it('control 帧：成为控制端', () => {
    const r = reduceControl(viewer, { t: 'control', you: true, held: true })
    expect(r.state).toEqual({ control: true, held: true, cols: 120, rows: 30 })
    expect(r.taken).toBe(false)
  })

  it('control 帧：控制端被另一处接管', () => {
    const r = reduceControl(controller, { t: 'control', you: false, held: true })
    expect(r.state.control).toBe(false)
    expect(r.taken).toBe(true)
  })

  it('control 帧：旁观端得知控制端走了，不算被接管', () => {
    const r = reduceControl(viewer, { t: 'control', you: false, held: false })
    expect(r.state).toEqual({ control: false, held: false, cols: 120, rows: 30 })
    expect(r.taken).toBe(false)
  })

  it('control 帧：旁观端得知又有控制端了，不算被接管', () => {
    const r = reduceControl({ ...viewer, held: false }, { t: 'control', you: false, held: true })
    expect(r.state.held).toBe(true)
    expect(r.taken).toBe(false)
  })

  it('size 帧只改尺寸', () => {
    const r = reduceControl(viewer, { t: 'size', cols: 90, rows: 20 })
    expect(r.state).toEqual({ control: false, held: true, cols: 90, rows: 20 })
  })

  it('尺寸不合理的 size 帧不采用', () => {
    expect(reduceControl(viewer, { t: 'size', cols: 0, rows: 20 }).state).toEqual(viewer)
    expect(reduceControl(viewer, { t: 'size', cols: 'x', rows: 20 }).state).toEqual(viewer)
  })

  it('别的帧不改状态', () => {
    expect(reduceControl(viewer, { t: 'stats' }).state).toBe(viewer)
  })
})
