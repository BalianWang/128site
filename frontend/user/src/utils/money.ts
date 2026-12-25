const DECIMAL_PATTERN = /^[+-]?\d+(?:\.\d+)?$/

const parseDecimalToScaledInt = (value: unknown, scale: number): number | null => {
  if (scale < 0) return null
  if (value === null || value === undefined) return null
  const raw = String(value).trim()
  if (!raw) return null
  if (!DECIMAL_PATTERN.test(raw)) return null

  const negative = raw.startsWith('-')
  const normalized = raw.replace(/^[+-]/, '')
  const [intPartRaw, fracPartRaw = ''] = normalized.split('.')
  const intPart = intPartRaw || '0'
  const factor = 10 ** scale
  if (!Number.isSafeInteger(factor)) return null

  const mainFrac = fracPartRaw.padEnd(scale + 1, '0').slice(0, scale)
  const roundDigit = fracPartRaw.padEnd(scale + 1, '0').charAt(scale) || '0'

  const major = Number(intPart)
  const minor = mainFrac ? Number(mainFrac) : 0
  if (!Number.isSafeInteger(major) || !Number.isSafeInteger(minor)) return null

  let scaled = major * factor + minor
  if (!Number.isSafeInteger(scaled)) return null
  if (roundDigit >= '5') {
    scaled += 1
  }
  if (!Number.isSafeInteger(scaled)) return null

  return negative ? -scaled : scaled
}

export const amountToCents = (value: unknown): number | null => parseDecimalToScaledInt(value, 2)

export const rateToBasisPoints = (value: unknown): number | null => parseDecimalToScaledInt(value, 2)

export const centsToAmount = (cents: number): string => {
  if (!Number.isFinite(cents) || !Number.isSafeInteger(cents)) return '0.00'
  const negative = cents < 0
  const absolute = Math.abs(cents)
  const major = Math.floor(absolute / 100)
  const minor = String(absolute % 100).padStart(2, '0')
  return `${negative ? '-' : ''}${major}.${minor}`
}

export const basisPointsToPercent = (basisPoints: number): string => {
  if (!Number.isFinite(basisPoints) || !Number.isSafeInteger(basisPoints)) return '0.00'
  const negative = basisPoints < 0
  const absolute = Math.abs(basisPoints)
  const major = Math.floor(absolute / 100)
  const minor = String(absolute % 100).padStart(2, '0')
  return `${negative ? '-' : ''}${major}.${minor}`
}

export const calculateFeeCents = (baseCents: number, rateBasisPoints: number): number | null => {
  if (!Number.isSafeInteger(baseCents) || !Number.isSafeInteger(rateBasisPoints)) return null
  const multiplied = baseCents * rateBasisPoints
  if (!Number.isFinite(multiplied) || Math.abs(multiplied) > Number.MAX_SAFE_INTEGER) return null
  const fee = Math.round(multiplied / 10000)
  if (!Number.isSafeInteger(fee)) return null
  return fee
}

export const parseInteger = (value: unknown): number | null => {
  if (value === null || value === undefined) return null
  const num = Number(value)
  if (!Number.isFinite(num) || !Number.isInteger(num)) return null
  if (!Number.isSafeInteger(num)) return null
  return num
}

/** 展示层金额格式化：locale 决定符号与千分位；非法输入原样带币种返回，不吞成 NaN。 */
export const formatMoney = (amount: string, currency: string, locale: string): string => {
  // 空值防御：currency 未加载(undefined)时不能抛 TypeError，按「无币种」处理
  const cur = String(currency ?? '').trim().toUpperCase()
  const value = Number(amount)
  // 空币种：只输出分组后的纯数字（调用方自己排币种），atelier 的 splitPrice 也靠这一支拆分
  if (!cur) {
    return Number.isFinite(value)
      ? new Intl.NumberFormat(locale, { minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(value)
      : amount
  }
  if (!Number.isFinite(value)) return `${amount} ${cur}`
  try {
    return new Intl.NumberFormat(locale, {
      style: 'currency',
      currency: cur,
      currencyDisplay: 'narrowSymbol',
    }).format(value)
  } catch {
    return `${amount} ${cur}`
  }
}

/**
 * 页面级金额展示唯一入口：空值给占位符 '-'，其余全部交给 formatMoney。
 * 任何 composable / 页面都不许再自己拼 `${amount} ${currency}`——口径必须只有一处。
 */
export const formatMoneyOrDash = (amount: unknown, currency: unknown, locale: string): string => {
  if (amount === null || amount === undefined || amount === '') return '-'
  return formatMoney(String(amount), String(currency ?? ''), locale)
}
