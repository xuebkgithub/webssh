// Relay 证书问题的说明：诊断页和 Relay 设置表单共用。纯逻辑，不碰界面，方便测试。
//
// 两种问题都发生在握手阶段，Agent 没有向 Relay 发出任何令牌：
//   mismatch  固定了指纹，Relay 此刻的证书公钥与它不同
//   untrusted 没有固定指纹，Relay 的证书不受系统信任（多半是 webssh-relay cert generate 生成的自签证书）

export type CertIssue = 'mismatch' | 'untrusted'

export function issueFromCode(code: string | null | undefined): CertIssue | null {
  if (code === 'RELAY_CERT_MISMATCH') return 'mismatch'
  if (code === 'RELAY_CERT_UNTRUSTED') return 'untrusted'
  return null
}

const HOW_TO_CHECK = '到 Relay 那台机器上执行 webssh-relay cert show（Docker 里是 docker compose exec webssh /app/webssh-relay cert show），把它显示的指纹和这里的逐字核对。'

export function certIssueText(issue: CertIssue, pin: string): { title: string; detail: string[]; pin: string } {
  const detail: string[] = []
  let title: string
  if (issue === 'mismatch') {
    title = 'Relay 证书的指纹与设置里固定的不一致'
    detail.push('Relay 的证书可能被换过（例如执行了 cert generate -force），也可能有人在中间冒充 Relay。没有发送任何令牌。')
  } else {
    title = 'Relay 的证书不受系统信任'
    detail.push('这多半是 Relay 自己生成的自签证书。确认指纹之后，这台 Agent 只认这张证书的公钥。没有发送任何令牌。')
  }
  if (pin) {
    detail.push(HOW_TO_CHECK)
    detail.push('一致才确认；不一致时不要确认，先查清楚 Relay 那边的情况。')
  } else {
    detail.push('没有拿到 Relay 证书的指纹，无法确认。检查地址是不是 Relay 的。')
  }
  return { title, detail, pin }
}

// ---- Relay 设置表单 ----

// PIN_RE 是指纹的写法，和 Agent、webssh-relay cert show 一致。
const PIN_RE = /^SHA256:[A-Za-z0-9+/]{43}$/

// PendingPin 是保存时得到的、等管理员核对的 Relay 证书指纹。url 是得到它时表单里的地址。
export interface PendingPin {
  issue: CertIssue
  pin: string
  url: string
}

// pendingFromError 从保存 Relay 设置的错误里取出要确认的指纹；不是证书错误时为 null。
// 应答里的指纹写法不对时不采用。
export function pendingFromError(code: string, data: Record<string, unknown>, url: string): PendingPin | null {
  const issue = issueFromCode(code)
  if (!issue) return null
  const pin = typeof data.pin === 'string' && PIN_RE.test(data.pin) ? data.pin : ''
  return { issue, pin, url: url.trim() }
}

// saveRequest 决定"测试并保存"能不能点、带不带指纹：有待确认的指纹时，必须勾选"已核对一致"
// 才能保存，并且带上这个指纹；从不自动用它保存。地址改了之后，待确认的指纹不再适用。
// pin 为 null 表示请求里不带指纹（服务端保留原来的，换了地址则不再固定）。
export function saveRequest(pending: PendingPin | null, confirmed: boolean, url: string): { allowed: boolean; pin: string | null } {
  if (!pending || pending.url !== url.trim()) return { allowed: true, pin: null }
  if (!confirmed || !pending.pin) return { allowed: false, pin: null }
  return { allowed: true, pin: pending.pin }
}
