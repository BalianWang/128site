import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

const css = read(new URL('../src/style.css', import.meta.url))

test('typography roles exist with spec values', () => {
  assert.match(css, /\.t-display\s*\{[^}]*font-size:\s*clamp\(40px,\s*5\.2vw,\s*56px\)[^}]*letter-spacing:\s*-0\.03em/)
  assert.match(css, /\.t-heading-l\s*\{[^}]*font-size:\s*30px[^}]*font-weight:\s*600[^}]*letter-spacing:\s*0\.01em/)
  assert.match(css, /\.t-heading-m\s*\{[^}]*font-size:\s*22px[^}]*letter-spacing:\s*-0\.01em/)
  assert.match(css, /\.t-heading-s\s*\{[^}]*font-size:\s*18px/)
  assert.match(css, /\.t-body-lg\s*\{[^}]*font-size:\s*17px[^}]*line-height:\s*1\.65/)
  assert.match(css, /\.t-body\s*\{[^}]*font-size:\s*16px[^}]*line-height:\s*1\.55/)
  assert.match(css, /\.t-caption\s*\{[^}]*font-size:\s*13px/)
  assert.match(css, /\.t-num\s*\{[^}]*font-variant-numeric:\s*tabular-nums/)
})

test('chinese zeroes tracking, scoped to classic only', () => {
  const at = css.indexOf('html:lang(zh) body:not(.vault-tokens):not(.atelier-tokens)')
  assert.ok(at > 0, 'missing classic-scoped zh tracking rule')
  const zh = css.slice(at, css.indexOf('}', at))
  for (const sel of ['h1', 'h2', 'h3', 'h4', '.theme-wordmark-text', '.theme-price-lg', '.theme-price-sm',
    '.font-black', '.t-display', '.t-heading-l', '.t-heading-m', '.t-heading-s']) {
    assert.ok(zh.includes(sel), `${sel} missing from the scoped :lang(zh) selector list`)
  }
  assert.match(zh, /letter-spacing:\s*0/)
  // 默认语言就是 zh-CN，漏掉作用域会把 vault / atelier 的中文排版一起打平
  assert.doesNotMatch(css, /^:where\(:lang\(zh\)\)/m)
})

test('chinese body leading only widens prose roles, not captions', () => {
  assert.match(css, /:lang\(zh\) \.t-body-lg,[^{]*\.t-body\s*\{[^}]*line-height:\s*1\.72/)
  assert.match(css, /\.t-caption\s*\{[^}]*line-height:\s*1\.2/)
  assert.match(css, /\.t-label\s*\{[^}]*line-height:\s*1\.35/)
})

test('chinese line breaking avoids orphaned punctuation', () => {
  // blockquote 也在作用域内：证言墙是全站唯一的长文引用
  assert.match(css, /:lang\(zh\)[^{]*:is\(p,\s*li,\s*blockquote\)[^{]*\{[^}]*line-break:\s*strict/)
  assert.match(css, /\.t-display\s*\{[^}]*text-wrap:\s*balance/)
  assert.match(css, /\.t-heading-l\s*\{[^}]*text-wrap:\s*balance/)
})

test('document lang is bound to the locale through the existing head layer', () => {
  const store = read(new URL('../src/stores/app.ts', import.meta.url))
  assert.match(store, /htmlAttrs:\s*\{\s*lang:\s*computed\(\(\)\s*=>\s*locale\.value\)/)
})