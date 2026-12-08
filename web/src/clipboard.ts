// 写系统剪贴板。经局域网用 HTTP 访问时浏览器没有新的剪贴板接口（navigator.clipboard），
// 所以用旧式办法：把文本放进一个看不见的输入框，选中后执行 copy。

export type CopyOutcome = 'copied' | 'empty' | 'failed'

// 写入成功返回 true。空文本不写，返回 false。
export function copyText(text: string, doc: Document = document): boolean {
  if (!text) return false
  const ta = doc.createElement('textarea')
  ta.value = text
  ta.style.position = 'fixed'
  ta.style.opacity = '0'
  doc.body.appendChild(ta)
  try {
    ta.select()
    return doc.execCommand('copy')
  } catch {
    return false
  } finally {
    ta.remove()
  }
}

// 复制一段选中的文字，结果分三种：没有选中、已复制、浏览器拒绝。
export function copyOutcome(selection: string, doc: Document = document): CopyOutcome {
  if (!selection) return 'empty'
  return copyText(selection, doc) ? 'copied' : 'failed'
}
