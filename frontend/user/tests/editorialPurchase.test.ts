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

test('stock badges are tokenised, not raw tailwind palette', () => {
  // 库存徽章住在 composable 里，之前的颜色扫描只扫 .vue 才漏掉它
  const src = read(new URL('../src/composables/useProductDetail.ts', import.meta.url))
  const fn = src.slice(src.indexOf('const skuStockBadgeClass'), src.indexOf('const quantityEffectiveLimit'))
  assert.doesNotMatch(fn, /(?:slate|rose|amber|emerald)-\d{2,3}/)
  assert.match(fn, /border-danger\/40 bg-danger-soft text-danger/)
  assert.match(fn, /border-warning\/40 bg-warning-soft text-warning/)
  assert.match(fn, /border-success\/40 bg-success-soft text-success/)
  assert.match(fn, /border-hairline text-muted-foreground/)
  // 令牌自带明暗翻转，不靠 dark: 变体补
  assert.doesNotMatch(fn, /dark:/)
})

test('third-party login entries are text-type outline buttons at 52px', () => {
  const login = view('auth/Login.vue')
  for (const handler of ['startTelegramOidc', 'openTelegramMiniAppEntry']) {
    assert.match(
      login,
      new RegExp(`<Button[^>]*variant="outline"[^>]*size="2xl"[^>]*@click="${handler}"`),
      `${handler} is not an outline 52px button`,
    )
  }
  assert.doesNotMatch(login, /variant="secondary"[^>]*h-11/)
})

test('price renders carry the currency, so one screen shows one shape', () => {
  for (const page of ['ProductDetail.vue', 'Cart.vue', 'Checkout.vue']) {
    assert.doesNotMatch(view(page), /formatPrice\([^)]*,\s*''\)/, `${page} still renders a bare number`)
  }
  const card = read(new URL('../src/components/ProductCard.vue', import.meta.url))
  assert.doesNotMatch(card, /formatPrice\([^)]*,\s*''\)/)
  assert.match(card, /formatPrice\(price\.amount, siteCurrency\)/)
})
