import assert from 'node:assert/strict'
import test from 'node:test'
import { classicVue as allClassicVue, readSource as read } from './helpers/fsWalk.ts'

// templates / reseller 不在 classic 范围；views/Recharge* 属于另一分支
const ALLOW = [/(^|\/)(templates|reseller)(\/|$)/, /\/views\/Recharge/]

const classicVue = () => allClassicVue().filter((f) => !ALLOW.some((re) => re.test(f)))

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

test('footer keeps its three-column grid and reads the year as a number', () => {
  const footer = read(new URL('../src/components/Footer.vue', import.meta.url))
  assert.match(footer, /grid-cols-2 gap-8 md:grid-cols-\[1\.5fr_1fr_1\.8fr\] md:gap-12/)
  assert.match(footer, /tabular-nums/)
})
