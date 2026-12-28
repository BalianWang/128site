export type PaymentDeviceKind = 'desktop' | 'mobile'

export interface PaymentDeviceSignals {
  userAgent?: string
  maxTouchPoints?: number
  coarsePointer?: boolean
  finePointer?: boolean
}

const MOBILE_UA_TOKENS = [
  'iphone',
  'ipad',
  'ipod',
  'windows phone',
  'webos',
  'blackberry',
  'opera mini',
  'harmonyos',
] as const

function readUserAgent(): string {
  return typeof navigator !== 'undefined' ? navigator.userAgent : ''
}

function readMaxTouchPoints(): number {
  return typeof navigator !== 'undefined' ? navigator.maxTouchPoints : 0
}

function readPointerMatches(query: string): boolean | undefined {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return undefined
  }

  try {
    return window.matchMedia(query).matches
  } catch {
    return undefined
  }
}

function hasMobileUserAgent(userAgent: string): boolean {
  if (/android/i.test(userAgent) && /mobile/i.test(userAgent)) return true
  return MOBILE_UA_TOKENS.some(token => userAgent.includes(token))
}

/**
 * Resolves the payment device kind from explicit signals or the runtime
 * `navigator`/`matchMedia` defaults. Viewport width is intentionally not used.
 *
 * Android tablets (Android without `Mobile` and multiple touch points) are
 * classified as desktop before the generic coarse-pointer rule, even when
 * `coarsePointer` is true and `finePointer` is false.
 */
export function resolvePaymentDeviceKind(
  signals?: PaymentDeviceSignals,
): PaymentDeviceKind {
  const userAgent = signals?.userAgent ?? readUserAgent()
  const maxTouchPoints = signals?.maxTouchPoints ?? readMaxTouchPoints()
  const coarsePointer =
    signals?.coarsePointer ?? readPointerMatches('(pointer: coarse)')
  const finePointer =
    signals?.finePointer ?? readPointerMatches('(pointer: fine)')

  const normalizedUA = userAgent.toLowerCase()

  const isAndroidTablet =
    /android/i.test(normalizedUA) &&
    !/mobile/i.test(normalizedUA) &&
    maxTouchPoints > 1
  if (isAndroidTablet) return 'desktop'

  if (hasMobileUserAgent(normalizedUA)) return 'mobile'

  const isIPadOSDesktopUA =
    /macintosh|mac os x/i.test(normalizedUA) &&
    maxTouchPoints > 1 &&
    coarsePointer !== false
  if (isIPadOSDesktopUA) return 'mobile'

  if (coarsePointer === true && finePointer === false) return 'mobile'

  return 'desktop'
}
