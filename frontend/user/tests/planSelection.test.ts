import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'
import {
  PLAN_BENEFIT_ICONS,
  PLAN_KEYS,
  PLAN_PRICES_CENTS,
  PLAN_SKU_CODES,
  POPULAR_PLAN,
  TEST_PLAN_KEY,
  TEST_SKU_CODE,
  formatPlanPrice,
  parsePlanQuery,
  parseRechargePlanQuery,
  planAvailability,
  planKeyOfSkuCode,
  planRequestOptions,
  planStockFromCatalog,
  planSubscribeTarget,
  resolvePlanSelection,
  type RechargePlanMode,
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
 * 链接目标本身是行为（返回的路由对象），所以直接断言函数输出；组件是否用了它
 * 只能靠源码接线检查，故这里只剩一条收窄的接线断言。
 */
test('plan card subscribes into the recharge entry, never the product mall', () => {
  for (const key of PLAN_KEYS) {
    const target = planSubscribeTarget(key)
    assert.equal(target.path, '/recharge', `${key} 的订阅入口必须是充值页`)
    assert.deepEqual(target.query, { plan: key }, `${key} 必须把档位带进 query`)
    assert.notEqual(target.path, '/products')
  }
  const card = read('../src/components/PlanCard.vue')
  assert.ok(card.includes('planSubscribeTarget(planKey)'), 'PlanCard 必须用统一下发的跳转目标')
  assert.ok(!card.includes("'/products'"), 'PlanCard 不得再指向商品中心')
  const recharge = read('../src/views/Recharge.vue')
  assert.ok(recharge.includes('resolvePlanSelection'), 'Recharge 必须走统一的预选决策')
})

/**
 * 布局归属守卫：充值页把四档平铺改成一个下拉选择器，首页四张方案卡必须保持平铺。
 * 这条只钉"谁用哪种形态"，具体行为由 tests-dom/recharge.test.ts 的挂载级用例证明。
 */
test('the recharge page uses the plan selector while the home page keeps four flat cards', () => {
  const recharge = read('../src/views/Recharge.vue')
  const selector = read('../src/components/RechargePlanSelect.vue')
  assert.ok(recharge.includes('RechargePlanSelect'), '充值页必须挂套餐选择器')
  assert.ok(
    !/grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4/.test(recharge),
    '充值页不得再平铺四张套餐卡',
  )
  assert.ok(selector.includes('role="listbox"'), '选择器面板必须是 listbox')
  assert.ok(selector.includes('aria-activedescendant'), '选择器必须用 aria-activedescendant 表达键盘高亮')
  const card = read('../src/components/PlanCard.vue')
  assert.ok(card.includes('benefits'), '首页方案卡仍保留平铺卡片形态')
  const home = read('../src/views/Home.vue')
  assert.ok(home.includes('PlanCard'), '首页必须继续用四张方案卡')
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
  assert.equal(parsePlanQuery('PLUS'), 'plus', 'query 大小写不该决定成败')
  assert.equal(parsePlanQuery(['pro500', 'plus']), 'pro500', '?plan=a&plan=b 取第一个')
  // 逗号串（?plan=plus,pro100）不是单档，不许被拆开猜
  assert.equal(parsePlanQuery('plus,pro100'), null)
  assert.equal(parsePlanQuery('x'.repeat(512)), null)
  for (const junk of [undefined, null, '', '   ', 'pro', 'pro20', 'plus10', 'PRO5', 42, {}, ['']]) {
    assert.equal(parsePlanQuery(junk), null, `should reject ${JSON.stringify(junk)}`)
  }
})

test('内部测试 SKU：常量、宽松解析与四档真实 key 互不污染', () => {
  assert.equal(TEST_PLAN_KEY, 'mock001')
  assert.equal(TEST_SKU_CODE, 'MOCK001')

  // 需求给定的带空格大写输入：trim + 小写后命中测试档。
  assert.equal(parseRechargePlanQuery(' MOCK001 '), TEST_PLAN_KEY)
  assert.equal(parseRechargePlanQuery('mock001'), TEST_PLAN_KEY)
  assert.equal(parseRechargePlanQuery('MOCK001'), TEST_PLAN_KEY)
  assert.equal(parseRechargePlanQuery([' MOCK001 ', 'plus']), TEST_PLAN_KEY, '数组取首项')

  // 四档真实 key 原样可解析（大小写不敏感、带空格）。
  for (const key of PLAN_KEYS) {
    assert.equal(parseRechargePlanQuery(` ${key.toUpperCase()} `), key)
  }
  assert.equal(parseRechargePlanQuery('pro200'), 'pro200')

  // 不是测试档也不是四档的垃圾值一律 null，不许猜成测试入口。
  for (const junk of [
    undefined,
    null,
    '',
    '   ',
    'mock',
    'MOCK',
    'mock-1',
    'mock002',
    'PRO20',
    'plus,pro100',
    42,
    {},
    [''],
  ]) {
    assert.equal(parseRechargePlanQuery(junk), null, `should reject ${JSON.stringify(junk)}`)
  }
})

test('内部测试 SKU 不属于四档 SKU 反查，也不改写四档映射', () => {
  assert.equal(planKeyOfSkuCode(TEST_SKU_CODE), null)
  assert.equal(planKeyOfSkuCode(' mock001 '), null, 'SKU 反查只认真实四档编码')
  assert.deepEqual(
    { ...PLAN_SKU_CODES },
    { plus: 'PLUS', pro100: 'PRO5', pro200: 'PRO20', pro500: 'PRO50' },
  )
})

test('充值目录请求按模式统一拼装：mock 带 plan 过滤，普通模式不带 plan', () => {
  const modes: RechargePlanMode[] = ['normal', 'mock']
  assert.deepEqual(planRequestOptions('mock'), {
    plan: TEST_PLAN_KEY,
    credentials: 'same-origin',
  })
  assert.deepEqual(planRequestOptions('normal'), { credentials: 'same-origin' })
  const normalOptions = planRequestOptions(modes[0])
  assert.equal('plan' in normalOptions, false, '普通模式的选项对象不得残留 plan 键')
  // 凭据语义与既有 SAME_ORIGIN 完全一致。
  assert.equal(normalOptions.credentials, 'same-origin')
  assert.equal(planRequestOptions('mock').credentials, 'same-origin')
})

test('首页与导航没有静态的 mock001 充值入口，充值页仍保持 noindex', () => {
  const home = read('../src/views/Home.vue')
  assert.ok(!/mock001/i.test(home), '首页不得硬编码内部测试档入口')
  assert.ok(!/plan=mock/i.test(home), '首页不得静态拼出 plan=mock 查询串')
  // 首页订阅只允许四档 key：planSubscribeTarget 的入参类型在编译期就排除了 mock001。
  for (const key of PLAN_KEYS) {
    assert.deepEqual(planSubscribeTarget(key).query, { plan: key })
  }

  const recharge = read('../src/views/Recharge.vue')
  assert.match(
    recharge,
    /noindex:\s*\(\s*\)\s*=>\s*true/,
    '充值页必须继续 noindex',
  )
  // 测试档只能由路由 query 动态进入，不能在充值页写死成默认目录。
  assert.ok(!recharge.includes("plans()"), '初始目录请求必须带模式参数，而不是无参调用')
})

test('the unavailable-tier notice exists in every locale', () => {
  for (const loc of LOCALES) {
    const block = readJson(`../src/i18n/locales/${loc}.json`).gptRecharge
    assert.ok(typeof block.planUnavailable === 'string' && block.planUnavailable.length > 0, `${loc} gptRecharge.planUnavailable missing`)
  }
})

/**
 * 预选决策是充值页真正会执行的那段逻辑，所以按行为断言：
 * 点「Pro 100」进充值页必须落在 Pro 100；该档缺货/不在目录时必须「不预选 + 提示」，
 * 而且绝不能落到目录里另一个可售档（尤其是默认的 Plus）。
 */
test('the tier carried in the URL is preselected only when that exact tier is on sale', () => {
  // 真实目录形状：只含可售的 PLUS（线上当前就是这样）
  const plusOnly = [{ sku_id: '3', sku_code: 'PLUS', saleable: true }]
  assert.deepEqual(resolvePlanSelection(plusOnly, 'PLUS'), { selectedId: '3', requestedUnavailable: false })
  assert.deepEqual(
    resolvePlanSelection(plusOnly, 'plus'),
    { selectedId: '3', requestedUnavailable: false },
    'SKU 编码大小写不敏感',
  )

  // 点进来的档缺货：不许预选，而且必须提示
  const withSoldOut = [
    { sku_id: '3', sku_code: 'PLUS', saleable: true },
    { sku_id: '9', sku_code: 'PRO5', saleable: false },
  ]
  const soldOut = resolvePlanSelection(withSoldOut, 'PRO5')
  assert.equal(soldOut.selectedId, null, '缺货档不得被预选')
  assert.equal(soldOut.selectedId === '3', false, '缺货时绝不能退而选中另一个可售档')
  assert.equal(soldOut.requestedUnavailable, true, '缺货时必须给出「暂时不可售」提示')

  // 点进来的档目录里根本没有：同上，不许猜
  const absent = resolvePlanSelection(plusOnly, 'PRO20')
  assert.deepEqual(absent, { selectedId: null, requestedUnavailable: true })

  // /recharge 直接打开（没有 ?plan=）：落在第一个可售档，而不是"什么都不选"
  assert.deepEqual(resolvePlanSelection(plusOnly, ''), { selectedId: '3', requestedUnavailable: false }, '目录仅一档时选它')
  const twoTiers = [
    { sku_id: '3', sku_code: 'PLUS', saleable: true, available: 1 },
    { sku_id: '4', sku_code: 'PRO5', saleable: true, available: 3 },
  ]
  assert.deepEqual(
    resolvePlanSelection(twoTiers, ''),
    { selectedId: '3', requestedUnavailable: false },
    '多档且未指定时选第一个可售档',
  )
  // 第一档售罄：跳过它选下一个能买的，绝不默认选中一个买不了的档
  const firstSoldOut = [
    { sku_id: '9', sku_code: 'PRO5', saleable: true, available: 0 },
    { sku_id: '3', sku_code: 'PLUS', saleable: true, available: 2 },
  ]
  assert.deepEqual(
    resolvePlanSelection(firstSoldOut, ''),
    { selectedId: '3', requestedUnavailable: false },
    '第一个可售档要跳过 available=0 的档',
  )
  // available 读不到（旧后端）按"还能买"处理，不拦人，也不因此跳到别的档
  assert.deepEqual(
    resolvePlanSelection(
      [
        { sku_id: '9', sku_code: 'PRO5', saleable: true },
        { sku_id: '3', sku_code: 'PLUS', saleable: true, available: 4 },
      ],
      '',
    ),
    { selectedId: '9', requestedUnavailable: false },
    'available 缺失时按可售处理（与全站口径一致）',
  )
  assert.deepEqual(resolvePlanSelection([], ''), { selectedId: null, requestedUnavailable: false })
  assert.deepEqual(
    resolvePlanSelection([{ sku_id: '7', sku_code: 'PLUS', saleable: false }], ''),
    { selectedId: null, requestedUnavailable: false },
    '唯一一档也不可售时不预选',
  )
  assert.deepEqual(
    resolvePlanSelection(
      [
        { sku_id: '7', sku_code: 'PLUS', saleable: true, available: 0 },
        { sku_id: '8', sku_code: 'PRO5', saleable: false, available: 5 },
      ],
      '',
    ),
    { selectedId: null, requestedUnavailable: false },
    '全部档都买不了时不预选（页面据此保持禁用与提示）',
  )
  // 空白 SKU 编码按「未指定」处理，不会匹配到任何档
  assert.deepEqual(resolvePlanSelection(plusOnly, '   '), { selectedId: '3', requestedUnavailable: false })
})

/**
 * 卡片按钮的第三态（联系客服补货）全靠这条判定：0/正数/缺失必须分得清。
 * 「拿不到」折叠成售罄会把买家用一句假缺货拦在门外，折叠成有货才会由实时闸兜底，
 * 所以 unknown 是独立的一档，不是 0。
 */
test('availability is a tri-state and never turns "unknown" into "sold out"', () => {
  assert.equal(planAvailability(0), 'out')
  assert.equal(planAvailability(5), 'in')
  for (const junk of [undefined, null, Number.NaN, -1, '3', {}, []]) {
    assert.equal(planAvailability(junk), 'unknown', `should treat ${JSON.stringify(junk)} as unknown`)
  }
})

test('the catalog maps onto plan keys through the one SKU table', () => {
  assert.equal(planKeyOfSkuCode('PLUS'), 'plus')
  assert.equal(planKeyOfSkuCode(' plus '), 'plus', 'SKU 编码大小写/空白不敏感')
  assert.equal(planKeyOfSkuCode('PRO5'), 'pro100')
  assert.equal(planKeyOfSkuCode('PRO20'), 'pro200')
  assert.equal(planKeyOfSkuCode('PRO50'), 'pro500')
  for (const junk of ['', '   ', 'PRO9', 'GPT']) assert.equal(planKeyOfSkuCode(junk), null)
  for (const key of PLAN_KEYS) assert.equal(planKeyOfSkuCode(PLAN_SKU_CODES[key]), key, `${key} 反查失败`)

  assert.deepEqual(
    planStockFromCatalog([
      { sku_code: 'PLUS', available: 0 },
      { sku_code: 'PRO5', available: 4 },
      { sku_code: 'PRO20' },
      { sku_code: 'GPT', available: 1 },
    ]),
    { plus: 'out', pro100: 'in', pro200: 'unknown' },
    '售罄/有货/未知逐档映射，不认识的编码忽略',
  )
  // 目录整条为空（开售闸未就绪后端回空数组）≠ 全售罄：表为空，调用方按 unknown 处理
  assert.deepEqual(planStockFromCatalog([]), {})
})

test('the plans subtitle sits between the heading and the cards, verbatim', () => {
  const zh = readJson('../src/i18n/locales/zh-CN.json').home.plans
  // 逐字：ChatGPT 连写、不加空格（这不是笔误，是用户给定的写法）
  assert.equal(zh.subtitle, '直接充值订阅到你自己的ChatGPT账号')
  for (const loc of ['zh-TW', 'en-US']) {
    const subtitle = readJson(`../src/i18n/locales/${loc}.json`).home.plans.subtitle
    assert.ok(typeof subtitle === 'string' && subtitle.includes('ChatGPT'), `${loc} 副标题缺失或没点明 ChatGPT`)
  }
  const home = read('../src/views/Home.vue')
  const section = home.slice(home.indexOf('id="home-plans"'), home.indexOf('id="home-evidence"'))
  assert.match(section, /SectionHeading[\s\S]*home\.plans\.subtitle[\s\S]*<PlanCard/, '副标题必须夹在区块标题与卡片之间')
  assert.match(section, /max-w-\[60ch\]/, '副标题要限宽，避免宽屏拉成一整行')
})

test('restock copy exists in every locale and names the tier plus the shortage', () => {
  const expected: Record<string, string> = {
    'zh-CN': '联系客服补货',
    'zh-TW': '聯繫客服補貨',
    'en-US': 'Contact support for restock',
  }
  for (const loc of LOCALES) {
    const common = readJson(`../src/i18n/locales/${loc}.json`).common
    assert.equal(common.planRestock, expected[loc], `${loc} planRestock 文案漂移`)
    assert.ok(common.planRestockAria.includes('{name}'), `${loc} 可访问名要带档位`)
    assert.match(common.planRestockAria, /無庫存|无庫存|无库存|out of stock/i, `${loc} 可访问名要念出"无库存"`)
  }
})

test('home cards and the recharge page share one availability rule', () => {
  const card = read('../src/components/PlanCard.vue')
  assert.match(card, /availability\?: PlanAvailability/, 'PlanCard 必须接收库存三态')
  assert.match(card, /soldOut && selected/, '第三态只在"选中且售罄"时出现')
  assert.match(card, /aria-disabled="true"/)
  assert.match(card, /cursor-not-allowed/)

  const home = read('../src/views/Home.vue')
  assert.match(home, /usePlanStock/, '首页要拉一次库存映射')
  assert.match(home, /:availability="stock\[plan\.key\] \?\? 'unknown'"/, '目录没给的档按 unknown 传下去')

  const recharge = read('../src/views/Recharge.vue')
  assert.match(recharge, /planAvailability\(plan\.available\)/, '充值页必须用同一处三态判定')
  assert.ok(!recharge.includes(':disabled="!isPlanInStock(plan)"'), '售罄卡不许再做成一整卡 disabled')
  assert.match(recharge, /common\.planRestock/, '充值页同一句补货文案')

  // 库存映射不做轮询：一次页面加载就够
  const composable = read('../src/composables/usePlanStock.ts')
  assert.ok(!/setInterval|setTimeout/.test(composable), '库存映射不许挂轮询')
})
