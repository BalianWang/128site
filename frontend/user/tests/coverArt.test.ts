import assert from 'node:assert/strict'
import test from 'node:test'
import { coverArtStyle } from '../src/lib/coverArt.ts'
import { readSource } from './helpers/fsWalk.ts'

test('same seed renders the same cover', () => {
  assert.deepEqual(coverArtStyle('sku-123'), coverArtStyle('sku-123'))
})

test('empty seed falls back deterministically instead of collapsing everything', () => {
  assert.deepEqual(coverArtStyle(''), coverArtStyle(undefined))
})

test('covers spread across the palette', () => {
  const accents = new Set(Array.from({ length: 60 }, (_, i) => coverArtStyle(`sku-${i}`).accent))
  assert.ok(accents.size >= 4, `expected >=4 accents, got ${accents.size}`)
})

test('product card title adopts the shared heading role', () => {
  // .t-heading-s 的唯一落点：卡片标题。没有落点的角色类不进样式表（见 O3 收口）
  const card = readSource(new URL('../src/components/ProductCard.vue', import.meta.url))
  assert.match(card, /t-heading-s/)
})

test('gradient is multi-layer radial and never empty', () => {
  const { backgroundImage } = coverArtStyle('anything')
  assert.match(backgroundImage, /radial-gradient/)
  assert.ok(backgroundImage.split('radial-gradient').length >= 3)
})
