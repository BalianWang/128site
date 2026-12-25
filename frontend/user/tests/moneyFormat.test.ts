import assert from 'node:assert/strict'
import test from 'node:test'
import { formatMoney } from '../src/utils/money.ts'

test('money uses the locale symbol and grouping', () => {
  assert.match(formatMoney('1299.00', 'CNY', 'zh-CN'), /^¥1,299\.00$/)
  assert.doesNotMatch(formatMoney('1299.00', 'CNY', 'zh-CN'), /CNY/)
  assert.match(formatMoney('1299.00', 'USD', 'en-US'), /^\$1,299\.00$/)
})

test('money degrades instead of throwing on hostile input', () => {
  assert.equal(formatMoney('1299.00', '', 'zh-CN'), '1299.00')
  assert.equal(formatMoney('n/a', 'CNY', 'zh-CN'), 'n/a CNY')
  assert.equal(formatMoney('12.00', 'NOT_A_CODE', 'zh-CN'), '12.00 NOT_A_CODE')
})
