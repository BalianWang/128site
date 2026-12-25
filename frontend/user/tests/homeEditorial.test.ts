import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

const readJson = (p: string) => JSON.parse(read(new URL(p, import.meta.url)))
const flat = (o: any, prefix = ''): string[] =>
  Object.entries(o).flatMap(([k, v]) =>
    typeof v === 'object' && v !== null ? flat(v, `${prefix}${k}.`) : [`${prefix}${k}`])

test('existing home copy survives and three locales agree on the new keys', () => {
  const zh = readJson('../src/i18n/locales/zh-CN.json')
  for (const key of ['hero', 'stats', 'featured', 'latest']) {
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

test('home ends at the FAQ and keeps no leftover closing CTA', () => {
  const home = read(new URL('../src/views/Home.vue', import.meta.url))
  const order = ['home-hero', 'home-plans', 'home-evidence', 'home-faq']
    .map((id) => home.indexOf(`id="${id}"`))
  assert.ok(order.every((i) => i >= 0), 'missing a section id')
  assert.deepEqual([...order].sort((a, b) => a - b), order)
  // 首页不再有商品区：目录块只在列表模式的 /products、/categories/:slug 渲染
  assert.match(home, /v-if="!isHomeRoute"[^>]*id="home-catalog"/, 'catalog block is not guarded by the route')
  assert.match(home, /const isHomeRoute = computed\(\(\) => route\.name === 'home'\)/)
  // 「准备好开始了吗」整段下线，文案键也一并删除，避免留下无人使用的死文案
  assert.doesNotMatch(home, /home-cta-band|home\.cta\./)
  const zh = readJson('../src/i18n/locales/zh-CN.json')
  assert.equal(zh.home.cta, undefined, 'home.cta copy left behind')
  for (const loc of ['zh-TW', 'en-US']) {
    assert.equal(readJson(`../src/i18n/locales/${loc}.json`).home.cta, undefined, `${loc} still carries home.cta`)
  }
})

test('plan cards render the price they are handed, never a literal', () => {
  const card = read(new URL('../src/components/PlanCard.vue', import.meta.url))
  assert.match(card, /\{\{ price \}\}/)
  assert.match(card, /plans\.perMonth/)
  assert.doesNotMatch(card, /[$¥]\s?\d/, 'the card must not hardcode an amount')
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
    for (const plan of ['plus', 'pro100', 'pro200', 'pro500']) {
      assert.ok(typeof home.plans[plan].title === 'string' && home.plans[plan].title.length > 0, `${loc}/${plan} title missing`)
      const benefits = home.plans[plan].benefits
      assert.ok(Array.isArray(benefits), `${loc}/${plan} benefits is not an array`)
      assert.ok(benefits.length >= 6, `${loc}/${plan} has too few benefits`)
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
  assert.match(fallback, /\/brand-mark-white\.svg/, 'fallback lost the Ai brand mark')
  assert.match(fallback, /t\('home\.hero\.title'\)/)
  assert.match(fallback, /t\('home\.hero\.subtitle'\)/)
  // 商品入口已下线：兜底区不再摆「浏览商品」，省得点进一个空目录
  assert.doesNotMatch(fallback, /to="\/products"/, 'fallback still carries the browse-products CTA')
  assert.doesNotMatch(fallback, /home\.hero\.cta/)
})

test('home ships no catalog at all, but list mode still gets its search rail', () => {
  const home = read(new URL('../src/views/Home.vue', import.meta.url))
  // 首页整块商品区下线；list 模式下 Home 兼作 /products 与 /categories/:slug，那里筛选栏照旧
  assert.match(home, /v-if="!isHomeRoute"[^>]*id="home-catalog"/)
  assert.match(home, /\n\s+show-filters\n/)
  const catalog = read(new URL('../src/components/ProductCatalog.vue', import.meta.url))
  assert.match(catalog, /<aside v-if="showFilters"/)
  assert.match(catalog, /showFilters: true/)
})

test('plan cards invite a subscription, not a catalogue detour', () => {
  const card = read(new URL('../src/components/PlanCard.vue', import.meta.url))
  assert.match(card, /home\.plans\.cta/)
  const zh = JSON.parse(read(new URL('../src/i18n/locales/zh-CN.json', import.meta.url)))
  const tw = JSON.parse(read(new URL('../src/i18n/locales/zh-TW.json', import.meta.url)))
  const en = JSON.parse(read(new URL('../src/i18n/locales/en-US.json', import.meta.url)))
  assert.equal(zh.home.plans.cta, '订阅')
  assert.equal(tw.home.plans.cta, '訂閱')
  assert.equal(en.home.plans.cta, 'Subscribe')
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
