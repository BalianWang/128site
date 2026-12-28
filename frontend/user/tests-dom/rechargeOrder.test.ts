import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia } from 'pinia'
import zhCN from '../src/i18n/locales/zh-CN.json'
import { restoreHostTimers, stubHostTimers } from './helpers/hostTimers'

/**
 * 充值订单详情页的挂载级回归。
 *
 * 抓的是 2026-12-27 那次真付事故：`useRechargeOrder` 把 `setInterval` 存进普通对象
 * 再以 `timers.setInterval()` 调用，浏览器里 this 变成那个对象 → `TypeError: Illegal
 * invocation` → 整页 error 态。node --test 不校验 this，只有真挂载 + 真调用才会暴露，
 * 所以这里用 stub 定时器断言 `this === globalThis`。
 */

const hoisted = vi.hoisted(() => ({
  getOrder: vi.fn(),
  pay: vi.fn(),
  recheck: vi.fn(),
  attachSession: vi.fn(),
  destroySession: vi.fn(),
  recover: vi.fn(),
}))

vi.mock('../src/api', () => ({
  gptRechargeAPI: {
    getOrder: hoisted.getOrder,
    establishBrowser: vi.fn().mockResolvedValue({ data: { data: { csrf_token: 'csrf' } } }),
    pay: hoisted.pay,
    recheck: hoisted.recheck,
    attachSession: hoisted.attachSession,
    destroySession: hoisted.destroySession,
    recover: hoisted.recover,
    plans: vi.fn(),
    submitSession: vi.fn(),
    createOrder: vi.fn(),
  },
}))

vi.mock('../src/composables/usePageSeo', () => ({ usePageSeo: () => {} }))

// app store 在 setup 里调 useHead，挂载级用例不需要 SEO 上下文，直接给语言。
vi.mock('../src/stores/app', () => ({ useAppStore: () => ({ locale: 'zh-CN' }) }))

import RechargeOrder from '../src/views/RechargeOrder.vue'

const ORDER_NO = 'DJ20261227125244867493'

const pendingOrder = {
  order_no: ORDER_NO,
  sku_code: 'PLUS',
  amount: '128.00',
  currency: 'CNY',
  stage: 'pending_payment',
  payment_status: 'unpaid',
  expires_at: '2026-12-27T13:07:44Z',
  allowed_actions: ['pay'],
}

const mountOrderPage = async (url: string = `/recharge/orders/${ORDER_NO}`) => {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/recharge', component: { template: '<div />' } },
      { path: '/recharge/recover', component: { template: '<div />' } },
      { path: '/recharge/orders/:order_no', component: { template: '<div />' } },
      { path: '/about', component: { template: '<div />' } },
    ],
  })
  await router.push(url)
  await router.isReady()
  const i18n = createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })
  const wrapper = mount(RechargeOrder, {
    global: { plugins: [i18n, router, createPinia()] },
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  hoisted.getOrder.mockReset()
  hoisted.pay.mockReset()
})

afterEach(() => {
  restoreHostTimers()
})

describe('充值订单页：轮询定时器', () => {
  it('待支付订单进入详情态，轮询用绑定的浏览器定时器（不再 Illegal invocation）', async () => {
    const timers = stubHostTimers()
    hoisted.getOrder.mockResolvedValue({ data: { data: pendingOrder } })

    const wrapper = await mountOrderPage()

    // 详情态真渲染：单号在页面上，且没有落到整页错误
    expect(wrapper.text()).toContain(ORDER_NO)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.errors.generic)
    // 轮询真的起来了（间隔 15s）
    expect(timers.intervals).toContain(15000)

    // 卸载时定时器必须被清理，且清理调用同样以 window 为主调
    wrapper.unmount()
    expect(timers.cleared).toContain(1)
  })
})

describe('充值订单页：支付发起失败回落', () => {
  it('带 pay_failed=1 落地：展示提示，去支付按钮可用，不自动重发支付', async () => {
    stubHostTimers()
    hoisted.getOrder.mockResolvedValue({ data: { data: pendingOrder } })

    const wrapper = await mountOrderPage(`/recharge/orders/${ORDER_NO}?pay_failed=1`)

    expect(wrapper.text()).toContain(zhCN.gptRecharge.payFailedNotice)
    const payBtn = wrapper.findAll('button').find((b: any) => b.text().includes(zhCN.gptRecharge.payButton))
    expect(payBtn, '去支付按钮必须保留').toBeTruthy()
    expect(payBtn!.attributes('disabled')).toBeUndefined()
    // 回落只提示：不自动重发支付，订单摘要也只拉了一次。
    expect(hoisted.pay).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})

describe('充值订单页：错误文案口径', () => {
  it('纯 JS 异常（无 status）显示本地化通用文案，不把英文原文甩给买家', async () => {
    stubHostTimers()
    const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    // 事故里浏览器抛的就是这个：没有 status/statusCode 的原生 TypeError
    hoisted.getOrder.mockRejectedValue(new TypeError('Illegal invocation'))

    const wrapper = await mountOrderPage()

    expect(wrapper.text()).not.toContain('Illegal invocation')
    expect(wrapper.text()).toContain(zhCN.gptRecharge.errors.generic)
    expect(consoleSpy).toHaveBeenCalled()

    wrapper.unmount()
  })
})

const exitOrder = (over: Record<string, unknown>) => ({
  order_no: ORDER_NO,
  sku_code: 'PLUS',
  amount: '128.00',
  currency: 'CNY',
  stage: 'closed',
  payment_status: 'unpaid',
  allowed_actions: [],
  ...over,
})

// 非成功态：阶段/支付态全部来自后端真实下发值，前端不造进度。
const exitCases = [
  { name: '已关单/超时', stage: 'closed', payment_status: 'unpaid', exit: 'closed' },
  { name: '已退款', stage: 'refunded', payment_status: 'refunded', exit: 'refunded' },
  { name: '需人工复核', stage: 'manual_review', payment_status: 'paid', exit: 'manual_review' },
  { name: '退款处理中', stage: 'refund_pending', payment_status: 'paid', exit: 'refund_pending' },
  { name: '状态未知', stage: 'unknown', payment_status: 'unknown', exit: 'unknown' },
  { name: '支付未完成', stage: 'pending_payment', payment_status: 'canceled', exit: 'payment_canceled' },
] as const

describe('充值订单页：非成功态必须给出路', () => {
  it.each(exitCases)('$name：原因说明 + 下一步 + 可点客服入口 + 单号可复制', async (c) => {
    stubHostTimers()
    hoisted.getOrder.mockResolvedValue({
      data: { data: exitOrder({ stage: c.stage, payment_status: c.payment_status }) },
    })

    const wrapper = await mountOrderPage()
    const bundle = zhCN.gptRecharge

    // 出口横幅：中立原因说明 + 下一步做什么
    const exit = wrapper.find('[data-testid="order-exit"]')
    expect(exit.exists(), '非成功态必须渲染出口横幅').toBe(true)
    expect(wrapper.text()).toContain(bundle.exit[c.exit].reason)
    expect(wrapper.text()).toContain(bundle.exit[c.exit].next)

    // 可点的客服/人工入口：兜底指向站内联系区块（router-link 渲染为 <a>）
    const contact = wrapper.find('[data-testid="order-contact"]')
    expect(contact.exists(), '出口横幅内必须有联系区块').toBe(true)
    expect(contact.find('a[href="/about"]').exists(), '必须有可点的站内联系入口').toBe(true)

    // 订单号可见且可一键复制
    expect(wrapper.text()).toContain(ORDER_NO)
    const copyBtn = wrapper.find('[data-testid="copy-order-no"]')
    expect(copyBtn.exists(), '订单号必须有一键复制按钮').toBe(true)

    // 不泄露内部字段名 / 上游错误原文
    const text = wrapper.text()
    for (const bad of ['check_status', 'frozen_reason', 'upstream_risk', 'Illegal invocation']) {
      expect(text).not.toContain(bad)
    }

    wrapper.unmount()
  })

  // 在途态不是"失败"，不能给失败出口横幅（会给买家"这单完了"的错觉）。
  it.each([
    { name: '等授权', stage: 'awaiting_auth' },
    { name: '排队中', stage: 'queued' },
    { name: '提交中', stage: 'submitting' },
    { name: '处理中', stage: 'processing' },
  ] as const)('$name 在途不渲染出口横幅', async (c) => {
    stubHostTimers()
    hoisted.getOrder.mockResolvedValue({
      data: { data: exitOrder({ stage: c.stage, payment_status: 'paid' }) },
    })

    const wrapper = await mountOrderPage()
    expect(wrapper.find('[data-testid="order-exit"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('充值成功不渲染失败出口横幅', async () => {
    stubHostTimers()
    hoisted.getOrder.mockResolvedValue({
      data: { data: exitOrder({ stage: 'success', payment_status: 'paid' }) },
    })

    const wrapper = await mountOrderPage()
    expect(wrapper.find('[data-testid="order-exit"]').exists()).toBe(false)
    wrapper.unmount()
  })
})