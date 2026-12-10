import type { RelayAdminConfig } from './api'

// Relay 管理窗口的两种连接方式（见 docs/接口与协议.md 第 3 节的“Relay 管理”）：
//   relay：经 Relay 地址，Agent 直接请求 Relay 设置里的地址上的管理接口，只接受 wss://；
//   node：经出口节点，Agent 经一台和 Relay 在一起的节点去连管理端口。
// 这里只有判断，没有界面：默认选哪种、哪种可选、要不要重新填写令牌、错误码怎么说。

export type Via = 'relay' | 'node'

// 窗口此刻用的方式。各页出错时的说法跟着它（见 relayAdminView 的 errorView）；只有管理窗口一个地方设置。
let active: Via = 'node'
export function setActiveVia(v: Via) {
  active = v
}
export function activeVia(): Via {
  return active
}

export function isWss(url: string) {
  return /^wss:\/\/[^/]/i.test(url.trim())
}

// 从没保存过：没有节点、地址和令牌，也不是经 Relay 地址。
function neverSaved(c: RelayAdminConfig | null) {
  return !c || (c.via !== 'relay' && !c.node && !c.addr && !c.tokenSet)
}

export interface ViaChoice {
  via: Via
  relayAllowed: boolean
  // relayAllowed 为假时，“经 Relay 地址”旁边写的原因。
  relayNote: string
}

// viaChoice 是设置表单打开时选中的方式。Relay 地址是 wss:// 且没有保存过时默认经 Relay 地址；
// 保存过的沿用它的方式；Relay 地址不是 wss:// 时经 Relay 地址不可选。
export function viaChoice(relayURL: string, saved: RelayAdminConfig | null): ViaChoice {
  const relayAllowed = isWss(relayURL)
  const relayNote = relayAllowed
    ? ''
    : relayURL.trim()
      ? 'Relay 地址不是 wss://：先给 Relay 的中继端口开 TLS（或经 Cloudflare 访问），再在“节点与中继”里把地址改成 wss://。'
      : '还没有设置 Relay 地址。'
  let via: Via = relayAllowed ? 'relay' : 'node'
  if (!neverSaved(saved)) via = saved?.via === 'relay' && relayAllowed ? 'relay' : 'node'
  return { via, relayAllowed, relayNote }
}

export function minTokenLength(via: Via) {
  return via === 'relay' ? 32 : 16
}

// needsSetup：打开窗口时是不是直接显示设置表单。
export function needsSetup(c: RelayAdminConfig | null) {
  if (!c) return true
  if (c.via === 'relay') return !c.tokenSet || !!c.relayChanged
  return !c.node || !c.addr || !c.tokenSet
}

// setupReason：显示设置表单的原因里，打开窗口时就能看出来的那一种。
export function setupReason(c: RelayAdminConfig | null) {
  if (c?.via === 'relay' && c.relayChanged) return 'Relay 地址或证书在保存管理令牌之后变了。管理令牌只发给保存时验证过的地址，请重新填写管理令牌。'
  return ''
}

// tokenNeeded：这次保存是不是一定要填令牌。保存着的令牌只发给保存它时验证过的地方：
// 换了方式、节点或地址，Relay 地址或证书变了，或者 Relay 不认它了，都要重新填写。
export function tokenNeeded(saved: RelayAdminConfig | null, via: Via, node: string, addr: string, rejected: boolean) {
  if (!saved?.tokenSet || rejected || saved.via !== via) return true
  if (via === 'relay') return !!saved.relayChanged
  return node !== saved.node || addr.trim() !== saved.addr
}

export function canSaveSetup(f: { via: Via; node: string; addr: string; token: string; needToken: boolean; relayAllowed: boolean }) {
  const t = f.token.trim()
  const tokenOK = t ? t.length >= minTokenLength(f.via) : !f.needToken
  if (f.via === 'relay') return f.relayAllowed && tokenOK
  return !!f.node && !!f.addr.trim() && tokenOK
}

// ownLinkNodes：管理连接经过的节点（设置里的那台和本机）。经 Relay 地址时管理请求不经任何隧道，
// 断开或停用谁都不影响它，确认框里不需要“这个窗口也会断开”的提示。
export function ownLinkNodes(c: RelayAdminConfig | null, selfId: string | undefined) {
  if (c?.via === 'relay') return []
  return [c?.node, selfId].filter((id): id is string => !!id)
}

interface ErrLike {
  code?: string
  message?: string
  data?: Record<string, unknown>
}

export interface ViaErrorView {
  text: string
  toSetup: boolean
  // useNode：给出“改用经出口节点”的按钮。
  useNode: boolean
}

// viaErrorView 是经 Relay 地址才有的错误和说法；返回 null 时用 relayAdminView 的 errorView。
export function viaErrorView(e: ErrLike, via: Via): ViaErrorView | null {
  switch (e.code) {
    case 'RELAY_ADMIN_NOT_ENABLED':
      return {
        text: 'Relay 没有在中继端口上打开管理接口：在 Relay 的 relay.toml 里写 admin_on_relay_port = true（管理令牌至少 32 个字符）并重启，或者改用“经出口节点”。',
        toSetup: true,
        useNode: true,
      }
    case 'RELAY_CERT_MISMATCH':
      return {
        text: 'Relay 证书的指纹与 Relay 设置里固定的不一致：证书被换过，或者有人在中间冒充。管理令牌没有发出去。到“节点与中继”的 Relay 设置里核对。',
        toSetup: false,
        useNode: false,
      }
    case 'RELAY_CERT_UNTRUSTED':
      return {
        text: 'Relay 的证书不受系统信任，Relay 设置里也没有固定指纹。管理令牌没有发出去。到“节点与中继”的 Relay 设置里核对并固定指纹。',
        toSetup: false,
        useNode: false,
      }
  }
  if (via !== 'relay') return null
  switch (e.code) {
    case 'RELAY_ADMIN_NOT_CONFIGURED':
      if (e.data?.reason === 'relay_changed') return { text: setupReason({ via: 'relay', node: '', addr: '', tokenSet: true, relayChanged: true }), toSetup: true, useNode: false }
      return null
    case 'RELAY_ADMIN_UNREACHABLE': {
      const why = (e.message ?? '').replace(/^连不上 Relay 的管理端口[：:]\s*/, '')
      return { text: `没有连上 Relay 地址上的管理接口${why ? `：${why}` : '。'}`, toSetup: false, useNode: false }
    }
  }
  return null
}
