import assert from 'node:assert/strict'
import test from 'node:test'
import { join } from 'node:path'
import { readSource as read, srcDir, walkVue } from './helpers/fsWalk.ts'

const css = read(new URL('../src/style.css', import.meta.url))

function block(mode: 'light' | 'dark'): string {
  const from = css.indexOf(`/* === editorial:${mode}:begin ===`)
  const to = css.indexOf(`/* === editorial:${mode}:end ===`)
  assert.ok(from >= 0 && to > from, `missing editorial:${mode} block markers`)
  return css.slice(from, to)
}

test('classic light block paints paper white', () => {
  const light = block('light')
  for (const [token, value] of Object.entries({
    '--ui-bg-page': '#ffffff',
    '--ui-bg-elevated': '#ffffff',
    '--ui-bg-soft': '#f1f1f1',
    '--ui-bg-muted': '#e9e9ea',
    '--ui-text-primary': '#111114',
    '--ui-text-secondary': '#333333',
    '--ui-text-muted': '#6b6b73',
    '--ui-border': '#e5e7eb',
    '--ui-border-control': '#8e8e96',
    '--ui-accent': '#111114',
    '--ui-accent-hover': '#2b2b30',
    '--ui-focus-ring': '#3b82f6',
    '--ui-price-promotion': '#c93b00',
  })) {
    assert.match(light, new RegExp(`${token}:\\s*${value};`), `${token} missing in light block`)
  }
  assert.match(light, /body:not\(\.vault-tokens\):not\(\.atelier-tokens\)\s*\{/)
})

test('root palette stays untouched', () => {
  const root = css.slice(css.indexOf(':root {'), css.indexOf('\n.dark {'))
  assert.match(root, /--ui-bg-page:\s*#f5f5f7;/)
  assert.match(root, /--ui-accent:\s*#0071e3;/)
  assert.doesNotMatch(root, /#111114/)
})

test('base dark palette stays untouched', () => {
  // 只切到亮色块起点：新暗色块就插在 .dark{} 与 html{} 之间，不能被算进基线
  const dark = css.slice(css.indexOf('.dark {'), css.indexOf('/* === editorial:light:begin'))
  assert.match(dark, /--ui-bg-page:\s*#000000;/)
  assert.match(dark, /--ui-accent:\s*#0a84ff;/)
  assert.doesNotMatch(dark, /#0a0a0b/)
})

test('new tokens have neutral global defaults', () => {
  const root = css.slice(css.indexOf(':root {'), css.indexOf('\n.dark {'))
  assert.match(root, /--ui-border-control:\s*rgba\(0, 0, 0, 0\.12\);/)
  assert.match(root, /--ui-text-disabled:\s*#8e8e93;/)
})

test('document starts in the default locale, not english', () => {
  const html = read(new URL('../index.html', import.meta.url))
  assert.match(html, /<html lang="zh-CN">/)
})

function luminance(hex: string): number {
  const n = Number.parseInt(hex.replace('#', ''), 16)
  const channel = (v: number) => {
    const s = v / 255
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4
  }
  return 0.2126 * channel((n >> 16) & 255) + 0.7152 * channel((n >> 8) & 255) + 0.0722 * channel(n & 255)
}
function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x)
  return (hi + 0.05) / (lo + 0.05)
}

test('classic dark block is a true inversion', () => {
  const dark = block('dark')
  assert.match(dark, /--ui-bg-page:\s*#0a0a0b;/)
  assert.match(dark, /--ui-accent:\s*#f5f5f7;/)
  assert.match(dark, /--ui-text-on-accent:\s*#0a0a0b;/)
  assert.match(dark, /html\.dark body:not\(\.vault-tokens\):not\(\.atelier-tokens\)\s*\{/)
})

test('text pairs meet WCAG AA on both themes', () => {
  assert.ok(contrast('#111114', '#ffffff') >= 12)
  assert.ok(contrast('#6b6b73', '#ffffff') >= 4.5)
  assert.ok(contrast('#6b6b73', '#f1f1f1') >= 4.5)
  assert.ok(contrast('#c93b00', '#ffffff') >= 4.5)
  assert.ok(contrast('#8f8f98', '#0a0a0b') >= 4.5)
  assert.ok(contrast('#8e8e96', '#ffffff') >= 3)
  assert.ok(contrast('#6b6b73', '#0a0a0b') >= 3)
  assert.ok(contrast('#3b82f6', '#ffffff') >= 3)
  assert.ok(contrast('#60a5fa', '#0a0a0b') >= 3)
})
test('classic geometry is 6px cards, 28px dialogs', () => {
  const light = block('light')
  assert.match(light, /--ui-radius-sm:\s*6px;/)
  assert.match(light, /--ui-radius-md:\s*6px;/)
  assert.match(light, /--ui-radius-lg:\s*6px;/)
  assert.match(light, /--ui-radius-xl:\s*28px;/)
  assert.match(light, /--ui-section-gap:\s*5rem;/)
  assert.match(light, /--ui-shadow-1:\s*0 1px 2px rgba\(0, 0, 0, 0\.04\);/)
  // 弹窗/抽屉在 unlayered 段里 28px 重建，必须仍在亮色块之后覆盖
  const dialog = css.search(/:is\(\[role='dialog'\],\s*\[role='alertdialog'\]\)\s*\{[^}]*--ui-radius-xl:\s*28px;/)
  assert.ok(dialog > css.indexOf('/* === editorial:light:end ==='), 'dialog radius override lost')
})

test('root shadows stay untouched', () => {
  const root = css.slice(css.indexOf(':root {'), css.indexOf('\n.dark {'))
  assert.match(root, /--ui-shadow-1:\s*0 10px 24px -18px rgba\(0, 0, 0, 0\.26\);/)
})

test('focus ring is one solid outline, no soft glow chain', () => {
  const light = block('light')
  assert.match(light, /--ui-focus-ring:\s*#3b82f6;/)
  // 全局 outline 特异性已覆盖 wordmark，原蓝色光晕规则直接删掉
  assert.doesNotMatch(css, /\.theme-wordmark:focus-visible/)
  assert.match(css, /body:not\(\.vault-tokens\):not\(\.atelier-tokens\) :focus-visible\s*\{[^}]*outline:\s*2px solid var\(--ui-focus-ring\)/)
  assert.doesNotMatch(css, /--ui-focus-ring-soft/)
  assert.doesNotMatch(css, /ring-indigo-500/)
})

test('dead editorial leftovers are removed', () => {
  assert.doesNotMatch(css, /@keyframes theme-bounce-in/)
  assert.doesNotMatch(css, /\.theme-bounce-in\s*\{/)
  assert.doesNotMatch(css, /\.theme-price-(lg|sm)\s*\{[^}]*ui-monospace/)
  assert.doesNotMatch(css, /\.reseller-console\s*[,{]/)
})

test('html background follows the classic theme', () => {
  assert.match(css, /html:has\(body:not\(\.vault-tokens\):not\(\.atelier-tokens\)\)\s*\{[^}]*background-color:\s*#ffffff;/)
})

test('classic views and components have no oversized radius left', () => {
  const root = srcDir()
  // 白名单只有一类：views/Recharge* 属于另一分支（wigo/gpt-recharge）在改的页面，本分支不碰
  const whitelist: RegExp[] = [/\/views\/Recharge/]
  const offenders = [...walkVue(join(root, 'views')), ...walkVue(join(root, 'components'))]
    .filter((f) => !whitelist.some((re) => re.test(f)))
    .filter((f) => /rounded(-[trbl]{1,2})?-\[(1[6-9]|2[0-9]|3[0-9])px\]/.test(read(f)))
  assert.deepEqual(offenders, [])
})

const GEOMETRY_TOKEN = /^--ui-(?:radius|leading)-|^--ui-section-gap$/
const tokenNames = (mode: 'light' | 'dark'): string[] =>
  [...block(mode).matchAll(/(--[\w-]+)\s*:/g)].map((m) => m[1])

test('dark block declares every colour token the light block has', () => {
  // 只断言 3 个令牌曾让暗色漏键静默通过；这里要求：亮色的每个颜色令牌暗色都必须重声明
  const light = tokenNames('light').filter((k) => !GEOMETRY_TOKEN.test(k))
  const dark = new Set(tokenNames('dark'))
  assert.deepEqual(light.filter((k) => !dark.has(k)), [], 'dark block is missing a colour token')
  assert.ok(light.length >= 34, 'light block lost colour tokens')
})

test('geometry and type scale stay mode-independent', () => {
  // 几何/字号阶梯与明暗无关：暗色块刻意不重复，靠亮色块的选择器在 .dark 下继续命中
  const dark = new Set(tokenNames('dark'))
  for (const key of tokenNames('light').filter((k) => GEOMETRY_TOKEN.test(k))) {
    assert.ok(!dark.has(key), `${key} must not be duplicated in the dark block`)
  }
})

test('dark block carries the derived inversion values, not placeholders', () => {
  const dark = block('dark')
  for (const [token, value] of Object.entries({
    '--ui-bg-page': '#0a0a0b',
    '--ui-bg-elevated': '#141416',
    '--ui-text-primary': '#f4f4f5',
    '--ui-text-secondary': '#c9c9cf',
    '--ui-text-muted': '#8f8f98',
    '--ui-text-disabled': '#5f5f68',
    '--ui-border': 'rgba(255, 255, 255, 0.1)',
    '--ui-border-control': '#6b6b73',
    '--ui-accent': '#f5f5f7',
    '--ui-focus-ring': '#60a5fa',
    '--ui-success': '#3ccb7f',
    '--ui-warning': '#f5a524',
    '--ui-danger': '#ff6b5e',
    '--ui-info': '#84adff',
    '--ui-price-primary': '#f4f4f5',
    '--ui-price-promotion': '#ff8a65',
    '--ui-price-original': '#8f8f98',
  })) {
    assert.match(dark, new RegExp(`${token}:\\s*${value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')};`), `${token} wrong in dark block`)
  }
  assert.match(dark, /--ui-danger-soft:\s*rgba\(255, 107, 94, 0\.16\);/)
  assert.match(dark, /--ui-warning-soft:\s*rgba\(245, 165, 36, 0\.16\);/)
})

test('dark text and control pairs also meet WCAG AA / 3:1', () => {
  assert.ok(contrast('#f4f4f5', '#0a0a0b') >= 12)
  assert.ok(contrast('#c9c9cf', '#0a0a0b') >= 7)
  assert.ok(contrast('#8f8f98', '#0a0a0b') >= 4.5)
  assert.ok(contrast('#ff6b5e', '#0a0a0b') >= 4.5)
  assert.ok(contrast('#ff8a65', '#0a0a0b') >= 4.5)
  assert.ok(contrast('#6b6b73', '#0a0a0b') >= 3)
})
