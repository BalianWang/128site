import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import { inspectSessionCredential, sessionExpired } from '../src/utils/sessionCredential.ts'
import { SESSION_SAMPLE_JSON } from '../src/constants/sessionSample.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

const LOCALES = ['zh-CN', 'zh-TW', 'en-US']
/** 会话凭据区块的键：四步操作说明 + 输入框占位 + 会话页按钮，三语必须齐备，缺一条就是英文界面蹦中文。 */
const SESSION_KEYS = [
  'sessionStep1',
  'sessionStep2',
  'sessionStep3',
  'sessionStep4',
  'sessionPlaceholder',
  'openSessionButton',
]
/** 授权说明固定两条（consentPoint1/consentPoint2），多的键一律视为残留。 */
const CONSENT_KEYS = ['consentCheck', 'consentPoint1', 'consentPoint2']
/** QQ 弹层一行式链接块（LinkCopyRow）的键：三语都要有，缺一条会让复制按钮变成无名按钮。 */
const CONTACT_LINK_KEYS = ['qqLinkLabel', 'copyLink', 'qqCopied']
/** 旧的大胶囊按钮文案键，下线后三语都不许残留。 */
const REMOVED_CONTACT_KEYS = ['qqCopy']
/**
 * 已下线的键，三语都不许再出现：
 * - 剪贴板按钮那批（paste*）；
 * - consentPoint3/4（授权说明只留两条）；
 * - sessionHint —— 旧的单段箭头文案，已被 sessionStep1..4 取代，留着就是孤立键。
 */
const REMOVED_KEYS = [
  'pasteButton', 'pasteSuccess', 'pasteEmpty', 'pasteDenied', 'pasteInvalid',
  'consentPoint3', 'consentPoint4', 'sessionHint',
  'sessionSampleShow', 'sessionSampleHide',
]

const b64url = (obj: unknown) =>
  Buffer.from(JSON.stringify(obj)).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')

/**
 * 造一段"形状正确"的会话：与后端 ParseSessionJSON 同一套必填口径
 * （user.email / account.id / accessToken / sessionToken）。
 * expOffsetSec 为正即未过期。
 */
const sessionWithExp = (expOffsetSec: number) =>
  JSON.stringify({
    accessToken: `h.${b64url({ exp: 1_700_000_000 + expOffsetSec })}.s`,
    sessionToken: 'fake-session-token',
    user: { email: 'buyer@example.com' },
    account: { id: 'acct-fake' },
  })

// 固定「现在」，让过期判定不随跑用例的时钟漂移。
const NOW_MS = 1_700_000_000_000

test('有效会话：首尾换行空白不影响判定（复制时常见的行尾换行）', () => {
  const session = sessionWithExp(3600)
  assert.equal(sessionExpired(session.trim(), NOW_MS), false)
  assert.equal(sessionExpired(`\n  ${session}\n\n`.trim(), NOW_MS), false)
})

test('本地分类器：空/非 JSON/缺字段/缺 exp/已过期各给具体结论，不只是"无效"', () => {
  const cases: Array<[string, string]> = [
    ['', 'empty'],
    ['   ', 'empty'],
    ['not json at all', 'malformed'],
    ['[]', 'malformed'],
    ['null', 'malformed'],
    ['"a string"', 'malformed'],
    [JSON.stringify({ accessToken: '' }), 'incomplete'],
    [JSON.stringify({ accessToken: 'no-dots' }), 'incomplete'],
    // 必填齐全但 accessToken 不是三段式 / 中段没有数字 exp
    [JSON.stringify({ accessToken: 'a.b', sessionToken: 't', user: { email: 'a@b.c' }, account: { id: 'x' } }), 'malformed'],
    [JSON.stringify({ accessToken: `h.${b64url({})}.s`, sessionToken: 't', user: { email: 'a@b.c' }, account: { id: 'x' } }), 'malformed'],
    [sessionWithExp(-60), 'expired'],
  ]
  for (const [raw, issue] of cases) {
    const verdict = inspectSessionCredential(raw, NOW_MS)
    assert.equal(verdict.kind, 'issue', `${JSON.stringify(raw)} 应被判为有问题的会话`)
    assert.equal((verdict as { issue: string }).issue, issue, `${JSON.stringify(raw)} 的分类`)
  }
  // 同一段好会话：结论是 ok，并带上 exp
  const good = inspectSessionCredential(sessionWithExp(3600), NOW_MS)
  assert.equal(good.kind, 'ok')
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
  const withExp = (exp: number) =>
    JSON.stringify({
      accessToken: `h.${b64url({ exp })}.s`,
      sessionToken: 'fake-session-token',
      user: { email: 'buyer@example.com' },
      account: { id: 'acct-fake' },
    })
  assert.equal(sessionExpired(withExp(NOW_MS / 1000), NOW_MS), true, '恰好到期的会话算过期')
  assert.equal(sessionExpired(withExp(NOW_MS / 1000 + 1), NOW_MS), false)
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
    // 操作说明是四步流程，每步各管一件事；顺序不许打乱（第 1 步登录 → 第 2 步进会话页 → 第 3 步全选复制 → 第 4 步粘贴）
    assert.ok(/登录|登入|signed in|sign in/i.test(block.sessionStep1), `${loc} 第 1 步没讲先登录 ChatGPT`)
    assert.ok(/ChatGPT/.test(block.sessionStep1), `${loc} 第 1 步没点名 ChatGPT`)
    assert.ok(/会话页|會話頁|session page/i.test(block.sessionStep2), `${loc} 第 2 步没讲进会话页`)
    assert.ok(/按钮|按鈕|button/i.test(block.sessionStep2), `${loc} 第 2 步没指向按钮`)
    // 第 2 步引用的按钮名必须和按钮本身一致，否则"照着点"点不到。
    // 只按"去掉空白后包含"比较：正文里刻意保留了不带空格的写法（“进入ChatGPT会话页”），
    // 按钮标签则有空格（进入 ChatGPT 会话页），两者指的是同一个名字，不许被当成两回事。
    const squeeze = (text: string) => text.replace(/\s+/g, '')
    assert.ok(
      squeeze(block.sessionStep2).includes(squeeze(block.openSessionButton)),
      `${loc} 第 2 步引用的按钮名与 openSessionButton 不一致`,
    )
    for (const combo of ['Ctrl+A', 'Ctrl+C']) {
      assert.ok(block.sessionStep3.includes(combo), `${loc} 第 3 步缺 Windows 快捷键 ${combo}`)
    }
    for (const mac of ['⌘+A', '⌘+C']) {
      assert.ok(block.sessionStep3.includes(mac), `${loc} 第 3 步缺 Mac 快捷键 ${mac}`)
    }
    assert.ok(!/\bCmd\b/.test(block.sessionStep3), `${loc} 第 3 步把 ⌘ 换成了 Cmd`)
    assert.ok(/Windows/i.test(block.sessionStep3) && /Mac/i.test(block.sessionStep3), `${loc} 第 3 步没分别标出 Windows / Mac`)
    assert.ok(/复制|複製|copy/i.test(block.sessionStep3), `${loc} 第 3 步没讲复制`)
    assert.ok(/粘贴|貼上|paste/i.test(block.sessionStep4), `${loc} 第 4 步没讲粘贴`)
    assert.ok(/下方|下方|below/i.test(block.sessionStep4), `${loc} 第 4 步没指向下方输入框`)
    for (const combo of ['Ctrl+V', '⌘+V']) {
      assert.ok(block.sessionStep4.includes(combo), `${loc} 第 4 步缺快捷键 ${combo}`)
    }
    assert.ok(!/\bCmd\b/.test(block.sessionStep4), `${loc} 第 4 步把 ⌘ 换成了 Cmd`)
    // 占位引导语讲清"整页、完整"，并指向后面的示例（示例本体是跨语言共用的一份常量）
    assert.ok(/全部|整頁|整页|entire|full/i.test(block.sessionPlaceholder), `${loc} 的 sessionPlaceholder 没强调全部内容`)
    assert.ok(/示例|範例|Example/i.test(block.sessionPlaceholder), `${loc} 的 sessionPlaceholder 没引出示例`)
    assert.ok(!block.sessionPlaceholder.includes('{'), `${loc} 的 sessionPlaceholder 里塞了 JSON（会把 vue-i18n 消息编译坏）`)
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

test('示例会话是完整形态、但值全部假化：可直接读成一段 JSON', () => {
  const sample = JSON.parse(SESSION_SAMPLE_JSON) as Record<string, any>
  for (const key of ['WARNING_BANNER', 'accessToken', 'account', 'user', 'authProvider', 'expires', 'sessionToken']) {
    assert.ok(key in sample, `示例缺字段 ${key}`)
  }
  assert.match(sample.account.id, /^0{8}-0{4}-4000-8000-0{12}$/)
  assert.match(sample.user.email, /@example\.com$/)
  // token 只剩 header 开头 + 省略号：解不出真实账号，也换不出任何凭据
  assert.ok(sample.accessToken.endsWith('fake-signature'))
  assert.equal(sample.sessionToken, 'eyJhbGciOiJkaXIi…')
  // 结构性守卫：不出现真实邮箱域 / IP / 外链 / 可用长密文（这样也不必把真实值本身写进仓库）
  assert.ok(!/@gmail\.com/.test(SESSION_SAMPLE_JSON))
  assert.ok(!/\b\d{1,3}(\.\d{1,3}){3}\b/.test(SESSION_SAMPLE_JSON))
  assert.ok(!/https?:\/\//.test(SESSION_SAMPLE_JSON))
  assert.ok(!/[A-Za-z0-9_-]{40,}/.test(sample.sessionToken))
})
