// 资产的启动命令：对话框里的行模型、和接口模型的互转、保存前的检查。
// 规则和 Agent 的 internal/asset/commands.go 一样；这里的检查只为了早一点提示，以 Agent 的为准。

export const MAX_COMMANDS = 10
export const MAX_COMMAND_CHARS = 500
export const MAX_COMMANDS_BYTES = 2000
export const MAX_WAIT_SECONDS = 60

// 不能出现在命令里的字符：控制字符会被终端当成按键；看不见的格式字符（零宽、双向控制）和行、段分隔符
// 会让界面上看到的和实际写进终端的不一样。和 Agent 的 unsafeRune 一致。
const UNSAFE = /[\u0000-\u001f\u007f-\u009f\u2028\u2029]|\p{Cf}/u

// 接口里的一条：先等 waitMs 毫秒，再把 cmd 和回车写入终端。
export interface StartupCommand {
  cmd: string
  waitMs: number
}

// 对话框里的一行，等待时间按秒填。
export interface CommandRow {
  cmd: string
  seconds: number
}

export function toRows(cmds: StartupCommand[] | undefined): CommandRow[] {
  return (cmds ?? []).map((c) => ({ cmd: c.cmd, seconds: c.waitMs / 1000 }))
}

// 空行不保存。
export function toCommands(rows: CommandRow[]): StartupCommand[] {
  return rows
    .filter((r) => r.cmd.trim() !== '')
    .map((r) => ({ cmd: r.cmd.trim(), waitMs: Math.round((Number.isFinite(r.seconds) ? r.seconds : 0) * 1000) }))
}

// 有问题时返回给用户看的一句话，没有问题返回空串。条数从 1 数起，按保存时的顺序（空行不算）。
export function checkCommands(rows: CommandRow[]): string {
  const cmds = toCommands(rows)
  if (cmds.length > MAX_COMMANDS) return `启动命令最多 ${MAX_COMMANDS} 条。`
  const enc = new TextEncoder()
  let total = 0
  for (const [i, c] of cmds.entries()) {
    if ([...c.cmd].length > MAX_COMMAND_CHARS) return `第 ${i + 1} 条启动命令超过 ${MAX_COMMAND_CHARS} 个字符。`
    if (UNSAFE.test(c.cmd)) return `第 ${i + 1} 条启动命令里有换行、控制字符或看不见的格式字符。`
    if (c.waitMs < 0 || c.waitMs > MAX_WAIT_SECONDS * 1000) return `第 ${i + 1} 条启动命令的等待时间应在 0 到 ${MAX_WAIT_SECONDS} 秒之间。`
    total += enc.encode(c.cmd).length
  }
  if (total > MAX_COMMANDS_BYTES) return '启动命令合计太长。'
  return ''
}

export function addRow(rows: CommandRow[]): CommandRow[] {
  return rows.length >= MAX_COMMANDS ? [...rows] : [...rows, { cmd: '', seconds: 1 }]
}

export function removeRow(rows: CommandRow[], i: number): CommandRow[] {
  return rows.filter((_, j) => j !== i)
}

// delta 为 -1 上移，1 下移。到头了就不动。
export function moveRow(rows: CommandRow[], i: number, delta: -1 | 1): CommandRow[] {
  const j = i + delta
  const out = [...rows]
  if (i < 0 || i >= out.length || j < 0 || j >= out.length) return out
  ;[out[i], out[j]] = [out[j], out[i]]
  return out
}

// SSH 资产保存前的检查：哪个分区的哪句话。对话框据此跳到出错的分区。
export type SshSection = 'basic' | 'auth' | 'conn' | 'commands'
export interface SshDraft {
  name: string
  host: string
  username: string
  rows: CommandRow[]
}
export function findError(d: SshDraft): { section: SshSection; message: string } | null {
  if (!d.name.trim() || !d.host.trim() || !d.username.trim()) return { section: 'basic', message: '请填写名称、主机地址和用户名。' }
  const bad = checkCommands(d.rows)
  return bad ? { section: 'commands', message: bad } : null
}
