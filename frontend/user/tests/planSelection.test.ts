import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const readJson = (rel: string) => JSON.parse(read(rel))

/**
 * 回归守卫：三档订阅方案曾经是「pro20 写死 popular=true 才带墨色描边」，
 * 于是不管点哪张卡，选中框永远停在中间那张。选中必须是真状态。
 */
test('plan cards own their selection state instead of the popular flag', () => {
  const card = read('../src/components/PlanCard.vue')
  assert.doesNotMatch(card, /popular \? 'border-foreground'/, 'selection is still hardcoded by the popular flag')
  assert.match(card, /:class="selected \? 'border-foreground'/, 'selection border is not driven by the selected prop')
  assert.match(card, /@click="emit\('select'\)"/, 'card body does not emit select')
  assert.match(card, /defineEmits<\{\s*select: \[\]/s, 'PlanCard declares no select emit')
  // 「最受欢迎」是运营标签，与选中无关，必须继续挂在 popular 上
  assert.match(card, /v-if="popular"[\s\S]{0,120}home\.plans\.popular/)
})

test('home wires every plan card to one selected state', () => {
  const home = read('../src/views/Home.vue')
  assert.match(home, /const planKeys = \['plus', 'pro100', 'pro200', 'pro500'\] as const/, 'plan lineup changed shape')
  assert.match(home, /ref<\(typeof planKeys\)\[number\]>\('pro100'\)/, 'default selection is not the popular tier')
  assert.match(home, /:selected="plan\.key === selectedPlan"/, 'cards are not bound to the selection')
  assert.match(home, /@select="selectedPlan = plan\.key"/, 'select event does not move the selection')
  // 四档价位：Plus 128，Pro 三档各 598
  assert.match(home, /planPrices[^\n]*\{ plus: 128, pro100: 598, pro200: 598, pro500: 598 \}/)
})

test('every plan carries a title, a tagline and its benefits in all locales', () => {
  const names = ['Plus', 'Pro 100', 'Pro 200', 'Pro 500']
  for (const loc of ['zh-CN', 'zh-TW', 'en-US']) {
    const plans = readJson(`../src/i18n/locales/${loc}.json`).home.plans
    const keys = ['plus', 'pro100', 'pro200', 'pro500']
    assert.deepEqual(Object.keys(plans).filter((k) => keys.includes(k)), keys, `${loc} plan lineup drifted`)
    keys.forEach((key, index) => {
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

test('each benefit line gets its own icon, extra lines fall back to a check', () => {
  const home = read('../src/views/Home.vue')
  const card = read('../src/components/PlanCard.vue')
  assert.match(home, /planBenefitIcons/, 'no per-benefit icon map')
  // 图标数量对不上时不能渲染空图标
  assert.match(home, /icons\[index\] \?\? Check/)
  assert.match(card, /:is="benefit\.icon \?\? Check"/)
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
