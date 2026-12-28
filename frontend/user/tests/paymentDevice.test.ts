import assert from 'node:assert/strict'
import test from 'node:test'
import { resolvePaymentDeviceKind } from '../src/utils/paymentDevice.ts'

const desktopChromeUA =
  'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36'
const iphoneUA =
  'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1'
const androidMobileUA =
  'Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36'
const androidTabletUA =
  'Mozilla/5.0 (Linux; Android 14; SM-X710) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36'
const ipadDesktopUA =
  'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15'

test('desktop browser without mobile signals resolves to desktop', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: desktopChromeUA,
      maxTouchPoints: 0,
      coarsePointer: false,
      finePointer: true,
    }),
    'desktop',
  )
})

test('mobile UA tokens resolve to mobile', () => {
  assert.equal(resolvePaymentDeviceKind({ userAgent: iphoneUA }), 'mobile')
  assert.equal(resolvePaymentDeviceKind({ userAgent: androidMobileUA }), 'mobile')

  for (const token of [
    'Windows Phone 10.0',
    'WebOS/5.0',
    'BlackBerry; BB10',
    'Opera Mini/80.0',
    'HarmonyOS 4.0',
  ]) {
    assert.equal(
      resolvePaymentDeviceKind({ userAgent: `Mozilla/5.0 ${token}` }),
      'mobile',
      token,
    )
  }
})

test('Android mobile UA stays mobile even when pointer signals look like coarse desktop', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: androidMobileUA,
      maxTouchPoints: 5,
      coarsePointer: false,
      finePointer: true,
    }),
    'mobile',
  )
})

test('iPadOS desktop UA with touch and coarse pointer resolves to mobile', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: ipadDesktopUA,
      maxTouchPoints: 5,
      coarsePointer: true,
      finePointer: false,
    }),
    'mobile',
  )
})

test('iPadOS desktop UA with explicit fine pointer is desktop', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: ipadDesktopUA,
      maxTouchPoints: 5,
      coarsePointer: false,
      finePointer: true,
    }),
    'desktop',
  )
})

test('touch desktop with non-mobile UA and fine pointer is desktop without viewport width', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: desktopChromeUA,
      maxTouchPoints: 5,
      coarsePointer: false,
      finePointer: true,
    }),
    'desktop',
  )
})

test('Android tablet exception wins over the generic coarse-pointer mobile rule', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: androidTabletUA,
      maxTouchPoints: 5,
      coarsePointer: true,
      finePointer: false,
    }),
    'desktop',
  )
})

test('Android non-mobile UA without multiple touch points falls through to pointer rule', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: androidTabletUA,
      maxTouchPoints: 1,
      coarsePointer: true,
      finePointer: false,
    }),
    'mobile',
  )
})

test('generic coarse pointer without fine pointer resolves to mobile', () => {
  assert.equal(
    resolvePaymentDeviceKind({
      userAgent: desktopChromeUA,
      maxTouchPoints: 1,
      coarsePointer: true,
      finePointer: false,
    }),
    'mobile',
  )
})

test('missing signals do not throw and fall back to runtime defaults', () => {
  assert.ok(['desktop', 'mobile'].includes(resolvePaymentDeviceKind()))
  assert.ok(['desktop', 'mobile'].includes(resolvePaymentDeviceKind({})))
})
