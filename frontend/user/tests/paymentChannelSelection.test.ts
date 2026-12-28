import assert from 'node:assert/strict'
import test from 'node:test'
import {
  QR_INTERACTION_MODES,
  REDIRECT_INTERACTION_MODES,
  filterChannelsForDevice,
  reportPaymentChannelFallback,
} from '../src/utils/paymentChannelSelection.ts'
import {
  findFirstSelectableChannelId,
  resolveCheckoutChannel,
} from '../src/utils/checkoutChannel.ts'

interface TestChannel {
  id: number
  interaction_mode?: unknown
}

const channel = (id: number, interaction_mode?: unknown): TestChannel => ({
  id,
  interaction_mode,
})

test('mode sets expose the qr and redirect families', () => {
  assert.deepEqual([...QR_INTERACTION_MODES], ['qr'])
  assert.deepEqual([...REDIRECT_INTERACTION_MODES].sort(), ['page', 'redirect', 'wap'])
})

test('desktop keeps qr family plus neutral channels in original order', () => {
  const channels = [
    channel(1, 'qr'),
    channel(2, 'redirect'),
    channel(3, 'wap'),
    channel(4, 'balance'),
    channel(5, undefined),
  ]

  const result = filterChannelsForDevice(channels, 'desktop')

  assert.equal(result.fallbackUsed, false)
  assert.deepEqual(
    result.channels.map(c => c.id),
    [1, 4, 5],
  )
  assert.deepEqual(result.channels, [channels[0], channels[3], channels[4]])
})

test('mobile keeps redirect family (including wap/page) plus neutral channels in original order', () => {
  const channels = [
    channel(1, 'qr'),
    channel(2, 'redirect'),
    channel(3, 'balance'),
    channel(4, 'wap'),
    channel(5, 'page'),
  ]

  const result = filterChannelsForDevice(channels, 'mobile')

  assert.equal(result.fallbackUsed, false)
  assert.deepEqual(
    result.channels.map(c => c.id),
    [2, 3, 4, 5],
  )
  assert.deepEqual(result.channels, [channels[1], channels[2], channels[3], channels[4]])
})

test('desktop falls back to redirect family when qr is empty and marks fallbackUsed', () => {
  const channels = [channel(1, 'balance'), channel(2, 'redirect'), channel(3, 'wap')]

  const result = filterChannelsForDevice(channels, 'desktop')

  assert.equal(result.fallbackUsed, true)
  assert.deepEqual(
    result.channels.map(c => c.id),
    [1, 2, 3],
  )
})

test('mobile falls back to qr when redirect family is empty and marks fallbackUsed', () => {
  const channels = [channel(1, 'balance'), channel(2, 'qr')]

  const result = filterChannelsForDevice(channels, 'mobile')

  assert.equal(result.fallbackUsed, true)
  assert.deepEqual(
    result.channels.map(c => c.id),
    [1, 2],
  )
})

test('empty channel list is not a fallback', () => {
  const result = filterChannelsForDevice([], 'desktop')
  assert.deepEqual(result.channels, [])
  assert.equal(result.fallbackUsed, false)
})

test('only neutral channels are kept without fallback', () => {
  const channels = [
    channel(1, 'balance'),
    channel(2, 'unknown_mode'),
    channel(3, ''),
    channel(4, null),
    channel(5, 42),
    channel(6),
  ]

  for (const device of ['desktop', 'mobile'] as const) {
    const result = filterChannelsForDevice(channels, device)
    assert.equal(result.fallbackUsed, false)
    assert.deepEqual(result.channels, channels)
  }
})

test('normalizes whitespace and case before grouping', () => {
  const channels = [
    channel(1, ' QR '),
    channel(2, 'WAP'),
    channel(3, ' ReDiReCt '),
    channel(4, ' Page '),
  ]

  const desktop = filterChannelsForDevice(channels, 'desktop')
  assert.equal(desktop.fallbackUsed, false)
  assert.deepEqual(desktop.channels.map(c => c.id), [1])

  const mobile = filterChannelsForDevice(channels, 'mobile')
  assert.equal(mobile.fallbackUsed, false)
  assert.deepEqual(mobile.channels.map(c => c.id), [2, 3, 4])
})

test('does not mutate the input and returns a new array', () => {
  const channels = [channel(1, 'qr'), channel(2, 'redirect'), channel(3, 'balance')]
  const snapshot = channels.map(c => ({ ...c }))

  const result = filterChannelsForDevice(channels, 'desktop')

  assert.notEqual(result.channels, channels)
  assert.deepEqual(channels, snapshot)
  assert.equal(channels[0], result.channels[0])
  assert.equal(channels[2], result.channels[1])
})

test('reportPaymentChannelFallback logs the structured warning', () => {
  const calls: unknown[][] = []
  const originalWarn = console.warn
  console.warn = ((...args: unknown[]) => {
    calls.push(args)
  }) as typeof console.warn

  try {
    reportPaymentChannelFallback('desktop', 'checkout')
  } finally {
    console.warn = originalWarn
  }

  assert.equal(calls.length, 1)
  assert.deepEqual(calls[0], [
    '[payment_channel_fallback]',
    { device: 'desktop', context: 'checkout' },
  ])
})

test('desktop falls back to redirect when the qr channel is closed (not delivered)', () => {
  // 后端关闭/下架 qr 渠道后，过滤结果只剩 redirect 族，fallbackUsed=true。
  const channels = [
    channel(2, 'redirect'),
    channel(3, 'balance'),
  ]

  const result = filterChannelsForDevice(channels, 'desktop')

  assert.equal(result.fallbackUsed, true)
  assert.deepEqual(result.channels.map(c => c.id), [2, 3])
})

test('neutral balance and missing interaction_mode survive every device fallback', () => {
  const channels = [
    channel(1, 'qr'),
    channel(2, 'balance'),
    channel(3),
  ]

  const desktop = filterChannelsForDevice(channels, 'desktop')
  assert.equal(desktop.fallbackUsed, false)
  assert.deepEqual(desktop.channels.map(c => c.id), [1, 2, 3])

  const mobile = filterChannelsForDevice(channels, 'mobile')
  // 移动主族（redirect）为空，qr 作为次族被整体回退；中性渠道仍保留。
  assert.equal(mobile.fallbackUsed, true)
  assert.deepEqual(mobile.channels.map(c => c.id), [1, 2, 3])
})

test('device-filtered list plus amount-disabled first channel resolves to the second via fallbackId', () => {
  const source = [
    { id: 1, interaction_mode: 'qr' },
    { id: 2, interaction_mode: 'qr' },
  ]
  const filtered = filterChannelsForDevice(source, 'desktop').channels
  const disabled = (c: { id: number }) => c.id === 1

  const firstSelectable = findFirstSelectableChannelId(filtered, disabled)
  assert.equal(firstSelectable, 2)

  const resolved = resolveCheckoutChannel({
    channels: filtered,
    current: null,
    manual: false,
    defaultId: 1,
    fallbackId: firstSelectable,
    online: true,
    disabled,
  })
  assert.equal(resolved, 2)
})

test('a manually chosen qr channel removed by device filtering is never replaced', () => {
  const filtered = filterChannelsForDevice(
    [channel(1, 'qr'), channel(2, 'redirect')],
    'mobile',
  ).channels

  const resolved = resolveCheckoutChannel({
    channels: filtered,
    current: 1,
    manual: true,
    defaultId: 2,
    fallbackId: 2,
    online: true,
    disabled: () => false,
  })

  assert.equal(resolved, null)
})
