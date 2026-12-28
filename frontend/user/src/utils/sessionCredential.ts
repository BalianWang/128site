/**
 * 会话凭据的本地预校验。
 *
 * 为什么不能直接抓会话：`chatgpt.com/api/auth/session` 不返回
 * access-control-allow-origin、OPTIONS 预检 400，会话 Cookie 又是 HttpOnly +
 * SameSite=Lax，跨站带不过去。买家只能自己在会话页复制整段 JSON 再粘回来，
 * 这里负责在提交前判一次「空 / 非 JSON / 缺字段 / 缺 exp / 已过期」。
 *
 * 判定口径与后端 `credential.ParseSessionJSON` / `ValidateCredential` 对齐：
 * 必填 user.email、account.id、accessToken、sessionToken（缺失时回退 session / cookie），
 * accessToken 必须是三段式且中段能解出数字 exp。前端先判一遍只为把错误说具体，
 * 真正放不放行仍由服务端决定。
 *
 * 凭据始终只在页面内存里过一遍，不落任何持久化存储。
 */

/** base64url → 字符串；补全缺失填充，兼容 URL Safe 字符。 */
export function decodeBase64Url(segment: string): string {
  const normalized = segment.replace(/-/g, '+').replace(/_/g, '/')
  const padded = normalized.padEnd(Math.ceil(normalized.length / 4) * 4, '=')
  return atob(padded)
}

/** 本地能判出来的四类问题：空 / 结构不可解析 / 缺必需字段 / 访问令牌已过期。 */
export type SessionCredentialIssue = 'empty' | 'malformed' | 'incomplete' | 'expired'

export type SessionCredentialInspection =
  | { kind: 'ok'; exp: number }
  | { kind: 'issue'; issue: SessionCredentialIssue }

const asObject = (value: unknown): Record<string, any> =>
  value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, any>) : {}

const asString = (value: unknown): string => (typeof value === 'string' ? value.trim() : '')

/**
 * 解析并判定一段会话 JSON。不回显整段 JSON 或任何字段，只回结论与 exp。
 * nowMs 可注入，便于用例固定时间点。
 */
export function inspectSessionCredential(raw: string, nowMs: number = Date.now()): SessionCredentialInspection {
  const text = (raw || '').trim()
  if (!text) return { kind: 'issue', issue: 'empty' }

  let parsed: any
  try {
    parsed = JSON.parse(text)
  } catch {
    return { kind: 'issue', issue: 'malformed' }
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return { kind: 'issue', issue: 'malformed' }
  }

  const root = asObject(parsed)
  const user = asObject(root.user)
  const account = asObject(root.account)
  const email = asString(user.email)
  const accountId = asString(account.id)
  const accessToken = asString(root.accessToken)
  const sessionToken = asString(root.sessionToken) || asString(root.session) || asString(root.cookie)

  // 与后端同一个必填集合：少了任何一项都谈不上"这段会话能用"。
  if (!email || !accountId || !accessToken || !sessionToken) {
    return { kind: 'issue', issue: 'incomplete' }
  }

  const parts = accessToken.split('.')
  if (parts.length !== 3) return { kind: 'issue', issue: 'malformed' }
  let claims: any
  try {
    claims = JSON.parse(decodeBase64Url(parts[1] ?? ''))
  } catch {
    return { kind: 'issue', issue: 'malformed' }
  }
  const exp = Number(claims?.exp)
  if (!Number.isFinite(exp)) return { kind: 'issue', issue: 'malformed' }
  if (exp <= Math.floor(nowMs / 1000)) return { kind: 'issue', issue: 'expired' }

  return { kind: 'ok', exp }
}

/**
 * 本地预校验：空、非 JSON、缺必需字段、accessToken 缺 exp / exp 不可解析 / 已过期，
 * 一律按「这段会话提交不了」处理。保留布尔签名给"下单前兜底"用；
 * 要给买家分具体原因时用 inspectSessionCredential。
 */
export function sessionExpired(raw: string, nowMs: number = Date.now()): boolean {
  return inspectSessionCredential(raw, nowMs).kind !== 'ok'
}