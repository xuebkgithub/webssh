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

// 带遮罩的对话框会把焦点关在自己里面：输入框挂在对话框外面时一选中，焦点马上被拉回去，
// 复制到的就是空的。所以焦点在对话框里时，输入框要挂在那个对话框里。
describe('copyText 在对话框里', () => {
  function docWithDialog() {
    const where: string[] = []
    const el = { value: '', style: {} as Record<string, string>, select() {}, remove() {} }
    const dialog = { appendChild: () => void where.push('dialog') }
    const doc = {
      createElement: () => el,
      body: { appendChild: () => void where.push('body') },
      execCommand: () => true,
      activeElement: { closest: (sel: string) => (sel.includes('[role="dialog"]') ? dialog : null) },
    }
    return { doc: doc as unknown as Document, where }
  }

  it('焦点在对话框里时，输入框挂在那个对话框里', () => {
    const { doc, where } = docWithDialog()
    expect(copyText('127.0.0.1:5432', doc)).toBe(true)
    expect(where).toEqual(['dialog'])
  })

  it('焦点不在对话框里时，输入框挂在 body 上', () => {
    const { doc, where } = docWithDialog()
    ;(doc as unknown as { activeElement: { closest: () => null } }).activeElement = { closest: () => null }
    expect(copyText('127.0.0.1:5432', doc)).toBe(true)
    expect(where).toEqual(['body'])
  })
})

describe('copyText 的焦点', () => {
  function docWith(active: unknown, modals: unknown[]) {
    const where: string[] = []
    const focused: string[] = []
    const el = { value: '', style: {} as Record<string, string>, select() {}, remove() {} }
    const doc = {
      createElement: () => el,
      body: { appendChild: () => void where.push('body') },
      execCommand: () => true,
      activeElement: active,
      querySelectorAll: () => modals,
    }
    return { doc: doc as unknown as Document, where, focused }
  }

  it('焦点不在任何对话框里、但页面上开着带遮罩的对话框时，输入框挂在最上面那个对话框里', () => {
    // Safari 和 macOS 上的 Firefox 用鼠标点按钮时不把焦点给它，这时 activeElement 是 body。
    const where: string[] = []
    const lower = { appendChild: () => void where.push('lower') }
    const upper = { appendChild: () => void where.push('upper') }
    const { doc } = docWith({ closest: () => null }, [lower, upper])
    expect(copyText('127.0.0.1:5432', doc)).toBe(true)
    expect(where).toEqual(['upper'])
  })

  it('复制之后把焦点还给原来的元素', () => {
    let refocused = 0
    const active = { closest: () => null, focus: () => void (refocused += 1) }
    const { doc } = docWith(active, [])
    copyText('127.0.0.1:5432', doc)
    expect(refocused).toBe(1)
  })
})
