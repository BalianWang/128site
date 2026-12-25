import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import { TESTIMONIALS, TESTIMONIAL_LOCALES } from '../src/constants/testimonials.ts'
import { PLAN_KEYS } from '../src/constants/plans.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

test('the wall carries at least 20 testimonials with unique ids', () => {
  assert.ok(TESTIMONIALS.length >= 20, `only ${TESTIMONIALS.length} testimonials`)
  const ids = TESTIMONIALS.map((item) => item.id)
  assert.equal(new Set(ids).size, ids.length, 'duplicate testimonial id')
  for (const item of TESTIMONIALS) assert.equal(item.placeholder, true, `${item.id} is not marked as placeholder data`)
})

test('every testimonial subscribes to a real plan, and no plan dominates the wall', () => {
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
      // 卡片宽度按 300px 定的：太短撑不满一行，太长会把一行拉得过高
      assert.ok(copy.quote.length >= 20 && copy.quote.length <= 220, `${item.id}/${locale} quote length ${copy.quote.length}`)
    }
  }
})

test('testimonial copy avoids claims the product cannot back', () => {
  // 绝对化用语（广告法）与产品不具备的能力：多席位共用、7×24 人工客服
  const banned = [/最好/, /最强/, /第一/, /顶级/, /24\s*小时/, /全天候/, /共用账号/, /共享账号/]
  for (const item of TESTIMONIALS) {
    const quote = item.copy['zh-CN'].quote
    for (const pattern of banned) {
      assert.doesNotMatch(quote, pattern, `${item.id} claims something we cannot back: ${pattern}`)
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

test('the wall animates safely: seamless loop, pause on hover, static under reduced motion', () => {
  const wall = read('../src/components/Testimonials.vue')
  // 循环靠「内容渲染两遍 + 位移一半」拼无缝，第二次渲染必须对读屏隐藏
  assert.match(wall, /aria-hidden="entry\.clone/)
  assert.match(wall, /translateX\(calc\(-50% - 0\.5rem\)\)/)
  assert.match(wall, /animation-play-state: paused/)
  assert.match(wall, /prefers-reduced-motion: reduce/)
  // 卡片里不许出现硬编码文案：模板去掉注释后不应残留任何中文
  const template = wall.slice(wall.indexOf('<template>'), wall.indexOf('</template>')).replace(/<!--[\s\S]*?-->/g, '')
  assert.doesNotMatch(template, /[\u4e00-\u9fa5]/, 'template carries hardcoded Chinese copy')
})

test('the section title exists in every locale', () => {
  for (const locale of TESTIMONIAL_LOCALES) {
    const section = readJson(`../src/i18n/locales/${locale}.json`).home.testimonials
    assert.ok(section, `${locale} has no home.testimonials`)
    for (const field of ['title', 'ariaLabel'] as const) {
      assert.ok(typeof section[field] === 'string' && section[field].length > 0, `${locale} home.testimonials.${field} missing`)
    }
  }
})