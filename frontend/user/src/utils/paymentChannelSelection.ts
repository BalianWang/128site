import type { PaymentDeviceKind } from './paymentDevice.ts'

export interface DeviceFilterResult<T> {
  channels: T[]
  fallbackUsed: boolean
}

/**
 * Open string union: backend interaction modes are not closed, so arbitrary
 * future modes remain assignable while known literals keep autocomplete.
 */
export type PaymentInteractionMode =
  | 'qr'
  | 'redirect'
  | 'wap'
  | 'page'
  | 'balance'
  | (string & {})

export const QR_INTERACTION_MODES = new Set(['qr'])

export const REDIRECT_INTERACTION_MODES = new Set(['redirect', 'wap', 'page'])

function normalizeInteractionMode(mode: unknown): string {
  return String(mode ?? '').trim().toLowerCase()
}

/**
 * Filters payment channels for the current device.
 *
 * Desktop prefers the QR family, mobile prefers the redirect family
 * (`redirect`/`wap`/`page`). Neutral modes (missing/unknown, e.g. `balance`)
 * are always retained. When the primary family is empty but the other family
 * has channels, the other family is selected and `fallbackUsed` is true.
 * The original relative order is preserved and the input is not mutated.
 */
export function filterChannelsForDevice<T extends { interaction_mode?: unknown }>(
  channels: readonly T[],
  device: PaymentDeviceKind,
): DeviceFilterResult<T> {
  let qrCount = 0
  let redirectCount = 0

  for (const channel of channels) {
    const mode = normalizeInteractionMode(channel.interaction_mode)
    if (QR_INTERACTION_MODES.has(mode)) {
      qrCount += 1
    } else if (REDIRECT_INTERACTION_MODES.has(mode)) {
      redirectCount += 1
    }
  }

  const primaryIsQR = device === 'desktop'
  const primaryCount = primaryIsQR ? qrCount : redirectCount
  const secondaryCount = primaryIsQR ? redirectCount : qrCount
  const fallbackUsed = primaryCount === 0 && secondaryCount > 0

  const activeFamily: Set<string> | null =
    primaryCount > 0
      ? primaryIsQR
        ? QR_INTERACTION_MODES
        : REDIRECT_INTERACTION_MODES
      : fallbackUsed
        ? primaryIsQR
          ? REDIRECT_INTERACTION_MODES
          : QR_INTERACTION_MODES
        : null

  const filtered = channels.filter(channel => {
    const mode = normalizeInteractionMode(channel.interaction_mode)

    if (QR_INTERACTION_MODES.has(mode) || REDIRECT_INTERACTION_MODES.has(mode)) {
      return activeFamily !== null && activeFamily.has(mode)
    }

    // Neutral modes are retained regardless of device or fallback state.
    return true
  })

  return { channels: filtered, fallbackUsed }
}

/** Structured fallback signal; no analytics SDK is integrated yet. */
export function reportPaymentChannelFallback(
  device: PaymentDeviceKind,
  context: string,
): void {
  console.warn('[payment_channel_fallback]', { device, context })
}
