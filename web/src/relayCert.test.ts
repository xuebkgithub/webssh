import { describe, expect, it } from 'vitest'
import { certIssueText, issueFromCode, pendingFromError, saveRequest } from './relayCert'

const PIN = 'SHA256:' + 'A'.repeat(43)

describe('Relay 证书问题的说明（诊断页和 Relay 设置共用）', () => {
  it('错误码对应到问题的种类', () => {
    expect(issueFromCode('RELAY_CERT_MISMATCH')).toBe('mismatch')
    expect(issueFromCode('RELAY_CERT_UNTRUSTED')).toBe('untrusted')
    expect(issueFromCode('RELAY_UNAVAILABLE')).toBeNull()
    expect(issueFromCode(undefined)).toBeNull()
  })

  it('指纹不一致：写明可能有人冒充，给出对方的指纹和怎么核对', () => {
    const t = certIssueText('mismatch', PIN)
    const all = [t.title, ...t.detail].join('\n')
    expect(t.title).toContain('不一致')
    expect(all).toContain('冒充')
    expect(all).toContain('换过')
    expect(all).toContain('webssh-relay cert show')
    expect(t.pin).toBe(PIN)
  })

  it('证书不受信任：说明要核对指纹，不说有人冒充', () => {
    const t = certIssueText('untrusted', PIN)
    const all = [t.title, ...t.detail].join('\n')
    expect(t.title).toContain('不受系统信任')
    expect(all).toContain('webssh-relay cert show')
    expect(all).toContain('逐字核对')
    expect(all).not.toContain('冒充')
    expect(t.pin).toBe(PIN)
  })

  it('拿不到指纹时说明原因，不给空的指纹', () => {
    const t = certIssueText('mismatch', '')
    expect(t.pin).toBe('')
    expect(t.detail.join('\n')).toContain('没有拿到')
  })
})

describe('Relay 设置表单里确认证书指纹', () => {
  const URL = 'wss://192.0.2.10:8443'

  it('保存得到证书错误时记下要确认的指纹，别的错误不算', () => {
    expect(pendingFromError('RELAY_CERT_UNTRUSTED', { pin: PIN }, URL)).toEqual({ issue: 'untrusted', pin: PIN, url: URL })
    expect(pendingFromError('RELAY_CERT_MISMATCH', { pin: PIN }, URL)).toEqual({ issue: 'mismatch', pin: PIN, url: URL })
    expect(pendingFromError('RELAY_UNAVAILABLE', { pin: PIN }, URL)).toBeNull()
    // 应答里的指纹写法不对时不采用，免得把乱七八糟的东西当成指纹提交。
    expect(pendingFromError('RELAY_CERT_UNTRUSTED', { pin: '<b>x</b>' }, URL)?.pin).toBe('')
    expect(pendingFromError('RELAY_CERT_UNTRUSTED', {}, URL)?.pin).toBe('')
  })

  // 『界面上确认证书指纹』的"没有勾选时不能保存"。
  it('没有勾选"已核对一致"时不能保存，也不会带着指纹提交', () => {
    const pending = { issue: 'untrusted' as const, pin: PIN, url: URL }
    expect(saveRequest(pending, false, URL)).toEqual({ allowed: false, pin: null })
  })

  // 『界面上确认证书指纹』的"核对后保存"。
  it('勾选之后带着这个指纹保存', () => {
    const pending = { issue: 'untrusted' as const, pin: PIN, url: URL }
    expect(saveRequest(pending, true, URL)).toEqual({ allowed: true, pin: PIN })
    expect(saveRequest(pending, true, URL + '/')).toEqual({ allowed: true, pin: null })
  })

  it('没有拿到指纹时勾选了也不能用它保存', () => {
    expect(saveRequest({ issue: 'mismatch', pin: '', url: URL }, true, URL)).toEqual({ allowed: false, pin: null })
  })

  it('没有待确认的指纹时照常保存，指纹不改', () => {
    expect(saveRequest(null, false, URL)).toEqual({ allowed: true, pin: null })
  })

  it('改了地址之后，待确认的指纹不再适用', () => {
    const pending = { issue: 'untrusted' as const, pin: PIN, url: URL }
    expect(saveRequest(pending, false, 'wss://relay.example.com')).toEqual({ allowed: true, pin: null })
  })
})
