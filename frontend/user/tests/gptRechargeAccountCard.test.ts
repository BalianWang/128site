/**
 * 账号确认卡文案守卫：三语 accountCard.* 键必须齐备且非空、不留 TODO/占位；
 * 日期走 i18n 插值（{date}），en-US 不许出现 lifetime 类扩展承诺。
 */
import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'

const readJson = (rel: string) => JSON.parse(readFileSync(new URL(rel, import.meta.url), 'utf8'))

const LOCALES = ['zh-CN', 'zh-TW', 'en-US']
const CARD_KEYS = [
  'title',
  'canRecharge',
  'activeSubscription',
  'statusUnknown',
  'expiresAt',
  'expiredAt',
  'noSubscription',
  'planUnknown',
  'probing',
  'activeBlocked',
  'unavailableWarning',
  'unavailableHint',
]

test('账号确认卡文案三语齐备且非空，无 TODO / 占位符', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge.accountCard
    assert.ok(block, `${loc} 缺 gptRecharge.accountCard 段`)
    for (const key of CARD_KEYS) {
      const value = block[key]
      assert.equal(typeof value, 'string', `${loc} 缺 accountCard.${key}`)
      assert.ok(value.trim().length > 0, `${loc} accountCard.${key} 是空串`)
      assert.ok(!/TODO|TBD|占位|xxx|待补/i.test(value), `${loc} accountCard.${key} 含占位符`)
    }
    // 到期 / 已过期两条必须带 {date} 插值，日期不在前端拼成中文语序
    assert.ok(block.expiresAt.includes('{date}'), `${loc} expiresAt 缺 {date} 插值`)
    assert.ok(block.expiredAt.includes('{date}'), `${loc} expiredAt 缺 {date} 插值`)
    // 在订拦截文案必须带套餐名插值，套餐名由前端取真实快照填入
    assert.ok(block.activeBlocked.includes('{plan}'), `${loc} activeBlocked 缺 {plan} 插值`)
  }
})

test('en-US 确认卡文案不使用 lifetime 之类扩展承诺', () => {
  const en = readJson('../src/i18n/locales/en-US.json').gptRecharge.accountCard
  for (const key of CARD_KEYS) {
    assert.ok(
      !/lifetime|forever|permanent/i.test(en[key]),
      `en-US accountCard.${key} 出现了超出套餐口径的扩展承诺`,
    )
  }
})
