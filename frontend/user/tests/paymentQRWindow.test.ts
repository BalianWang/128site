import assert from 'node:assert/strict'
import test from 'node:test'
import {
  QR_DISPLAY_WINDOW_MS,
  formatQRCountdown,
  resolveQRDisplayDeadline,
} from '../src/utils/paymentQRWindow.ts'

const createdAt = '2026-12-28T10:00:00Z'
const createdMs = Date.parse(createdAt)
const at = (iso: string) => Date.parse(iso)

test('deadline is created_at plus the 3 minute QR display window', () => {
  assert.equal(QR_DISPLAY_WINDOW_MS, 3 * 60 * 1000)
  assert.equal(
    resolveQRDisplayDeadline(createdAt, '2026-12-28T10:05:00Z'),
    at('2026-12-28T10:03:00Z'),
  )
})

test('order expiry earlier than the QR window caps the deadline', () => {
  assert.equal(
    resolveQRDisplayDeadline(createdAt, '2026-12-28T10:02:00Z'),
    at('2026-12-28T10:02:00Z'),
  )
})

test('order expiry later than the QR window does not extend it', () => {
  assert.equal(
    resolveQRDisplayDeadline(createdAt, '2026-12-28T10:10:00Z'),
    at('2026-12-28T10:03:00Z'),
  )
})

test('valid created_at with missing or invalid order expiry still uses created plus window', () => {
  assert.equal(resolveQRDisplayDeadline(createdAt, undefined), createdMs + QR_DISPLAY_WINDOW_MS)
  assert.equal(resolveQRDisplayDeadline(createdAt, null), createdMs + QR_DISPLAY_WINDOW_MS)
  assert.equal(
    resolveQRDisplayDeadline(createdAt, 'not-a-date'),
    createdMs + QR_DISPLAY_WINDOW_MS,
  )
  assert.equal(resolveQRDisplayDeadline(createdMs, undefined), createdMs + QR_DISPLAY_WINDOW_MS)
  assert.equal(
    resolveQRDisplayDeadline(String(createdMs), undefined),
    createdMs + QR_DISPLAY_WINDOW_MS,
  )
})

test('missing or invalid created_at returns null instead of falling back to order expiry', () => {
  const orderExpires = '2026-12-28T10:30:00Z'
  for (const invalidCreated of [
    undefined,
    null,
    '',
    '   ',
    'not-a-date',
    Number.NaN,
    Number.POSITIVE_INFINITY,
    Number.NEGATIVE_INFINITY,
    0,
    -1,
    '0001-01-01T00:00:00Z',
    true,
    {},
  ]) {
    assert.equal(
      resolveQRDisplayDeadline(invalidCreated, orderExpires),
      null,
      `created_at=${String(invalidCreated)} should be invalid`,
    )
  }
})

test('both timestamps missing or invalid returns null', () => {
  assert.equal(resolveQRDisplayDeadline(undefined, undefined), null)
  assert.equal(resolveQRDisplayDeadline(null, null), null)
  assert.equal(resolveQRDisplayDeadline('bad', 'also-bad'), null)
  assert.equal(
    resolveQRDisplayDeadline('0001-01-01T00:00:00Z', '0001-01-01T00:00:00Z'),
    null,
  )
})

test('formatQRCountdown renders null, zero, negative and floored second boundaries', () => {
  assert.equal(formatQRCountdown(null), '-')
  assert.equal(formatQRCountdown(0), '00:00')
  assert.equal(formatQRCountdown(-1), '00:00')
  assert.equal(formatQRCountdown(-999_999), '00:00')
  assert.equal(formatQRCountdown(59_000), '00:59')
  assert.equal(formatQRCountdown(60_000), '01:00')
  assert.equal(formatQRCountdown(180_000), '03:00')
  assert.equal(formatQRCountdown(180_500), '03:00')
})

test('refresh uses the new payment created_at and still respects order expiry', () => {
  const initialCreatedAt = '2026-12-28T10:00:00Z'
  const refreshedCreatedAt = '2026-12-28T10:03:00Z'
  const orderExpiresAt = '2026-12-28T10:10:00Z'

  assert.equal(
    resolveQRDisplayDeadline(initialCreatedAt, orderExpiresAt),
    at('2026-12-28T10:03:00Z'),
  )
  assert.equal(
    resolveQRDisplayDeadline(refreshedCreatedAt, orderExpiresAt),
    at('2026-12-28T10:06:00Z'),
  )
  assert.equal(
    resolveQRDisplayDeadline(refreshedCreatedAt, '2026-12-28T10:04:00Z'),
    at('2026-12-28T10:04:00Z'),
  )
})
