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
  // 带遮罩的对话框把焦点关在自己里面：输入框挂在它外面的话，一选中焦点就被拉回去，复制到的是空的。
  // 所以焦点在对话框里时挂在那个对话框里。有的浏览器用鼠标点按钮时不把焦点给它（Safari），
  // 这时焦点不在对话框里：页面上开着带遮罩的对话框的话，挂在最上面的那一个里。
  const active = doc.activeElement as HTMLElement | null
  const modals = doc.querySelectorAll?.('[aria-modal="true"]')
  const host = active?.closest?.('[role="dialog"],[role="alertdialog"]') ?? (modals?.length ? modals[modals.length - 1] : null) ?? doc.body
  host.appendChild(ta)
  try {
    ta.select()
    return doc.execCommand('copy')
  } catch {
    return false
  } finally {
    ta.remove()
    // 选中输入框时焦点到了它上面：还给原来的元素，用键盘操作的人不至于丢了位置。
    active?.focus?.()
  }
}

// 复制一段选中的文字，结果分三种：没有选中、已复制、浏览器拒绝。
export function copyOutcome(selection: string, doc: Document = document): CopyOutcome {
  if (!selection) return 'empty'
  return copyText(selection, doc) ? 'copied' : 'failed'
}
