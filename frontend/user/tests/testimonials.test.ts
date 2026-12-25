import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import { TESTIMONIALS, TESTIMONIAL_LOCALES } from '../src/constants/testimonials.ts'
import { PLAN_KEYS } from '../src/constants/plans.ts'
import { SUPPORTED_LOCALES } from '../src/constants/locales.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

/** 引文长度护栏是版式约束，不是文案洁癖：同行卡片 flex 默认 stretch 等高，
 *  一条远超同行的引文会把整行卡高撑起来，其余卡片中部出现大片死带。 */
const QUOTE_RANGE = {
  zh: [28, 60],
  en: [95, 175],
} as const

const BANNED_ZH = [
  /最好/, /最强/, /第一/, /顶级/,
  /24\s*小时/, /全天候/,
  /共用账号/, /共享账号/,
  /自动续/, /自动的/, /是自动/, /半小时/, /专门.*通道/, /当天.*闭环/, /不掉线/, /零故障/, /没断过/,
]

const BANNED_EN = [
  /\bbest\b/i, /#1/, /top[- ]rated/i,
  /24[- ]?7/i, /all[- ]hours/i,
  /shared account/i,
  /auto(matic(ally)?)?[- ]renew/i, /renewal is automatic/i, /\bautomatic\b/i,
  /always get a reply/i, /within half an hour/i, /dedicated (support )?channel/i,
  /same[- ]day/i, /no downtime/i, /never (been )?(dropped|cut off)/i,
]

test('the wall carries at least 20 testimonials with unique ids and personas', () => {
  assert.ok(TESTIMONIALS.length >= 20, `only ${TESTIMONIALS.length} testimonials`)
  const ids = TESTIMONIALS.map((item) => item.id)
  assert.equal(new Set(ids).size, ids.length, 'duplicate testimonial id')
  const names = TESTIMONIALS.map((item) => item.copy['zh-CN'].name)
  assert.equal(new Set(names).size, names.length, 'duplicate persona: the wall reads like one author in 21 masks')
  for (const item of TESTIMONIALS) assert.equal(item.placeholder, true, `${item.id} is not marked as placeholder data`)
})

test('every testimonial subscribes to a real plan, and each plan shows up at least three times', () => {
  const counts = new Map<string, number>()
  for (const item of TESTIMONIALS) {
    assert.ok((PLAN_KEYS as readonly string[]).includes(item.plan), `${item.id} uses unknown plan ${item.plan}`)
    counts.set(item.plan, (counts.get(item.plan) ?? 0) + 1)
  }
  for (const plan of PLAN_KEYS) {
    assert.ok((counts.get(plan) ?? 0) >= 3, `plan ${plan} appears ${counts.get(plan) ?? 0} times, too few to look real`)
  }
})

test('every testimonial reads naturally in all three locales', () => {
  for (const item of TESTIMONIALS) {
    for (const locale of TESTIMONIAL_LOCALES) {
      const copy = item.copy[locale]
      assert.ok(copy, `${item.id} has no ${locale} copy`)
      for (const field of ['name', 'role', 'quote'] as const) {
        assert.ok(typeof copy[field] === 'string' && copy[field].trim().length > 0, `${item.id}/${locale} ${field} is empty`)
      }
      const [min, max] = locale === 'en-US' ? QUOTE_RANGE.en : QUOTE_RANGE.zh
      assert.ok(
        copy.quote.length >= min && copy.quote.length <= max,
        `${item.id}/${locale} quote length ${copy.quote.length}, expected ${min}–${max}`,
      )
    }
    // 身份行在卡片里占满整宽也只够一行 38 字符，再长必然折行或被截断
    assert.ok(item.copy['en-US'].role.length <= 38, `${item.id} en-US role is too long for one line`)
  }
})

test('testimonial copy avoids absolute claims and promises the product cannot back', () => {
  for (const item of TESTIMONIALS) {
    for (const locale of TESTIMONIAL_LOCALES) {
      const quote = item.copy[locale].quote
      const banned = locale === 'en-US' ? BANNED_EN : BANNED_ZH
      for (const pattern of banned) {
        assert.doesNotMatch(quote, pattern, `${item.id}/${locale} claims something we cannot back: ${pattern}`)
      }
    }
  }
})

test('home places the wall between the proof band and the FAQ', () => {
  const home = read('../src/views/Home.vue')
  const order = ['home-hero', 'home-plans', 'home-catalog', 'home-evidence', 'home-faq']
    .map((id) => home.indexOf(`id="${id}"`))
  assert.ok(order.every((i) => i >= 0), 'missing a section id')
  const wall = home.indexOf('<Testimonials />')
  assert.ok(wall > 0, 'home does not mount the testimonial wall')
  assert.ok(wall > order[3] && wall < order[4], 'wall is not between the proof band and the FAQ')
})

test('the wall animates safely: seamless loop, pause control, static under reduced motion', () => {
  const wall = read('../src/components/Testimonials.vue')
  // 循环靠「内容渲染两遍 + 位移一半（再补半个 gap）」拼无缝，第二次渲染必须对读屏隐藏
  assert.match(wall, /aria-hidden="entry\.clone/)
  assert.match(wall, /translateX\(calc\(-50% - 0\.5rem\)\)/)
  // 触屏没有 hover：必须有可见的暂停控件，且状态真的驱动 animation-play-state
  assert.match(wall, /const paused = ref\(false\)/)
  assert.match(wall, /animationPlayState: paused \? 'paused' : undefined/)
  assert.match(wall, /t\('home\.testimonials\.pause'\)/)
  assert.match(wall, /t\('home\.testimonials\.play'\)/)
  // 第二行必须从中途起跑，否则首帧读成一张对齐的两行网格
  assert.match(wall, /delay: '-18s'/)
  // 键盘路径：整条带一个焦点位（聚焦即暂停），行容器不再各自可聚焦
  assert.match(wall, /role="group"[^>]*tabindex="0"/)
  assert.doesNotMatch(wall, /marquee-row[^>]*tabindex/, 'rows must not be their own tab stops')
  // 焦点环走全站的默认实现；只额外解决 mask 把焦点环一起淡掉的问题
  assert.match(wall, /\.marquee:focus-visible/)
  assert.doesNotMatch(wall, /focus-visible:outline-primary/, 'outline utilities lose to the global focus rule')
  // 静态分支：停掉动画 + 两条带共用一个横向滚动容器（不许退回折行铺满几屏）
  assert.match(wall, /prefers-reduced-motion: reduce/)
  assert.match(wall, /animation: none/)
  assert.match(wall, /overflow-x: auto/)
  // 没有动画可暂停时，按钮必须一起消失，而不是留个空转开关
  assert.match(wall, /\.pause-toggle/)
  assert.doesNotMatch(wall, /marquee-row \{\s*overflow-x: auto/, 'each row must not scroll on its own')
  // 卡片里不许出现硬编码文案：模板去掉注释后不应残留任何中文
  const template = wall.slice(wall.indexOf('<template>'), wall.indexOf('</template>')).replace(/<!--[\s\S]*?-->/g, '')
  assert.doesNotMatch(template, /[\u4e00-\u9fa5]/, 'template carries hardcoded Chinese copy')
})

test('locale list has a single source, and the wall reuses it', () => {
  const i18n = read('../src/i18n/index.ts')
  const wall = read('../src/components/Testimonials.vue')
  assert.match(i18n, /SUPPORTED_LOCALES/)
  assert.doesNotMatch(i18n, /\['zh-CN', 'zh-TW', 'en-US'\]/, 'i18n still hardcodes the locale list')
  assert.match(wall, /isSiteLocale/)
  assert.doesNotMatch(wall, /'zh-TW',\s*'en-US'/, 'the wall keeps its own locale whitelist')
  assert.deepEqual([...SUPPORTED_LOCALES], ['zh-CN', 'zh-TW', 'en-US'])
  assert.deepEqual([...TESTIMONIAL_LOCALES], [...SUPPORTED_LOCALES])
})

test('the section copy exists in every locale', () => {
  for (const locale of TESTIMONIAL_LOCALES) {
    const section = readJson(`../src/i18n/locales/${locale}.json`).home.testimonials
    assert.ok(section, `${locale} has no home.testimonials`)
    for (const field of ['title', 'ariaLabel', 'pause', 'play'] as const) {
      assert.ok(typeof section[field] === 'string' && section[field].length > 0, `${locale} home.testimonials.${field} missing`)
    }
  }
})