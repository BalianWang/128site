import assert from 'node:assert/strict'
import test from 'node:test'
import { formatMoney } from '../src/utils/money.ts'
import { splitPrice } from '../src/templates/atelier/utils/price.ts'

test('money uses the locale symbol and grouping', () => {
  assert.match(formatMoney('1299.00', 'CNY', 'zh-CN'), /^¥1,299\.00$/)
  assert.doesNotMatch(formatMoney('1299.00', 'CNY', 'zh-CN'), /CNY/)
  assert.match(formatMoney('1299.00', 'USD', 'en-US'), /^\$1,299\.00$/)
})

test('currency-less branch groups digits and keeps two decimals', () => {
  // 主价格只显示数字、币种单独排版；分组必须在这里补上，atelier 的 splitPrice 也吃这支
  assert.equal(formatMoney('1299.00', '', 'zh-CN'), '1,299.00')
  assert.equal(formatMoney('1299.5', '', 'en-US'), '1,299.50')
  assert.equal(formatMoney('-', '', 'zh-CN'), '-')
})

test('money degrades instead of throwing on hostile input', () => {
  assert.equal(formatMoney('n/a', 'CNY', 'zh-CN'), 'n/a CNY')
  assert.equal(formatMoney('12.00', 'NOT_A_CODE', 'zh-CN'), '12.00 NOT_A_CODE')
})

test('atelier can still split the currency-less number', () => {
  // atelier 的主价格靠 splitPrice 把整数/小数拆成两种字号，分组逗号不能破坏拆分
  assert.deepEqual(splitPrice(formatMoney('1299.00', '', 'zh-CN')), { int: '1,299', dec: '00' })
})
