import { describe, expect, it } from 'vitest'
import { copyOutcome, copyText } from './clipboard'

// 假文档：只实现 copyText 用到的那几样，记下发生过什么。
function fakeDoc(exec: () => boolean = () => true) {
  const log = { created: 0, attached: 0, selected: 0, commands: [] as string[], copied: '' }
  let current: { value: string } | null = null
  const doc = {
    createElement() {
      log.created += 1
      const el = {
        value: '',
        style: {} as Record<string, string>,
        select() {
          log.selected += 1
        },
        remove() {
          log.attached -= 1
          current = null
        },
      }
      return el
    },
    body: {
      appendChild(el: { value: string }) {
        log.attached += 1
        current = el
      },
    },
    execCommand(cmd: string) {
      log.commands.push(cmd)
      // 真实浏览器复制的是当时挂在文档里、被选中的那个输入框的内容。
      const ok = exec()
      if (ok && current) log.copied = current.value
      return ok
    },
  }
  return { doc: doc as unknown as Document, log }
}

describe('copyText', () => {
  it('把文本放进隐藏输入框并执行 copy，返回 true', () => {
    const { doc, log } = fakeDoc()
    expect(copyText('hello world', doc)).toBe(true)
    expect(log.copied).toBe('hello world')
    expect(log.selected).toBe(1)
    expect(log.commands).toEqual(['copy'])
  })

  it('复制之后把输入框从文档里移除', () => {
    const { doc, log } = fakeDoc()
    copyText('hello world', doc)
    expect(log.attached).toBe(0)
  })

  it('空字符串返回 false，不碰文档', () => {
    const { doc, log } = fakeDoc()
    expect(copyText('', doc)).toBe(false)
    expect(log.created).toBe(0)
    expect(log.commands).toEqual([])
  })

  it('浏览器拒绝时返回 false', () => {
    const { doc, log } = fakeDoc(() => false)
    expect(copyText('hello world', doc)).toBe(false)
    expect(log.attached).toBe(0)
  })

  it('execCommand 抛异常时返回 false，输入框仍被移除', () => {
    const { doc, log } = fakeDoc(() => {
      throw new Error('denied')
    })
    expect(copyText('hello world', doc)).toBe(false)
    expect(log.attached).toBe(0)
  })
})

describe('copyOutcome', () => {
  it('没有选区时是 empty，不执行复制', () => {
    const { doc, log } = fakeDoc()
    expect(copyOutcome('', doc)).toBe('empty')
    expect(log.commands).toEqual([])
  })

  it('复制成功是 copied', () => {
    const { doc, log } = fakeDoc()
    expect(copyOutcome('hello world', doc)).toBe('copied')
    expect(log.copied).toBe('hello world')
  })

  it('浏览器拒绝时是 failed', () => {
    const { doc } = fakeDoc(() => false)
    expect(copyOutcome('hello world', doc)).toBe('failed')
  })
})
