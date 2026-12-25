import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

const src = (p: string) => read(new URL(`../src/${p}`, import.meta.url))

const navConfig = src('composables/useNavConfig.ts')
const footerConfig = src('composables/useFooterConfig.ts')
const navbar = src('components/Navbar.vue')
const bottomNav = src('components/MobileBottomNav.vue')

test('modules are switched off in one place, not scattered as template flags', () => {
  assert.match(navConfig, /export const siteModules = \{[\s\S]*?cart: false,/)
})

test('the product centre is gone from the top nav and the footer quick links', () => {
  // 商品中心彻底下线：不再靠开关兜着，两条入口直接不生成
  for (const [name, source] of [['useNavConfig', navConfig], ['useFooterConfig', footerConfig]] as const) {
    assert.doesNotMatch(source, /siteModules\.products/, `${name} still gates a products entry`)
    assert.doesNotMatch(source, /path: '\/products'/, `${name} still pushes the product centre`)
  }
})

test('cart entry disappears from both navbar and bottom tabs', () => {
  assert.match(navbar, /v-if="siteModules\.cart"/)
  assert.doesNotMatch(bottomNav, /to="\/cart"|path: '\/cart'/)
  assert.doesNotMatch(bottomNav, /path: '\/products'/)
})

test('add-to-cart is not offered while the cart module is off', () => {
  // 购物车入口收起后，「加入购物车」会把商品丢进一个任何人都到不了的车里——一起藏
  assert.match(src('views/ProductDetail.vue'), /<Button v-if="siteModules\.cart"[^>]*@click="addToCart"/)
  assert.match(src('components/product/ProductMobileBar.vue'), /v-if="siteModules\.cart"[^>]*\$emit\('addToCart'\)/)
  assert.match(src('components/ProductQuickBuy.vue'), /v-if="siteModules\.cart"[\s\S]{0,200}handleAddToCart/)
})

test('routes stay registered so shared links do not 404', () => {
  const router = src('router/index.ts')
  assert.match(router, /path: '\/products'/)
  assert.match(router, /path: '\/cart'/)
})