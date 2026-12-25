import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

const css = read(new URL('../src/style.css', import.meta.url))
const atelier = read(new URL('../src/templates/atelier/styles/atelier.css', import.meta.url))
const vault = read(new URL('../src/templates/vault/styles/vault.css', import.meta.url))

const editorialBlock = (mode: 'light' | 'dark'): string => {
  const from = css.indexOf(`/* === editorial:${mode}:begin`)
  const to = css.indexOf(`/* === editorial:${mode}:end`)
  assert.ok(from >= 0 && to > from, `missing editorial:${mode} block`)
  return css.slice(from, to)
}

// ---------------------------------------------------------------------------
// P0-2.1 Card 阴影：vault 的 About / Legal / BlogDetail / ErrorBoundary 内容卡
// 靠 Card 基类的 shadow 浮起来；classic 则必须仍是扁平卡片。
// 判据：基类复原 + classic 把 shadow 真正消费的变量压平 + 两套模板不覆盖该变量。
// ---------------------------------------------------------------------------

test('Card base class keeps the shadow the protected templates rely on', () => {
  const card = read(new URL('../src/components/ui/card/Card.vue', import.meta.url))
  assert.match(card, /'rounded-xl border bg-card text-card-foreground shadow'/)
})

test('the shadow utility is bound to --ui-shadow-2, and classic flattens exactly that', () => {
  // 先确认工具类实际消费哪个变量，再确认 classic 压平的正是它——不然「压平」压的是空气
  assert.match(css, /\.shadow,\s*\.shadow-md\s*\{\s*box-shadow:\s*var\(--ui-shadow-2\)\s*!important;/)
  assert.match(
    editorialBlock('light'),
    /--ui-shadow-2:\s*0 4px 6px rgba\(0, 0, 0, 0\.02\), 0 0 2px rgba\(0, 0, 0, 0\.05\);/,
  )
  assert.match(
    editorialBlock('dark'),
    /--ui-shadow-2:\s*0 6px 14px rgba\(0, 0, 0, 0\.45\);/,
  )
})

test('vault and atelier keep their own --ui-shadow-2 instead of inheriting the classic flattening', () => {
  // classic 的压平值写在 body:not(.vault-tokens):not(.atelier-tokens) 里，两套模板天然免疫；
  // vault 不覆盖 --ui-shadow-2 即回到 :root 原值（改前就是这个值），atelier 映射到自己的变量。
  assert.doesNotMatch(vault, /--ui-shadow-2\s*:/)
  assert.match(atelier, /--ui-shadow-2:\s*var\(--at-shadow-card-hover\);/)
})

// ---------------------------------------------------------------------------
// P0-2.2 加购徽标弹跳：classic 删掉了 .theme-bounce-in 与 @keyframes，
// 但 AtelierLayout 仍在绑定它 —— 必须由 atelier.css 自持。
// ---------------------------------------------------------------------------

test('atelier owns the cart-badge bounce that classic no longer provides', () => {
  assert.match(read(new URL('../src/templates/atelier/layout/AtelierLayout.vue', import.meta.url)), /'theme-bounce-in': cartBounce/)
  assert.match(atelier, /@keyframes atelier-bounce-in\s*\{[\s\S]*?50% \{ transform: scale\(1\.25\); \}/)
  assert.match(atelier, /\.atelier-scope \.theme-bounce-in\s*\{[^}]*animation: atelier-bounce-in/)
  assert.match(atelier, /@media \(prefers-reduced-motion: reduce\)\s*\{[^}]*\.atelier-scope \.theme-bounce-in \{ animation: none; \}/)
  // classic 侧仍然是删干净的，别把死代码又搬回来
  assert.doesNotMatch(css, /@keyframes theme-bounce-in/)
  assert.doesNotMatch(css, /\.theme-bounce-in\s*\{/)
})

// ---------------------------------------------------------------------------
// P0-2.3 焦点环：primitives 不再自带 ring 之后，三套模板都必须各自有一条 outline。
// ---------------------------------------------------------------------------

test('each template keeps exactly one keyboard focus ring', () => {
  // classic：全局实色 outline
  assert.match(css, /body:not\(\.vault-tokens\):not\(\.atelier-tokens\) :focus-visible\s*\{[^}]*outline:\s*2px solid var\(--ui-focus-ring\)/)
  // vault：外壳自己的 outline（原有，未改动）
  assert.match(vault, /\.vault-scope :focus-visible \{ outline: 2px solid var\(--red\); outline-offset: 2px; \}/)
  // atelier：原本没有，本次补上，颜色取自己的品牌令牌
  assert.match(atelier, /\.atelier-scope :focus-visible\s*\{[^}]*outline: 2px solid var\(--at-brand\);[^}]*outline-offset: 2px;/)
})

// ---------------------------------------------------------------------------
// P0-2.4 控件描边令牌：outline 变体改指 --ui-border-control，
// vault / atelier 必须各自钉回自己的控件边框色，而不是回落到 :root 的中性灰。
// ---------------------------------------------------------------------------

test('both protected templates define --ui-border-control', () => {
  assert.match(vault, /--ui-border-control:\s*var\(--ui-border\);/, 'vault falls back to the classic control border')
  assert.match(atelier, /--ui-border-control:\s*var\(--ui-border\);/, 'atelier falls back to the classic control border')
  // 令牌是 var 间接引用，暗色会随各自 --ui-border 自动翻转，无需在暗色块重复
  const atelierDark = atelier.slice(atelier.indexOf('.dark .atelier-scope'), atelier.indexOf('/* ---------- 外壳根布局'))
  assert.doesNotMatch(atelierDark, /--ui-border-control\s*:/)
})