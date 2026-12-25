import assert from 'node:assert/strict'
import test from 'node:test'
import { join } from 'node:path'
import { readSource as read, walkVue } from './helpers/fsWalk.ts'

// templates / reseller 不在 classic 范围；views/Recharge* 属于另一分支
const ALLOW = [/(^|\/)(templates|reseller)(\/|$)/, /\/views\/Recharge/]

const classicVue = () => {
  const root = new URL('../src/', import.meta.url).pathname
  return [...walkVue(join(root, 'views')), ...walkVue(join(root, 'components'))]
    .filter((f) => !ALLOW.some((re) => re.test(f)))
}

test('classic code carries no ad-hoc tracking utilities', () => {
  // 前面带 : 的是 [.vault-tokens_&]:tracking-wider 这类模板作用域规则，必须保留
  const offenders = classicVue().filter((f) => /(?<![:\w-])tracking-(?:tighter|tight|wide)(?=["'\s])/.test(read(f)))
  assert.deepEqual(offenders, [])
})

test('classic code carries no oversized text steps', () => {
  const offenders = classicVue().filter((f) => /text-(?:4xl|5xl|6xl)\b/.test(read(f)))
  assert.deepEqual(offenders, [])
})

test('money and price modules own no typography', () => {
  assert.doesNotMatch(read(new URL('../src/utils/money.ts', import.meta.url)), /tracking-|letter-spacing/)
  for (const p of ['../src/utils/detailPrice.ts', '../src/components/product/ProductStage.vue']) {
    assert.doesNotMatch(read(new URL(p, import.meta.url)), /letter-spacing|letterSpacing/)
  }
})

test('footer keeps its four-column grid and reads the year as a number', () => {
  const footer = read(new URL('../src/components/Footer.vue', import.meta.url))
  assert.match(footer, /grid-cols-2 md:grid-cols-4/)
  assert.match(footer, /tabular-nums/)
})
