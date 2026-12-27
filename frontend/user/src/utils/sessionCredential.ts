/**
 * 会话凭据的本地预校验。
 *
 * 为什么不能直接抓会话：`chatgpt.com/api/auth/session` 不返回
 * access-control-allow-origin、OPTIONS 预检 400，会话 Cookie 又是 HttpOnly +
 * SameSite=Lax，跨站带不过去。买家只能自己在会话页复制整段 JSON 再粘回来，
 * 这里负责在提交前判一次「空 / 非 JSON / 缺 exp / 已过期」。
 *
 * 凭据始终只在页面内存里过一遍，不落任何持久化存储。
 */

/** base64url → 字符串；补全缺失填充，兼容 URL Safe 字符。 */
export function decodeBase64Url(segment: string): string {
  const normalized = segment.replace(/-/g, '+').replace(/_/g, '/')
  const padded = normalized.padEnd(Math.ceil(normalized.length / 4) * 4, '=')
  return atob(padded)
}

/**
 * 本地预校验：空、非 JSON、accessToken 缺 exp / exp 不可解析 / 已过期，
 * 一律按「会话已过期，请重新复制」处理；不回显整段 JSON 或任何字段。
 * nowMs 可注入，便于用例固定时间点。
 */
export function sessionExpired(raw: string, nowMs: number = Date.now()): boolean {
  let root: any
  try {
    root = JSON.parse(raw)
  } catch {
    return true
  }
  if (!root || typeof root !== 'object') return true
  const accessToken = String(typeof root.accessToken === 'string' ? root.accessToken : '')
  const parts = accessToken.split('.')
  if (parts.length !== 3) return true
  let claims: any
  try {
    claims = JSON.parse(decodeBase64Url(parts[1] ?? ''))
  } catch {
    return true
  }
  const exp = Number(claims?.exp)
  if (!Number.isFinite(exp)) return true
  return exp <= Math.floor(nowMs / 1000)
}