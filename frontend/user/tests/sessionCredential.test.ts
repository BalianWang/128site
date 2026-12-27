import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import { sessionExpired } from '../src/utils/sessionCredential.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

const LOCALES = ['zh-CN', 'zh-TW', 'en-US']
/** 会话凭据区块的键：三语必须齐备，缺一条就是英文界面蹦中文。 */
const SESSION_KEYS = ['sessionHint', 'sessionPlaceholder', 'openSessionButton']
/** 授权说明固定两条（consentPoint1/consentPoint2），多的键一律视为残留。 */
const CONSENT_KEYS = ['consentCheck', 'consentPoint1', 'consentPoint2']
/** QQ 弹层一行式链接块（LinkCopyRow）的键：三语都要有，缺一条会让复制按钮变成无名按钮。 */
const CONTACT_LINK_KEYS = ['qqLinkLabel', 'copyLink', 'qqCopied']
/** 旧的大胶囊按钮文案键，下线后三语都不许残留。 */
const REMOVED_CONTACT_KEYS = ['qqCopy']
/** 已下线的「从剪贴板粘贴」按钮相关键，三语都不许再出现。 */
const REMOVED_KEYS = ['pasteButton', 'pasteSuccess', 'pasteEmpty', 'pasteDenied', 'pasteInvalid', 'consentPoint3', 'consentPoint4']

const b64url = (obj: unknown) =>
  Buffer.from(JSON.stringify(obj)).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')

/** 造一个三段式 accessToken；expOffsetSec 为正即未过期。 */
const sessionWithExp = (expOffsetSec: number) =>
  JSON.stringify({ accessToken: `h.${b64url({ exp: 1_700_000_000 + expOffsetSec })}.s` })

// 固定「现在」，让过期判定不随跑用例的时钟漂移。
const NOW_MS = 1_700_000_000_000

test('有效会话：首尾换行空白不影响判定（复制时常见的行尾换行）', () => {
  const session = sessionWithExp(3600)
  assert.equal(sessionExpired(session.trim(), NOW_MS), false)
  assert.equal(sessionExpired(`\n  ${session}\n\n`.trim(), NOW_MS), false)
})

test('提交前校验：不是有效会话一律判过期（空/非 JSON/缺字段/已过期）', () => {
  const cases = [
    '',
    '   ',
    '{}',
    'not json at all',
    '[]',
    'null',
    '"a string"',
    JSON.stringify({ accessToken: '' }),
    JSON.stringify({ accessToken: 'no-dots' }),
    JSON.stringify({ accessToken: 'a.b' }),
    JSON.stringify({ accessToken: `h.${b64url({})}.s` }), // 缺 exp
    sessionWithExp(-60), // 已过期
  ]
  for (const raw of cases) {
    assert.equal(sessionExpired(raw, NOW_MS), true, `${JSON.stringify(raw)} 应被判为过期/无效`)
  }
})

test('过期判定按 exp 严格比较，边界不放过', () => {
  const atNow = JSON.stringify({ accessToken: `h.${b64url({ exp: NOW_MS / 1000 })}.s` })
  assert.equal(sessionExpired(atNow, NOW_MS), true, '恰好到期的会话算过期')
  const oneSecondLater = JSON.stringify({ accessToken: `h.${b64url({ exp: NOW_MS / 1000 + 1 })}.s` })
  assert.equal(sessionExpired(oneSecondLater, NOW_MS), false)
})

test('会话凭据与授权说明的文案三语齐备且非空', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge
    for (const key of [...SESSION_KEYS, ...CONSENT_KEYS]) {
      const value = block[key]
      assert.equal(typeof value, 'string', `${loc} 缺 gptRecharge.${key}`)
      assert.ok(value.trim().length > 0, `${loc} 的 gptRecharge.${key} 是空的`)
    }
    // 勾选文案与未勾选报错都指向"下面说明"（紧邻的两条），不再出现「上述授权说明」这类指代不明的旧措辞。
    // 两个键必须一起守：只改 consentCheck 而漏掉 consentRequired，会出现"同意下面说明"与
    // "请先勾选授权说明"自相矛盾（发布前复审 I-1 就是这么漏的）。
    for (const key of ['consentCheck', 'consentRequired'] as const) {
      assert.ok(/下面|below/i.test(block[key]), `${loc} 的 ${key} 没指向下方说明`)
      assert.ok(!/上述|above/i.test(block[key]), `${loc} 的 ${key} 残留「上述/above」旧措辞`)
      assert.ok(!/授权说明|授權說明|authorization terms/i.test(block[key]), `${loc} 的 ${key} 残留「授权说明/authorization terms」旧措辞`)
    }
    // 提示讲清三步：先登录/打开会话页 → 复制 → 粘贴到下方输入框
    assert.ok(/会话页|會話頁|session page/i.test(block.sessionHint), `${loc} 的 sessionHint 没讲打开会话页`)
    assert.ok(/复制|複製|copy/i.test(block.sessionHint), `${loc} 的 sessionHint 没讲复制这一步`)
    assert.ok(/粘贴|貼上|paste/i.test(block.sessionHint), `${loc} 的 sessionHint 没讲粘贴到输入框`)
    assert.ok(/下方|下方|below/i.test(block.sessionHint), `${loc} 的 sessionHint 没指向下方输入框`)
  }
})

test('授权说明只有两条，且第二条写明 30 天质保与按使用天数质保', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge
    // 条数守卫：第 3/4 条不许复活
    assert.equal(block.consentPoint3, undefined, `${loc} 残留 consentPoint3`)
    assert.equal(block.consentPoint4, undefined, `${loc} 残留 consentPoint4`)
    // 第 1 条：不保存、不泄露
    assert.ok(/不保存|不儲存|not stored/i.test(block.consentPoint1), `${loc} 第 1 条没讲不保存`)
    assert.ok(/不泄露|不洩露|not disclosed/i.test(block.consentPoint1), `${loc} 第 1 条没讲不泄露`)
    // 第 2 条：30 天质保 + 按使用天数 + 滥用封号不保
    assert.ok(/30\s*-?\s*(day|天)/i.test(block.consentPoint2), `${loc} 第 2 条没写 30 天质保`)
    assert.ok(/使用天数|使用天數|unused days/i.test(block.consentPoint2), `${loc} 第 2 条没写按使用天数质保`)
    assert.ok(/滥用|濫用|abuse/i.test(block.consentPoint2), `${loc} 第 2 条没写滥用不保`)
    // en 不许出现「终身」这类扩展承诺
    if (loc === 'en-US') {
      assert.ok(!/lifetime|forever|permanent/i.test(block.consentPoint2), 'en-US 第 2 条出现了超出 30 天的承诺')
    }
  }
})

test('已下线的剪贴板按钮文案三语都不残留', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge
    for (const key of REMOVED_KEYS) {
      assert.equal(block[key], undefined, `${loc} 残留 gptRecharge.${key}`)
    }
  }
})

test('QQ 弹层链接块：三语标签/复制按钮名/已复制反馈齐备，旧大胶囊文案不残留', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).contactQr
    for (const key of CONTACT_LINK_KEYS) {
      assert.equal(typeof block[key], 'string', `${loc} 缺 contactQr.${key}`)
      assert.ok(block[key].trim().length > 0, `${loc} 的 contactQr.${key} 是空的`)
    }
    for (const key of REMOVED_CONTACT_KEYS) {
      assert.equal(block[key], undefined, `${loc} 残留 contactQr.${key}`)
    }
    // 提示语只讲「扫码 / 点链接」两件事，不再教用户「复制再手动添加」
    assert.ok(/扫|掃|scan/i.test(block.qqHint), `${loc} 的 qqHint 没讲扫码`)
    assert.ok(/链接|連結|link/i.test(block.qqHint), `${loc} 的 qqHint 没讲点链接`)
    assert.ok(!/复制|複製|copy/i.test(block.qqHint), `${loc} 的 qqHint 还在讲复制`)
    // 复制按钮的无障碍名必须短且是动作短语，不能是"复制加好友链接"这种旧长文案
    assert.ok(!/加好友链接|加好友連結|add-friend link/i.test(block.copyLink), `${loc} 的 copyLink 仍是旧长文案`)
  }
})
