import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import zhCN from '../src/i18n/locales/zh-CN.json'
import PlanCard from '../src/components/PlanCard.vue'
import { usePlanStock } from '../src/composables/usePlanStock'
import type { PlanAvailability } from '../src/constants/plans'

// 库存映射的数据源；PlanCard 本身不碰 api，mock 只服务 usePlanStock 的两条边界用例。
const hoisted = vi.hoisted(() => ({ plans: vi.fn() }))
vi.mock('../src/api', () => ({
  gptRechargeAPI: { plans: hoisted.plans },
  parsePlanCatalog: (raw: any) => (Array.isArray(raw?.plans) ? raw.plans : []),
}))

/**
 * 首页套餐卡的按钮是「选中态 × 库存」三态，不是两态：
 *   未选中            → 选择此方案（任意库存都可点）
 *   选中 + 有货/未知  → 订阅（跳充值页，未知库存由充值页的实时闸兜底）
 *   选中 + 已售罄     → 联系客服补货（不可点：零请求、零跳转）
 * 这里挂真组件、真点按钮，钉住三态切换与"禁用是真禁用"。
 */

const mountCard = async (props: Record<string, unknown> = {}) => {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/', name: 'home', component: { template: '<div />' } },
      { path: '/recharge', name: 'recharge', component: { template: '<div />' } },
    ],
  })
  await router.push('/')
  await router.isReady()
  const i18n = createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })
  const wrapper = mount(PlanCard, {
    props: {
      planKey: 'plus',
      name: 'Plus',
      title: zhCN.home.plans.plus.title,
      tagline: zhCN.home.plans.plus.tagline,
      price: '¥128',
      benefits: [{ text: '高级模型，可处理复杂任务' }],
      ...props,
    },
    global: { plugins: [i18n, router] },
    attachTo: document.body,
  })
  await wrapper.vm.$nextTick()
  return { wrapper, router }
}

const restockAria = zhCN.common.planRestockAria.replace('{name}', 'Plus')

describe('首页套餐卡：按钮三态（选中态 × 库存）', () => {
  it('未选中：任何库存都显示可点的「选择此方案」，点击发出选中事件', async () => {
    for (const availability of ['in', 'out', 'unknown'] as PlanAvailability[]) {
      const { wrapper } = await mountCard({ selected: false, availability })
      const buttons = wrapper.findAll('button')
      expect(buttons).toHaveLength(1)
      expect(buttons[0].text()).toBe(zhCN.home.plans.select)
      expect(buttons[0].attributes('disabled')).toBeUndefined()
      // 售罄也不能把卡做成点不动：否则到不了"联系客服补货"这一态
      await buttons[0].trigger('click')
      expect(wrapper.emitted('select')).toHaveLength(1)
      wrapper.unmount()
    }
  })

  it('选中 + 有货：显示「订阅」并跳充值页（档位带进 query）', async () => {
    const { wrapper } = await mountCard({ selected: true, availability: 'in' })
    expect(wrapper.text()).toContain(zhCN.home.plans.cta)
    expect(wrapper.text()).not.toContain(zhCN.common.planRestock)
    const link = wrapper.find('a')
    expect(link.exists()).toBe(true)
    expect(link.attributes('href')).toBe('/recharge?plan=plus')
    expect(link.attributes('aria-label')).toBe(`${zhCN.home.plans.cta} · Plus`)
    // 有货时不该出现禁用态
    expect(wrapper.findAll('button')).toHaveLength(0)
    wrapper.unmount()
  })

  it('选中 + 库存未知：退回可点的「订阅」，不提前拦人', async () => {
    for (const availability of [undefined, 'unknown'] as (PlanAvailability | undefined)[]) {
      const { wrapper } = await mountCard({ selected: true, availability })
      expect(wrapper.find('a').attributes('href')).toBe('/recharge?plan=plus')
      expect(wrapper.text()).toContain(zhCN.home.plans.cta)
      expect(wrapper.text()).not.toContain(zhCN.common.planRestock)
      wrapper.unmount()
    }
  })

  it('选中 + 库存为 0：显示「联系客服补货」，disabled + aria-disabled + cursor-not-allowed', async () => {
    const { wrapper } = await mountCard({ selected: true, availability: 'out' })
    const buttons = wrapper.findAll('button')
    expect(buttons).toHaveLength(1)
    const restock = buttons[0]
    expect(restock.text()).toBe(zhCN.common.planRestock)
    expect(restock.attributes('disabled')).toBeDefined()
    expect(restock.attributes('aria-disabled')).toBe('true')
    // 读屏要能念出"当前无库存"，不能只剩一句"联系客服补货"
    expect(restock.attributes('aria-label')).toBe(restockAria)
    expect(restockAria).toContain('无库存')
    // 视觉降级：墨色主按钮换成 muted 描边 + 禁用光标
    expect(restock.classes()).toContain('cursor-not-allowed')
    expect(restock.classes()).toContain('text-muted-foreground')
    expect(restock.classes()).toContain('bg-transparent')
    // 没有跳转入口
    expect(wrapper.find('a').exists()).toBe(false)
    wrapper.unmount()
  })

  it('售罄禁用按钮：点击不选中、不跳转、不触发任何事件', async () => {
    const { wrapper, router } = await mountCard({ selected: true, availability: 'out' })
    const restock = wrapper.findAll('button')[0]
    await restock.trigger('click')
    // disabled 元素在浏览器里不派发 click；这里再手动炸一次冒泡事件，确保没有兜底 handler 接住
    restock.element.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await wrapper.vm.$nextTick()

    expect(wrapper.emitted('select')).toBeUndefined()
    expect(router.currentRoute.value.fullPath).toBe('/')
    wrapper.unmount()
  })

  it('同一档从售罄切到有货：按钮就地回到「订阅」，不需要重新挂载', async () => {
    const { wrapper } = await mountCard({ selected: true, availability: 'out' })
    expect(wrapper.text()).toContain(zhCN.common.planRestock)
    await wrapper.setProps({ availability: 'in' })
    expect(wrapper.text()).toContain(zhCN.home.plans.cta)
    expect(wrapper.find('a').attributes('href')).toBe('/recharge?plan=plus')
    wrapper.unmount()
  })
})

/**
 * 首页库存映射的两条边界（reviewer 指出原先只有源码层成立）：
 * 目录请求失败、目录整条为空 —— 都必须落到 unknown（可点的「订阅」），
 * 不许默认成"有货"，也不许把"读不到"当成售罄去拦买家。
 */
describe('首页库存映射：拿不到就是未知', () => {
  const mountProbe = async () => {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path: '/', name: 'home', component: { template: '<div />' } },
        { path: '/recharge', name: 'recharge', component: { template: '<div />' } },
      ],
    })
    await router.push('/')
    await router.isReady()
    const i18n = createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })
    // 探针按 Home.vue 的同一写法取库存：stock[plan.key] ?? 'unknown'
    const Probe = defineComponent({
      setup() {
        const { stock } = usePlanStock()
        return () =>
          h(PlanCard, {
            planKey: 'plus',
            name: 'Plus',
            title: zhCN.home.plans.plus.title,
            tagline: zhCN.home.plans.plus.tagline,
            price: '¥128',
            benefits: [{ text: '高级模型，可处理复杂任务' }],
            selected: true,
            availability: stock.value.plus ?? ('unknown' as PlanAvailability),
          })
      },
    })
    const wrapper = mount(Probe, { global: { plugins: [i18n, router] }, attachTo: document.body })
    await flushPromises()
    return wrapper
  }

  it('目录请求失败：不弹错、不拦人，选中档仍是可点的「订阅」', async () => {
    hoisted.plans.mockReset()
    hoisted.plans.mockRejectedValue(new Error('network down'))
    const wrapper = await mountProbe()
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain(zhCN.home.plans.cta)
    expect(wrapper.text()).not.toContain(zhCN.common.planRestock)
    expect(wrapper.find('a').attributes('href')).toBe('/recharge?plan=plus')
    wrapper.unmount()
  })

  it('目录整条为空（开售闸未就绪）：同样按未知处理，不等于"全售罄"', async () => {
    hoisted.plans.mockReset()
    hoisted.plans.mockResolvedValue({ data: { data: { plans: [] } } })
    const wrapper = await mountProbe()
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain(zhCN.home.plans.cta)
    expect(wrapper.text()).not.toContain(zhCN.common.planRestock)
    wrapper.unmount()
  })

  it('只拉一次，不轮询', async () => {
    hoisted.plans.mockReset()
    hoisted.plans.mockResolvedValue({ data: { data: { plans: [{ sku_code: 'PLUS', available: 3 }] } } })
    const wrapper = await mountProbe()
    await new Promise((resolve) => setTimeout(resolve, 50))
    await flushPromises()
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })
})