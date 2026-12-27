import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import {
  clipboardReadable,
  resolveClipboardSession,
  sessionExpired,
} from '../src/utils/sessionCredential.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

const LOCALES = ['zh-CN', 'zh-TW', 'en-US']
/** 剪贴板回填相关键：三语必须齐备，缺一条就是英文界面蹦中文。 */
const CLIPBOARD_KEYS = ['openSessionButton', 'pasteButton', 'pasteSuccess', 'pasteEmpty', 'pasteDenied', 'pasteInvalid']

const b64url = (obj: unknown) =>
  Buffer.from(JSON.stringify(obj)).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')

/** 造一个三段式 accessToken；expOffsetSec 为正即未过期。 */
const sessionWithExp = (expOffsetSec: number) =>
  JSON.stringify({ accessToken: `h.${b64url({ exp: 1_700_000_000 + expOffsetSec })}.s` })

// 固定「现在」，让过期判定不随跑用例的时钟漂移。
const NOW_MS = 1_700_000_000_000

test('剪贴板内容为空时不填，提示先去复制', () => {
  for (const empty of ['', '   ', '\n\t ', null, undefined, 42, {}, []]) {
    const got = resolveClipboardSession(empty, NOW_MS)
    assert.equal(got.text, '', `${JSON.stringify(empty)} 不该被填进输入框`)
    assert.equal(got.error, 'gptRecharge.pasteEmpty')
  }
})

test('有效会话：原样填入（去掉首尾空白与换行）且不报错', () => {
  const session = sessionWithExp(3600)
  const got = resolveClipboardSession(`\n  ${session}\n\n`, NOW_MS)
  assert.equal(got.text, session)
  assert.equal(got.error, null)
  // 复制时常见的行尾换行不该让校验失败
  assert.equal(sessionExpired(got.text, NOW_MS), false)
})

test('不是有效会话时仍然填入，但立刻标出无效/过期', () => {
  const cases = [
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
    const got = resolveClipboardSession(raw, NOW_MS)
    assert.equal(got.text, raw.trim(), `${raw} 应该照原样填进去，让买家看到自己复制到了什么`)
    assert.equal(got.error, 'gptRecharge.pasteInvalid', `${raw} 应该被判为无效会话`)
  }
})

test('过期判定按 exp 严格比较，边界不放过', () => {
  const atNow = JSON.stringify({ accessToken: `h.${b64url({ exp: NOW_MS / 1000 })}.s` })
  assert.equal(sessionExpired(atNow, NOW_MS), true, '恰好到期的会话算过期')
  const oneSecondLater = JSON.stringify({ accessToken: `h.${b64url({ exp: NOW_MS / 1000 + 1 })}.s` })
  assert.equal(sessionExpired(oneSecondLater, NOW_MS), false)
})

test('浏览器是否支持读剪贴板：只认 readText 是函数', () => {
  assert.equal(clipboardReadable({ clipboard: { readText: () => '' } }), true)
  assert.equal(clipboardReadable({ clipboard: {} }), false)
  assert.equal(clipboardReadable({ clipboard: { readText: 'x' } }), false)
  assert.equal(clipboardReadable({}), false)
  assert.equal(clipboardReadable(undefined), false)
  assert.equal(clipboardReadable(null), false)
})

test('剪贴板相关文案三语齐备且非空', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge
    for (const key of CLIPBOARD_KEYS) {
      const value = block[key]
      assert.equal(typeof value, 'string', `${loc} 缺 gptRecharge.${key}`)
      assert.ok(value.trim().length > 0, `${loc} 的 gptRecharge.${key} 是空的`)
    }
    // 提示要讲清两步，别只剩一句「打开会话页」
    assert.ok(/剪贴板|剪貼簿|clipboard/i.test(block.sessionHint), `${loc} 的 sessionHint 没提到剪贴板`)
    assert.ok(/复制|複製|copy/i.test(block.sessionHint), `${loc} 的 sessionHint 没讲复制这一步`)
  }
})