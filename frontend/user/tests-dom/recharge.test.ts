import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import zhCN from '../src/i18n/locales/zh-CN.json'

/**
 * 挂载级用例：这些结论只有把组件真挂起来、真点按钮才能证明——
 * 「缺货档进来不预选、也不静默换成别的档」、「买家改选可售档后不可售提示必须消失」、
 * 「同一路由换 ?plan= 就地重算」、以及会话凭据区块只剩「打开会话页」一个辅助入口、
 * 授权说明只有两条、付款按钮旁不再有找回入口。
 */

const hoisted = vi.hoisted(() => ({
  establishBrowser: vi.fn(),
  plans: vi.fn(),
  submitSession: vi.fn(),
  createOrder: vi.fn(),
  destroySession: vi.fn(),
}))

vi.mock('../src/api', () => ({
  gptRechargeAPI: {
    establishBrowser: hoisted.establishBrowser,
    plans: hoisted.plans,
    submitSession: hoisted.submitSession,
    createOrder: hoisted.createOrder,
    destroySession: hoisted.destroySession,
  },
  parsePlanCatalog: (raw: unknown) => ((raw as { plans?: unknown })?.plans ?? []) as unknown[],
}))

// SEO 头与本次行为无关，避免把 unhead 拖进 DOM 用例。
vi.mock('../src/composables/usePageSeo', () => ({ usePageSeo: () => {} }))

import Recharge from '../src/views/Recharge.vue'

const PLUS_ONLY = {
  data: {
    data: {
      plans: [{ sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true }],
    },
  },
}

/** 造一个本地校验能通过的会话：accessToken 是带 exp 的三段式。 */
const validSession = (expSecondsFromNow = 3600) => {
  const encode = (obj: unknown) =>
    Buffer.from(JSON.stringify(obj)).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
  const payload = encode({ exp: Math.floor(Date.now() / 1000) + expSecondsFromNow })
  return JSON.stringify({ accessToken: `h.${payload}.s`, user: { email: 'buyer@example.com' } })
}

const buildRouter = async (url: string) => {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/recharge', name: 'recharge', component: { template: '<div />' } },
      { path: '/recharge/recover', name: 'recharge-recover', component: { template: '<div />' } },
      { path: '/recharge/orders/:orderNo', name: 'recharge-order', component: { template: '<div />' } },
    ],
  })
  await router.push(url)
  await router.isReady()
  return router
}

const mountPage = async (url: string) => {
  const router = await buildRouter(url)
  const i18n = createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })
  const wrapper = mount(Recharge, {
    global: { plugins: [i18n, router] },
    attachTo: document.body,
  })
  await flushPromises()
  return { wrapper, router }
}

const planButtons = (wrapper: any) => wrapper.findAll('button.theme-float')
const selectedPlanButtons = (wrapper: any) => planButtons(wrapper).filter((b: any) => b.classes().includes('ring-2'))
const clickButtonByText = async (wrapper: any, text: string) => {
  const target = wrapper.findAll('button').find((b: any) => b.text().includes(text))
  expect(target, `找不到按钮：${text}`).toBeTruthy()
  await target.trigger('click')
  await flushPromises()
}

beforeEach(() => {
  hoisted.establishBrowser.mockResolvedValue({ data: { data: { csrf_token: 'csrf' } } })
  hoisted.plans.mockResolvedValue(PLUS_ONLY)
  hoisted.submitSession.mockReset()
  hoisted.createOrder.mockReset()
  hoisted.destroySession.mockReset()
  hoisted.plans.mockClear()
})

describe('充值页：档位预选与提示', () => {
  it('带 ?plan=pro100 但目录只有 PLUS 时：不预选任何档，且给出不可售提示', async () => {
    const { wrapper } = await mountPage('/recharge?plan=pro100')
    expect(planButtons(wrapper)).toHaveLength(1)
    expect(selectedPlanButtons(wrapper)).toHaveLength(0)
    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    // 不预选 → 按钮禁用，买不了「不是自己选的那一档」
    const buy = wrapper.findAll('button').find((b: any) => b.text().includes(zhCN.gptRecharge.buyButton))
    expect(buy?.attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('带 ?plan=plus 时预选 PLUS', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const selected = selectedPlanButtons(wrapper)
    expect(selected).toHaveLength(1)
    expect(selected[0].text()).toContain('PLUS')
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
    wrapper.unmount()
  })

  it('买家改选可售档后，不可售提示立刻消失（M2）', async () => {
    const { wrapper } = await mountPage('/recharge?plan=pro100')
    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    await planButtons(wrapper)[0].trigger('click')
    await flushPromises()
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
    expect(selectedPlanButtons(wrapper)).toHaveLength(1)
    wrapper.unmount()
  })

  it('同一路由只换 ?plan= 时就地重算，不重取目录、不闪骨架（M3）', async () => {
    const { wrapper, router } = await mountPage('/recharge?plan=pro100')
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(selectedPlanButtons(wrapper)).toHaveLength(0)

    await router.push('/recharge?plan=plus')
    await flushPromises()
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(selectedPlanButtons(wrapper)).toHaveLength(1)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
    wrapper.unmount()
  })
})

describe('充值页：会话凭据区块', () => {
  it('只有「打开 ChatGPT 会话页」一个辅助按钮：新标签外链、带 noopener noreferrer', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const link = wrapper.find('a[href="https://chatgpt.com/api/auth/session"]')
    expect(link.exists()).toBe(true)
    expect(link.attributes('target')).toBe('_blank')
    expect(link.attributes('rel')).toBe('noopener noreferrer')
    expect(link.text()).toContain(zhCN.gptRecharge.openSessionButton)

    // 剪贴板按钮已下线：辅助入口只剩这一个，页面也不再出现任何「从剪贴板…」按钮
    const helperButtons = wrapper.findAll('button').filter((b: any) => b.text().includes('ChatGPT'))
    expect(helperButtons).toHaveLength(0)
    expect(wrapper.find('[role="status"]').exists()).toBe(false)
    expect(wrapper.find('textarea').exists()).toBe(true)
    wrapper.unmount()
  })

  it('提交进行中时，输入框与勾选框整体禁用（凭据不会被改掉）', async () => {
    // 让第一次提交停在 pending：submitting 一直是 true
    hoisted.submitSession.mockReturnValue(new Promise(() => {}))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    const checkbox = wrapper.find('[role="checkbox"]')
    expect(checkbox.exists()).toBe(true)
    await checkbox.trigger('click')
    await flushPromises()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)

    expect(wrapper.find('textarea').attributes('disabled')).toBeDefined()
    expect(wrapper.find('input[type="text"]').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })
})

describe('充值页：授权说明与操作行', () => {
  it('授权说明只有两条，且都是指定的质保口径', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const bullets = wrapper.findAll('ul li')
    expect(bullets).toHaveLength(2)
    expect(bullets[0].text()).toBe(zhCN.gptRecharge.consentPoint1)
    expect(bullets[1].text()).toBe(zhCN.gptRecharge.consentPoint2)
    expect(bullets[1].text()).toContain('质保30天')
    wrapper.unmount()
  })

  it('付款按钮旁没有「找回我的充值单」入口，只留付款按钮', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.recoverTitle)
    const actionRow = wrapper.findAll('button').filter((b: any) =>
      b.text().includes(zhCN.gptRecharge.buyButton),
    )
    expect(actionRow).toHaveLength(1)
    wrapper.unmount()
  })
})
