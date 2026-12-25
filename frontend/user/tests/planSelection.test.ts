import assert from 'node:assert/strict'
import test from 'node:test'
import { readFileSync } from 'node:fs'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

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
  assert.match(home, /const selectedPlan = ref\('pro20'\)/, 'no selected-plan state')
  assert.match(home, /:selected="plan\.key === selectedPlan"/, 'cards are not bound to the selection')
  assert.match(home, /@select="selectedPlan = plan\.key"/, 'select event does not move the selection')
})

test('every locale has both a subscribe CTA and a select invitation', () => {
  for (const loc of ['zh-CN', 'zh-TW', 'en-US']) {
    const plans = JSON.parse(read(`../src/i18n/locales/${loc}.json`)).home.plans
    for (const key of ['cta', 'select', 'popular', 'priceTbd']) {
      assert.ok(typeof plans[key] === 'string' && plans[key].length > 0, `${loc} home.plans.${key} missing`)
    }
    assert.notEqual(plans.cta, plans.select, `${loc} reuses one label for both card states`)
  }
})