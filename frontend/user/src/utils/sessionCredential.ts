/**
 * 会话凭据的本地校验与剪贴板回填。
 *
 * 为什么不能直接抓会话：`chatgpt.com/api/auth/session` 不返回
 * access-control-allow-origin、OPTIONS 预检 400，会话 Cookie 又是 HttpOnly +
 * SameSite=Lax，跨站带不过去。所以只做半自动：打开会话页 + 从剪贴板读回，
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

/** 剪贴板回填的提示键；null 表示读到了看起来有效的会话。 */
export type ClipboardSessionError = 'gptRecharge.pasteEmpty' | 'gptRecharge.pasteInvalid' | null

export type ClipboardSessionResolution = {
  /** 要填进输入框的文本：读取失败（空/非字符串）时为空串，其余按原文字（已 trim）。 */
  text: string
  /** 需要立刻提示的 i18n 键。 */
  error: ClipboardSessionError
}

/**
 * 决定「剪贴板文本」怎么进输入框：
 * - 空/纯空白/非字符串 → 不填，提示「剪贴板里没有内容」；
 * - 不是有效会话（`{}`、非 JSON、缺 accessToken、exp 已过期）→ 仍然填入（用户看得见自己拿到的是什么），
 *   但立刻给「无效或已过期」的红字，别让人走到付款才发现；
 * - 有效会话 → 填入且不报错。
 */
export function resolveClipboardSession(raw: unknown, nowMs: number = Date.now()): ClipboardSessionResolution {
  const text = typeof raw === 'string' ? raw.trim() : ''
  if (!text) return { text: '', error: 'gptRecharge.pasteEmpty' }
  if (sessionExpired(text, nowMs)) return { text, error: 'gptRecharge.pasteInvalid' }
  return { text, error: null }
}

/**
 * 浏览器是否支持读取剪贴板。不支持（非 HTTPS、旧内核、权限策略禁用）时
 * 页面隐藏「从剪贴板粘贴」，只保留纯手贴路径，不报错也不阻塞。
 */
export function clipboardReadable(source: unknown): boolean {
  const clipboard = (source as { clipboard?: { readText?: unknown } } | null | undefined)?.clipboard
  return typeof clipboard?.readText === 'function'
}