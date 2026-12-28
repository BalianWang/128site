import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

import { SUPPORTED_LOCALES } from '../src/constants/locales.ts'

/**
 * 三语语言包必须同构：任何新增/删除键都必须三语一起动。
 *
 * 背景：本批改动里既有「四步说明」重写（sessionStep1..4 替换 sessionHint），也有新键
 * （codeTtlHint / planRestock / home.plans.subtitle 等）。漏翻一语的症状是运行时直接显示
 * 原始 key，光靠页面用例很难发现，所以这里把「键集合完全一致」钉成数据断言
 * （解析 JSON 比较键路径，不是对源码做正则匹配）。
 */

const readJson = (locale: string) =>
  JSON.parse(readFileSync(new URL(`../src/i18n/locales/${locale}.json`, import.meta.url), 'utf8'))

const keyPaths = (node: unknown, prefix = ''): string[] => {
  if (node === null || typeof node !== 'object' || Array.isArray(node)) return prefix ? [prefix] : []
  return Object.entries(node as Record<string, unknown>).flatMap(([key, value]) =>
    keyPaths(value, prefix ? `${prefix}.${key}` : key),
  )
}

const lookup = (root: unknown, path: string): unknown =>
  path.split('.').reduce<unknown>((node, key) => {
    if (node === null || typeof node !== 'object') return undefined
    return (node as Record<string, unknown>)[key]
  }, root)

test('三语语言包的键集合完全一致（无漏翻、无孤儿）', () => {
  assert.ok(SUPPORTED_LOCALES.length >= 3, `expected at least 3 locales, got ${SUPPORTED_LOCALES.join(',')}`)
  const [reference, ...rest] = SUPPORTED_LOCALES
  const referenceKeys = new Set(keyPaths(readJson(reference)))
  assert.ok(referenceKeys.size > 1000, `reference locale ${reference} looks truncated: ${referenceKeys.size} keys`)

  for (const locale of rest) {
    const keys = new Set(keyPaths(readJson(locale)))
    const missing = [...referenceKeys].filter((key) => !keys.has(key)).sort()
    const extra = [...keys].filter((key) => !referenceKeys.has(key)).sort()
    assert.deepEqual(missing, [], `${locale} 缺失 ${missing.length} 个键（示例：${missing.slice(0, 5).join(', ')}）`)
    assert.deepEqual(extra, [], `${locale} 多出 ${extra.length} 个键（示例：${extra.slice(0, 5).join(', ')}）`)
  }
})

test('验证码有效期提示三语齐备，且都带 {minutes} 占位符', () => {
  for (const locale of SUPPORTED_LOCALES) {
    const bundle = readJson(locale)
    for (const key of ['auth.common.codeTtlHint', 'auth.common.codeTtlHintOne'] as const) {
      const value = lookup(bundle, key)
      assert.equal(typeof value, 'string', `${locale} 缺 ${key}`)
      assert.ok(String(value).includes('{minutes}'), `${locale}/${key} 缺 {minutes} 占位符：${String(value)}`)
    }
  }
  // 单数键只服务于 1 分钟：英文必须写 "minute"，不能是 "minutes"
  // （注意占位符本身是 {minutes}，所以只比较占位符后面的量词）
  const one = String(lookup(readJson('en-US'), 'auth.common.codeTtlHintOne'))
  const many = String(lookup(readJson('en-US'), 'auth.common.codeTtlHint'))
  assert.ok(one.includes('{minutes} minute.'), `en-US 单数文案应写 minute：${one}`)
  assert.ok(!one.includes('{minutes} minutes'), `en-US 单数文案不能写 minutes：${one}`)
  assert.ok(many.includes('{minutes} minutes'), `en-US 复数文案应写 minutes：${many}`)
})