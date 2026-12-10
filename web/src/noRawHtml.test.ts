import { describe, expect, it } from 'vitest'

// 界面上显示的东西有一部分来自别人：别的 Agent、Relay 上别的用户（邮箱、备注、节点 ID、
// 版本号、来源地址）。它们一律当文本显示。这个测试读 web/src 下的源文件，守住这一点：
// 有人加了按 HTML 渲染的写法，它会失败。确实需要时，先想清楚内容是从哪里来的。
const sources = import.meta.glob('./**/*.{vue,ts}', { query: '?raw', import: 'default', eager: true }) as Record<string, string>

const forbidden = ['v-html', 'innerHTML', 'outerHTML', 'insertAdjacentHTML', 'document.write']

describe('不把内容当 HTML 渲染', () => {
  it('读到了源文件', () => {
    const names = Object.keys(sources)
    expect(names.length).toBeGreaterThan(20)
    expect(names).toContain('./components/Workbench.vue')
    expect(names.some((n) => n.includes('RelayAdmin'))).toBe(true)
  })

  it('没有 v-html、innerHTML 这类写法', () => {
    const hits: string[] = []
    for (const [name, text] of Object.entries(sources)) {
      if (name.endsWith('noRawHtml.test.ts')) continue
      for (const word of forbidden) if (text.includes(word)) hits.push(`${name}: ${word}`)
    }
    expect(hits).toEqual([])
  })
})
