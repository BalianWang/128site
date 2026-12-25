import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

const view = (p: string) => read(new URL(`../src/views/${p}`, import.meta.url))

test('purchase flow is hairlines, not floating cards', () => {
  for (const page of ['Cart.vue', 'Checkout.vue', 'Payment.vue']) {
    assert.doesNotMatch(view(page), /theme-float/, `${page} still floats`)
  }
})

test('purchase flow pages open with a display heading', () => {
  for (const page of ['Cart.vue', 'Checkout.vue', 'Payment.vue']) {
    assert.match(view(page), /t-display/, `${page} has no display heading`)
  }
})

test('auth entry pages keep one hairline card', () => {
  for (const page of ['auth/Login.vue', 'auth/Register.vue', 'auth/Forgot.vue']) {
    const src = view(page)
    assert.match(src, /border-hairline/, `${page} lost its hairline card`)
    assert.doesNotMatch(src, /theme-float/, `${page} still floats`)
  }
})
