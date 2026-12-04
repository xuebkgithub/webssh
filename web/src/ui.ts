import { useDialog } from 'naive-ui'

// 确认框：代替 window.confirm。只能在组件的 setup 里调用 useConfirm()。
export interface ConfirmOptions {
  title: string
  content?: string
  confirmText?: string
  cancelText?: string
  danger?: boolean
}

export function useConfirm() {
  const dialog = useDialog()
  return (opts: ConfirmOptions) =>
    new Promise<boolean>((resolve) => {
      let settled = false
      const done = (v: boolean) => {
        if (settled) return
        settled = true
        resolve(v)
      }
      dialog.create({
        showIcon: false,
        title: opts.title,
        content: opts.content,
        positiveText: opts.confirmText ?? '确定',
        negativeText: opts.cancelText ?? '取消',
        positiveButtonProps: { type: opts.danger ? 'error' : 'primary' },
        onPositiveClick: () => done(true),
        onNegativeClick: () => done(false),
        onClose: () => done(false),
        onMaskClick: () => done(false),
        onEsc: () => done(false),
        onAfterLeave: () => done(false),
      })
    })
}
