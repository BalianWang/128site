import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import {
  PLAN_BENEFIT_ICONS,
  PLAN_KEYS,
  PLAN_PRICES_CENTS,
  PLAN_SKU_CODES,
  POPULAR_PLAN,
  formatPlanPrice,
  parsePlanQuery,
  pickPlanForSkuCode,
} from '../src/constants/plans.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

const LOCALES = ['zh-CN', 'zh-TW', 'en-US']

/**
 * 回归守卫：三档方案曾经是「pro20 写死 popular=true 才带墨色描边」，
 * 于是不管点哪张卡，选中框永远停在中间那张。选中必须是真状态，
 * 而档位 / 价格 / 推荐档 / 图标只有一份定义。
 */
test('plan lineup, prices and the recommended tier live in one module', () => {
  assert.deepEqual([...PLAN_KEYS], ['plus', 'pro100', 'pro200', 'pro500'])
  // 与设计文档 §16.1 套餐表、后台 SKU 单价逐档一致；改价先改这里会当场红。
  assert.deepEqual({ ...PLAN_PRICES_CENTS }, { plus: 12800, pro100: 65800, pro200: 112800, pro500: 312800 })
  assert.equal(POPULAR_PLAN, 'plus', '默认推荐档是 128 元 Plus')
  assert.ok((PLAN_KEYS as readonly string[]).includes(POPULAR_PLAN), 'recommended tier is not part of the lineup')
  // 四档必须严格递增：任何一档抄错成同一个数字都会红。
  const prices = PLAN_KEYS.map((key) => PLAN_PRICES_CENTS[key])
  assert.deepEqual(prices, [...prices].sort((a, b) => a - b), 'plan prices must increase with the tier')
  assert.equal(new Set(prices).size, prices.length, 'plan prices must not repeat')
})

test('plan prices render as whole amounts with a narrow currency symbol', () => {
  assert.equal(formatPlanPrice(12800, 'CNY', 'zh-CN'), '¥128')
  // en-US 的 Intl 默认会把 CNY 写成 CN¥，narrowSymbol 抹掉这个前缀
  assert.equal(formatPlanPrice(65800, 'CNY', 'en-US'), '¥658')
  assert.equal(formatPlanPrice(112800, 'CNY', 'zh-TW'), '¥1128')
  // 站点币种换掉时符号跟着换
  assert.equal(formatPlanPrice(312800, 'USD', 'en-US'), '$3128')
  assert.equal(formatPlanPrice(12800, '', 'zh-CN'), '¥128', 'empty currency should fall back to CNY')
})

test('every plan has one icon per benefit line in every locale', () => {
  for (const loc of LOCALES) {
    const plans = readJson(`../src/i18n/locales/${loc}.json`).home.plans
    for (const key of PLAN_KEYS) {
      const benefits = plans[key].benefits
      assert.equal(
        PLAN_BENEFIT_ICONS[key].length,
        benefits.length,
        `${loc}/${key}: ${PLAN_BENEFIT_ICONS[key].length} icons vs ${benefits.length} benefits`,
      )
    }
  }
})

test('every plan carries a name, a title, a tagline and benefits in all locales', () => {
  const names = ['Plus', 'Pro 100', 'Pro 200', 'Pro 500']
  for (const loc of LOCALES) {
    const plans = readJson(`../src/i18n/locales/${loc}.json`).home.plans
    // 档位块是唯一的对象值；按对象取值而不是按档位名过滤，
    // 这样残留的旧档位（如 pro20）会当场报出来，不会被筛掉
    const planBlocks = Object.keys(plans).filter((k) => typeof plans[k] === 'object')
    assert.deepEqual(planBlocks, [...PLAN_KEYS], `${loc} plan lineup drifted`)
    PLAN_KEYS.forEach((key, index) => {
      assert.equal(plans[key].name, names[index], `${loc}/${key} name drifted`)
      for (const field of ['title', 'tagline']) {
        assert.ok(typeof plans[key][field] === 'string' && plans[key][field].length > 0, `${loc}/${key} ${field} missing`)
      }
    })
    for (const field of ['perMonth', 'cta', 'select', 'popular']) {
      assert.ok(typeof plans[field] === 'string' && plans[field].length > 0, `${loc} home.plans.${field} missing`)
    }
    assert.notEqual(plans.cta, plans.select, `${loc} reuses one label for both card states`)
  }
})

/**
 * 文案必须和官方套餐页逐字一致（用户明确要求不要自行推导）：
 * 这里把截图原文钉住，改动文案时会先撞到测试。
 */
test('plan copy stays verbatim to the official plan cards', () => {
  const plans = readJson('../src/i18n/locales/zh-CN.json').home.plans
  const official = {
    plus: {
      title: '高级功能',
      tagline: '个性化 AI，助力生活与工作。',
      benefits: [
        '高级模型，可处理复杂任务',
        '配有为你提供帮助的主动型助手“Dots”',
        '生成更高质量的图像',
        '由智能体跨应用和文件执行操作',
        '用 Codex 实现编程自动化',
        '更大的记忆容量和 20 GB 存储空间',
        '更大的项目空间，助你有条理管理工作',
        '用于个人财务管理和数据分析的工具',
        '无广告',
      ],
    },
    pro100: {
      title: '前沿智能',
      tagline: '我们最强大的模型和智能体。',
      benefits: [
        '我们最强大的前沿 Pro 模型',
        '能承担更多任务的 Dots',
        '每周用量高于 Plus',
        '最高记忆容量和 100 GB 存储空间',
        '抢先体验新工具和模型',
        '无广告',
      ],
    },
    pro200: {
      title: '前沿智能',
      tagline: '我们最强大的模型和智能体。',
      benefits: [
        '超快响应速度',
        '我们最强大的前沿 Pro 模型',
        '能承担更多任务的 Dots',
        '更多每周用量',
        '最高记忆容量和 100 GB 存储空间',
        '抢先体验新工具和模型',
        '无广告',
      ],
    },
    pro500: {
      title: '前沿智能',
      tagline: '我们最强大的模型和智能体。',
      benefits: [
        '超快响应速度',
        '我们最强大的前沿 Pro 模型',
        '能承担更多任务的 Dots',
        '每周最高用量',
        '最高记忆容量和 100 GB 存储空间',
        '抢先体验新工具和模型',
        '无广告',
      ],
    },
  }
  for (const [key, expected] of Object.entries(official)) {
    assert.equal(plans[key].title, expected.title, `${key} title drifted from the official copy`)
    assert.equal(plans[key].tagline, expected.tagline, `${key} tagline drifted from the official copy`)
    assert.deepEqual(plans[key].benefits, expected.benefits, `${key} benefits drifted from the official copy`)
  }
})
/**
 * 回归守卫：首页「订阅」曾经指向 /products?plan=...（商品中心），
 * 而 gpt_recharge 商品在商品中心加购会被后端拒绝，点进去永远买不到。
 * 订阅入口必须是 /recharge，且档位随 query 带过去。
 */
test('plan card subscribes into the recharge entry, never the product mall', () => {
  const card = read('../src/components/PlanCard.vue')
  assert.match(card, /path:\s*'\/recharge'/, 'plan CTA must target the recharge entry')
  assert.match(card, /query:\s*\{\s*plan:\s*planKey\s*\}/, 'plan CTA must carry the tier into the query')
  assert.ok(!card.includes("path: '/products'"), 'plan CTA must not fall back to the product mall')
  const recharge = read('../src/views/Recharge.vue')
  assert.match(recharge, /parsePlanQuery\(route\.query\.plan\)/, 'recharge page must honour ?plan=')
  assert.match(recharge, /PLAN_SKU_CODES/, 'recharge page must map the tier onto a SKU code')
})

test('every plan key maps onto exactly one backend SKU code', () => {
  assert.deepEqual({ ...PLAN_SKU_CODES }, { plus: 'PLUS', pro100: 'PRO5', pro200: 'PRO20', pro500: 'PRO50' })
  const codes = PLAN_KEYS.map((key) => PLAN_SKU_CODES[key])
  assert.equal(new Set(codes).size, codes.length, 'two tiers share one SKU code')
  for (const code of codes) assert.match(code, /^[A-Z0-9]+$/)
})

test('?plan= parses leniently but never guesses a tier', () => {
  assert.equal(parsePlanQuery('plus'), 'plus')
  // query 收的是档位 key（pro200），不是 SKU 编码（PRO20）：后者不认识就该拒
  assert.equal(parsePlanQuery(' PRO200 '), 'pro200')
  assert.equal(parsePlanQuery('PRO20'), null)
  assert.equal(parsePlanQuery(['pro500', 'plus']), 'pro500')
  for (const junk of [undefined, null, '', 'pro', 'pro20', 'plus10', 'PRO5', 42, {}, ['']]) {
    assert.equal(parsePlanQuery(junk), null, `should reject ${JSON.stringify(junk)}`)
  }
})

test('the unavailable-tier notice exists in every locale', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge
    assert.ok(typeof block.planUnavailable === 'string' && block.planUnavailable.length > 0, `${loc} gptRecharge.planUnavailable missing`)
  }
})

/**
 * 预选行为：点「Pro 100」进充值页时必须落在 Pro 100；该档缺货（/plans 不返回它）
 * 就提示不可售，绝不悄悄预选成 Plus。
 */
test('the tier carried in the URL is preselected only when that exact tier is on sale', () => {
  const catalog = [
    { sku_id: '3', sku_code: 'PLUS', saleable: true },
    { sku_id: '9', sku_code: 'pro5', saleable: false },
  ]
  assert.equal(pickPlanForSkuCode(catalog, 'PLUS')?.sku_id, '3')
  assert.equal(pickPlanForSkuCode(catalog, 'plus')?.sku_id, '3', 'SKU codes compare case-insensitively')
  assert.equal(pickPlanForSkuCode(catalog, ' PRO5 '), null, 'a sold-out tier must never be preselected')
  assert.equal(pickPlanForSkuCode(catalog, 'PRO20'), null, 'an absent tier must not fall back to another')
  assert.equal(pickPlanForSkuCode(catalog, ''), null, 'no tier in the URL means no preselection')
  assert.equal(pickPlanForSkuCode([], 'PLUS'), null)
})
