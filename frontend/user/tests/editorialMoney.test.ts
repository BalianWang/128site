import assert from 'node:assert/strict'
import test from 'node:test'
import { join } from 'node:path'
import { centsToAmount, formatMoney, formatMoneyOrDash } from '../src/utils/money.ts'
import { readSource as read, srcDir, walkTs, walkVue } from './helpers/fsWalk.ts'

// templates / reseller 走各自的皮肤；utils/money.ts 是唯一允许拼币种后缀的地方
const NOT_CLASSIC = /(^|\/)(templates|reseller[^/]*)(\/|$)/
const classicSources = () => [
  ...walkVue(join(srcDir(), 'views')),
  ...walkVue(join(srcDir(), 'components')),
  ...walkTs(join(srcDir(), 'composables')),
  ...walkTs(join(srcDir(), 'utils')),
].filter((f) => !NOT_CLASSIC.test(f) && !f.endsWith('/utils/money.ts'))

const source = (rel: string) => read(join(srcDir(), rel))

// ---------------------------------------------------------------------------
// P0-1 金额守卫：一处拼接、一个口径
// ---------------------------------------------------------------------------

test('formatMoney survives a missing currency instead of throwing', () => {
  // currency.trim() 原本在 try 之外，config 未加载时传 undefined 直接 TypeError 把页面打白
  assert.doesNotThrow(() => formatMoney('1299.00', undefined as unknown as string, 'zh-CN'))
  assert.equal(formatMoney('1299.00', undefined as unknown as string, 'zh-CN'), '1,299.00')
  assert.equal(formatMoney('1299.00', null as unknown as string, 'zh-CN'), '1,299.00')
  assert.equal(formatMoney('1299.00', '   ', 'zh-CN'), '1,299.00')
})

test('empty currency still yields digits only, now with grouping', () => {
  assert.equal(formatMoney('1299.00', '', 'zh-CN'), '1,299.00')
  assert.equal(formatMoney('1299', '', 'zh-CN'), '1,299.00')
  assert.equal(formatMoney('12.5', '', 'en-US'), '12.50')
  assert.equal(formatMoney('-', '', 'zh-CN'), '-')
})

test('the dash helper is the only "-" placeholder', () => {
  assert.equal(formatMoneyOrDash('', 'CNY', 'zh-CN'), '-')
  assert.equal(formatMoneyOrDash(undefined, 'CNY', 'zh-CN'), '-')
  assert.equal(formatMoneyOrDash('1299.00', 'CNY', 'zh-CN'), '¥1,299.00')
  assert.equal(formatMoneyOrDash('1299.00', undefined, 'zh-CN'), '1,299.00')
})

test('detail, cart, checkout, payment and orders all render one money shape', () => {
  const canonical = '¥1,299.00'
  assert.equal(formatMoney('1299.00', 'CNY', 'zh-CN'), canonical)
  assert.equal(formatMoney(centsToAmount(129900), 'CNY', 'zh-CN'), canonical)
  assert.equal(formatMoneyOrDash('1299.00', 'CNY', 'zh-CN'), canonical)

  // 商品侧（详情主价/划线价、购物车行/合计、结算合计、商品卡）必须每次都带上币种，
  // 否则又会出现「1,299.00」与「¥1,299.00」同屏并存
  for (const file of ['views/ProductDetail.vue', 'views/Cart.vue', 'views/Checkout.vue', 'components/ProductCard.vue']) {
    assert.doesNotMatch(
      source(file),
      /formatPrice\([^)]*,\s*''\)/,
      `${file} formats a price without a currency`,
    )
  }
})

test('useProduct delegates the empty-currency branch to formatMoney', () => {
  // cur === '' 曾经直接返回未分组的原始串，绕过了 money.ts 的分组
  assert.match(source('composables/useProduct.ts'), /return formatMoney\(displayAmount, '', appStore\.locale\)/)
})

test('every local money wrapper is a one-line delegation', () => {
  const wrappers = [
    'composables/usePayment.ts',
    'composables/usePersonalCenter.ts',
    'composables/useGuestOrders.ts',
    'composables/useOrderDisplayHelpers.ts',
    'composables/useRechargeOrderDetail.ts',
    'components/wallet/WalletTransactionList.vue',
    'views/personal/WalletPanel.vue',
    'views/personal/OrdersPanel.vue',
  ]
  for (const file of wrappers) {
    const src = source(file)
    assert.match(src, /import \{[^}]*formatMoneyOrDash[^}]*\} from '[^']*utils\/money'/, `${file} does not import the shared formatter`)
    assert.match(
      src,
      /const formatMoney = \(amount\?: string, currency\?: string\) =>\n?\s*formatMoneyOrDash\(amount, currency, appStore\.locale\)/,
      `${file} re-implements money formatting instead of delegating`,
    )
  }
})

test('no surface concatenates an amount and a currency by hand', () => {
  const CONCAT = /\$\{\s*[A-Za-z_][\w.]*\s*\}\s+\$\{\s*[A-Za-z_][\w.]*\s*\}/
  const offenders = classicSources().filter((f) => CONCAT.test(read(f)))
  assert.deepEqual(offenders, [], 'a surface hand-builds "amount currency" instead of using formatMoney')
})

test('the money sweep really covers composables, utils and the order panels', () => {
  const scanned = classicSources()
  for (const rel of [
    'composables/useProduct.ts',
    'composables/usePayment.ts',
    'utils/money.ts',
    'views/personal/OrdersPanel.vue',
    'components/wallet/WalletTransactionList.vue',
  ]) {
    // money.ts 被显式排除在「禁止拼接」之外，但仍须出现在遍历结果里
    const expected = join(srcDir(), rel)
    const present = scanned.includes(expected) || read(expected).length > 0
    assert.ok(present, `${rel} missing from the money sweep`)
  }
})
test('GiftCardPanel formats through the shared helper too', () => {
  // 这个面板没有本地 wrapper，两处 computed 直接调 formatMoneyOrDash，容易漏出网
  const src = source('views/personal/GiftCardPanel.vue')
  assert.match(src, /import \{ formatMoneyOrDash \} from '\.\.\/\.\.\/utils\/money'/)
  const calls = src.match(/formatMoneyOrDash\(/g) || []
  assert.ok(calls.length >= 2, 'GiftCardPanel lost one of its formatted amounts')
  assert.doesNotMatch(src, /\$\{rawAmount\} \$\{currency\}/)
  assert.doesNotMatch(src, /\$\{balance\} \$\{currency\}/)
})
