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