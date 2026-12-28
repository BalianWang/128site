import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'

const locales = ['zh-CN', 'zh-TW', 'en-US'] as const
const newKeys = [
  'qrRefreshTitle',
  'qrRefreshDesc',
  'qrRefreshAction',
  'qrExpiredTitle',
  'qrExpiredDesc',
  'reorder',
  'qrFallbackLink',
  'qrWindowHint',
] as const

const readPayment = (locale: string) => {
  const root = JSON.parse(
    readFileSync(new URL(`../src/i18n/locales/${locale}.json`, import.meta.url), 'utf8'),
  ) as { payment?: Record<string, unknown> }
  assert.ok(root.payment && typeof root.payment === 'object', `${locale} 缺少 payment 对象`)
  return root.payment
}

test('三套支付语言包包含 8 个新增二维码/重下单文案', () => {
  for (const locale of locales) {
    const payment = readPayment(locale)
    for (const key of newKeys) {
      const value = payment[key]
      assert.equal(typeof value, 'string', `${locale}.payment.${key} 必须是非空字符串`)
      assert.ok(String(value).trim().length > 0, `${locale}.payment.${key} 不能为空`)
    }
  }
})

test('二维码窗口文案保留 {minutes} 插值', () => {
  for (const locale of locales) {
    const value = String(readPayment(locale).qrWindowHint)
    assert.ok(value.includes('{minutes}'), `${locale}.payment.qrWindowHint 缺少 {minutes}`)
  }
})

test('旧订单过期和取消文案仍被保留', () => {
  for (const locale of locales) {
    const payment = readPayment(locale)
    for (const key of ['orderExpired', 'orderCanceled'] as const) {
      assert.equal(typeof payment[key], 'string', `${locale}.payment.${key} 必须保留`)
      assert.ok(String(payment[key]).trim().length > 0, `${locale}.payment.${key} 不能为空`)
    }
  }
})
