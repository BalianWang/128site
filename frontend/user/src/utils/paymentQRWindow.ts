export const QR_DISPLAY_WINDOW_MS = 3 * 60 * 1000

/**
 * Parses an ISO date string, numeric timestamp (ms), or numeric timestamp
 * string into a valid positive millisecond epoch.
 *
 * Go zero values such as `0001-01-01T00:00:00Z` parse to a negative epoch,
 * and NaN/Infinity/empty/invalid formats are rejected by the `> 0` check.
 */
function parseValidTimestamp(value: unknown): number | null {
  if (typeof value === 'number') {
    return Number.isFinite(value) && value > 0 ? value : null
  }

  if (typeof value === 'string') {
    const trimmed = value.trim()
    if (trimmed === '') return null

    const numeric = Number(trimmed)
    if (Number.isFinite(numeric)) {
      return numeric > 0 ? numeric : null
    }

    const parsed = Date.parse(trimmed)
    return Number.isFinite(parsed) && parsed > 0 ? parsed : null
  }

  return null
}

/**
 * Returns the QR code display deadline: payment creation time plus the
 * configured window, capped by the order expiry when it is valid.
 *
 * A missing or invalid creation time yields `null` — the order expiry is not
 * used as a fallback, and the current local time is never consulted.
 */
export function resolveQRDisplayDeadline(
  paymentCreatedAt: unknown,
  orderExpiresAt: unknown,
): number | null {
  const createdAt = parseValidTimestamp(paymentCreatedAt)
  if (createdAt === null) return null

  const deadline = createdAt + QR_DISPLAY_WINDOW_MS
  const orderExpiresAtMs = parseValidTimestamp(orderExpiresAt)

  return orderExpiresAtMs === null
    ? deadline
    : Math.min(deadline, orderExpiresAtMs)
}

/** Formats remaining milliseconds as `mm:ss`; `null` renders `-`. */
export function formatQRCountdown(remainingMs: number | null): string {
  if (remainingMs === null) return '-'
  if (remainingMs <= 0) return '00:00'

  const totalSeconds = Math.floor(remainingMs / 1000)
  const minutes = Math.floor(totalSeconds / 60)
  const seconds = totalSeconds % 60

  return `${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}`
}
