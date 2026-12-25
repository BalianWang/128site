import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

const readJson = (p: string) => JSON.parse(read(new URL(p, import.meta.url)))
const flat = (o: any, prefix = ''): string[] =>
  Object.entries(o).flatMap(([k, v]) =>
    typeof v === 'object' && v !== null ? flat(v, `${prefix}${k}.`) : [`${prefix}${k}`])

test('existing home copy survives and three locales agree on the new keys', () => {
  const zh = readJson('../src/i18n/locales/zh-CN.json')
  for (const key of ['hero', 'stats', 'featured', 'cta', 'latest']) {
    assert.ok(zh.home[key], `home.${key} was dropped — a second top-level "home" key probably overwrote it`)
  }
  const locales = ['zh-CN', 'zh-TW', 'en-US'].map((l) => flat(readJson(`../src/i18n/locales/${l}.json`)))
  const pick = (keys: string[]) => keys.filter((k) => /^home\.(plans|evidence|faq)\./.test(k)).sort()
  assert.deepEqual(pick(locales[1]), pick(locales[0]))
  assert.deepEqual(pick(locales[2]), pick(locales[0]))
  assert.ok(pick(locales[0]).length >= 20)
  // 扁平结构：不再出现 home.plans.items.*
  assert.ok(!pick(locales[0]).some((k) => k.startsWith('home.plans.items.')))
})

test('home renders hero → plans → catalog → evidence → faq → cta', () => {
  const home = read(new URL('../src/views/Home.vue', import.meta.url))
  const order = ['home-hero', 'home-plans', 'home-catalog', 'home-evidence', 'home-faq', 'home-cta-band']
    .map((id) => home.indexOf(`id="${id}"`))
  assert.ok(order.every((i) => i >= 0), 'missing a section id')
  assert.deepEqual([...order].sort((a, b) => a - b), order)
})

test('plan cards never invent a price and use as-child links', () => {
  const card = read(new URL('../src/components/PlanCard.vue', import.meta.url))
  assert.match(card, /plans\.priceTbd/)
  assert.doesNotMatch(card, /[$¥]\s?\d/)
  assert.match(card, /as-child/)
})

test('no dead section-heading class left behind', () => {
  const css = read(new URL('../src/style.css', import.meta.url))
  assert.doesNotMatch(css, /\.theme-section-heading/)
  assert.doesNotMatch(read(new URL('../src/views/Home.vue', import.meta.url)), /theme-section-heading/)
})

test('product pages use editorial type roles and a visible list heading', () => {
  const products = read(new URL('../src/views/Products.vue', import.meta.url))
  assert.match(products, /t-display/)
  const detail = read(new URL('../src/views/ProductDetail.vue', import.meta.url))
  assert.match(detail, /t-(display|heading-l)/)
  for (const src of [products, detail]) {
    assert.doesNotMatch(src, /text-(4xl|5xl)/)
  }
})

test('plan benefits stay non-empty string arrays in every locale', () => {
  // Home 用 tm(取长度) + t(key.index) 渲染；数组结构一旦被改成字符串或对象就会静默渲染空列表
  for (const loc of ['zh-CN', 'zh-TW', 'en-US']) {
    const home = readJson(`../src/i18n/locales/${loc}.json`).home
    for (const plan of ['plus', 'pro20', 'pro50']) {
      const benefits = home.plans[plan].benefits
      assert.ok(Array.isArray(benefits), `${loc}/${plan} benefits is not an array`)
      assert.ok(benefits.length >= 3, `${loc}/${plan} has too few benefits`)
      assert.ok(benefits.every((b: unknown) => typeof b === 'string' && b.length > 0), `${loc}/${plan} has an empty benefit`)
    }
  }
})

test('home hero never disappears when no banner is configured', () => {
  const home = read(new URL('../src/views/Home.vue', import.meta.url))
  // 新装未配 banner 时整段 v-if 掉会连 h1、主张、CTA 一起消失
  assert.doesNotMatch(home, /id="home-hero"[^>]*v-if=/)
  assert.match(home, /v-else-if="bannerCount === 0"/)
  const from = home.indexOf('v-else-if="bannerCount === 0"')
  assert.ok(from > 0, 'fallback branch not found')
  const fallback = home.slice(from, from + 1200)
  assert.match(fallback, /bg-\[#111114\]/, 'fallback lost the ink panel')
  assert.match(fallback, /\/favicon\.svg/, 'fallback lost the Ai brand mark')
  assert.match(fallback, /t\('home\.hero\.title'\)/)
  assert.match(fallback, /t\('home\.hero\.subtitle'\)/)
  assert.match(fallback, /to="\/products"/, 'fallback lost its primary CTA')
})

test('both hero variants title with the display role', () => {
  const home = read(new URL('../src/views/Home.vue', import.meta.url))
  const h1s = home.match(/<h1[^>]*>/g) || []
  assert.equal(h1s.length, 2, 'expected one h1 per hero variant')
  for (const tag of h1s) assert.match(tag, /class="[^"]*t-display/, `${tag} is not a display heading`)
  // 本地 .hero-title 死样式随 t-display 迁移删除
  assert.doesNotMatch(home, /\.hero-title\s*\{/)
  assert.doesNotMatch(home, /text-2xl font-bold text-white/)
})

test('the hero fallback copies existing keys instead of inventing new ones', () => {
  const zh = readJson('../src/i18n/locales/zh-CN.json').home.hero
  for (const key of ['title', 'subtitle', 'cta']) {
    assert.ok(typeof zh[key] === 'string' && zh[key].length > 0, `home.hero.${key} missing`)
  }
})
