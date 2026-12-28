import assert from 'node:assert/strict'
import test from 'node:test'
import { findFirstSelectableChannelId, resolveCheckoutChannel } from '../src/utils/checkoutChannel.ts'

const options = {
  channels: [{ id: 1 }, { id: 2 }],
  online: true,
  defaultId: 2,
  manual: false,
  current: null,
  disabled: (_channel: { id: number }) => false,
}

test('preselects only the configured channel after options load, preserving order', () => {
  assert.equal(resolveCheckoutChannel({ ...options, channels: [] }), null)
  assert.equal(resolveCheckoutChannel(options), 2)
  assert.deepEqual(options.channels.map(c => c.id), [1, 2])
  assert.equal(resolveCheckoutChannel({ ...options, defaultId: undefined }), null)
  assert.equal(resolveCheckoutChannel({ ...options, defaultId: 0, channels: [{ id: 1 }] }), null)
})

test('does not substitute another channel for an unavailable or out-of-range default', () => {
  assert.equal(resolveCheckoutChannel({ ...options, channels: [{ id: 1 }] }), null)
  assert.equal(resolveCheckoutChannel({ ...options, disabled: c => c.id === 2 }), null)
  assert.equal(resolveCheckoutChannel({ ...options, current: 2, online: false }), null)
})

test('keeps manual choices through refreshes and requires reselection after invalidation', () => {
  const manual = { ...options, current: 1, manual: true }
  assert.equal(resolveCheckoutChannel(manual), 1)
  assert.equal(resolveCheckoutChannel({ ...manual, disabled: c => c.id === 1 }), null)
  assert.equal(resolveCheckoutChannel({ ...manual, channels: [{ id: 2 }] }), null)
  assert.equal(resolveCheckoutChannel({ ...manual, current: null }), null)
})

test('non-manual selection falls back to fallbackId when defaultId is unavailable', () => {
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      defaultId: 1,
      fallbackId: 2,
      channels: [{ id: 2 }, { id: 3 }],
    }),
    2,
  )
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      channels: [{ id: 2 }, { id: 3 }],
      defaultId: 1,
      fallbackId: 2,
      disabled: c => c.id === 2,
    }),
    null,
  )
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      defaultId: 98,
      fallbackId: 99,
    }),
    null,
  )
})

test('prefers a valid defaultId over the first-selectable fallbackId', () => {
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      defaultId: 2,
      fallbackId: 1,
    }),
    2,
  )
})

test('non-manual selection with neither defaultId nor fallbackId usable returns null', () => {
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      channels: [{ id: 1 }],
      defaultId: 2,
      fallbackId: 3,
    }),
    null,
  )
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      disabled: c => c.id === 1 || c.id === 2,
      defaultId: 2,
      fallbackId: 1,
    }),
    null,
  )
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      defaultId: undefined,
      fallbackId: undefined,
    }),
    null,
  )
})

test('manual selection is never silently replaced by defaultId or fallbackId', () => {
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      manual: true,
      current: 1,
      defaultId: 2,
      fallbackId: 2,
      disabled: c => c.id === 1,
    }),
    null,
  )
  assert.equal(
    resolveCheckoutChannel({
      ...options,
      manual: true,
      current: 1,
      defaultId: 2,
      fallbackId: 2,
      channels: [{ id: 2 }],
    }),
    null,
  )
})

test('findFirstSelectableChannelId skips amount-disabled leading channels', () => {
  const channels = [{ id: 1 }, { id: 2 }, { id: 3 }]
  const disabled = (c: { id: number }) => c.id === 1

  assert.equal(findFirstSelectableChannelId(channels, disabled), 2)
  assert.equal(
    findFirstSelectableChannelId(channels, c => c.id !== 3),
    3,
  )
  assert.equal(
    findFirstSelectableChannelId(channels, () => true),
    null,
  )
  assert.equal(findFirstSelectableChannelId([], () => false), null)
})
