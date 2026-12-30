import { describe, expect, it } from 'vitest'
import { messages } from './index'

const leafPaths = (value: unknown, prefix = ''): string[] => {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    return prefix ? [prefix] : []
  }

  return Object.entries(value as Record<string, unknown>).flatMap(([key, child]) =>
    leafPaths(child, prefix ? `${prefix}.${key}` : key),
  )
}

describe('admin i18n 键完整性', () => {
  const localeEntries = Object.entries(messages)
  const baselineKeys = new Set(leafPaths(messages['zh-CN']))

  it('三种语言的叶子键集合完全一致', () => {
    for (const [locale, dictionary] of localeEntries) {
      const keys = new Set(leafPaths(dictionary))
      expect(keys.size, `${locale} key count`).toBe(baselineKeys.size)
      expect([...keys].sort()).toEqual([...baselineKeys].sort())
    }
  })

  it.each([
    ['admin.products.confirmInternalTestSKUTitle', []],
    ['admin.products.confirmInternalTestSKUDescription', []],
    ['admin.products.confirmInternalTestSKUConfirm', []],
    ['admin.products.errors.skuCodeRequired', ['index']],
    ['admin.products.errors.skuCodeUnsupported', ['code']],
    ['admin.products.errors.skuCodeDuplicate', ['code']],
    ['admin.products.errors.skuPriceInvalid', ['index']],
    ['admin.products.errors.skuAffiliateRateInvalid', ['index']],
    ['admin.products.errors.skuNeedActive', []],
    ['admin.products.errors.skuInternalTestNotAllowed', []],
    ['admin.products.errors.skuInternalTestRecodeRejected', ['code']],
  ])('MOCK001 相关文案在所有语言中存在且插值完整：%s', (key, placeholders) => {
    for (const [locale, dictionary] of localeEntries) {
      const value = key
        .split('.')
        .reduce<unknown>((current, segment) => {
          if (current && typeof current === 'object') {
            return (current as Record<string, unknown>)[segment]
          }
          return undefined
        }, dictionary)

      expect(typeof value, `${locale}:${key}`).toBe('string')
      expect(String(value).trim(), `${locale}:${key}`).not.toBe('')
      for (const placeholder of placeholders) {
        expect(String(value), `${locale}:${key} placeholder {${placeholder}}`).toContain(
          `{${placeholder}}`,
        )
      }
    }
  })
})
