import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource } from './helpers/fsWalk.ts'

test('navbar drops the scroll shadow and fixes its height', () => {
  const nav = readSource(new URL('../src/components/Navbar.vue', import.meta.url))
  assert.doesNotMatch(nav, /shadow-lg/)
  assert.match(nav, /h-16/)
})

test('footer keeps its three-column grid（联系入口占最宽一档）and gets a paper background', () => {
  const footer = readSource(new URL('../src/components/Footer.vue', import.meta.url))
  // 原为 4 等分栏；联系入口要并排放两张 40px 图标盒的卡，1/4 栏装不下，改成品牌/链接/联系三列并给联系最宽一档
  assert.match(footer, /grid-cols-2 gap-8 md:grid-cols-\[1\.5fr_1fr_1\.8fr\] md:gap-12/)
  assert.doesNotMatch(footer, /bg-card\/90/)
  // 页内 logo 与标签页图标解耦：footer 用品牌标，favicon.svg 只给浏览器标签页
  assert.match(footer, /brand-mark-ink\.svg/)
})

test('bottom nav uses a hairline and a foreground selected state', () => {
  const bottom = readSource(new URL('../src/components/MobileBottomNav.vue', import.meta.url))
  assert.match(bottom, /border-t/)
  assert.doesNotMatch(bottom, /shadow-(md|lg|xl)/)
  assert.match(bottom, /text-foreground/)
})