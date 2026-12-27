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

describe('充值页：账号确认卡', () => {
  /** 提交会话后把快照塞进同一次响应；下单接口直接回空单，停留在本页便于断言卡片。 */
  const fillAndSubmit = async (wrapper: any, account: Record<string, unknown> | null) => {
    hoisted.submitSession.mockResolvedValue({ data: { data: { session_ref: 'sess-1', expires_at: '', account } } })
    hoisted.createOrder.mockResolvedValue({ data: { data: {} } })
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await wrapper.find('[role="checkbox"]').trigger('click')
    await flushPromises()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
  }

  const buyButton = (wrapper: any) =>
    wrapper.findAll('button').find((b: any) => b.text().includes(zhCN.gptRecharge.buyButton))

  it('可充值（none）：头像首字母、姓名/邮箱、套餐胶囊、无订阅文案与绿色状态点齐全', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'zhang.san@example.com',
      name: 'Zhang San',
      plan_type: 'free',
      plan_label: 'Free',
      active_until: '',
      subscription_status: 'none',
      check_status: 'ok',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Zhang San')
    expect(card.text()).toContain('zhang.san@example.com')
    expect(card.text()).toContain('Free')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.noSubscription)
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.canRecharge)
    expect(card.find('.h-2').classes()).toContain('bg-success')
    wrapper.unmount()
  })

  it('订阅未到期（active）：按钮禁用，按钮下方给出未到期原因', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'active@example.com',
      name: 'Li Si',
      plan_type: 'plus',
      plan_label: 'Plus',
      active_until: '2026-01-26T00:00:00Z',
      subscription_status: 'active',
      check_status: 'ok',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Li Si')
    expect(card.text()).toContain('active@example.com')
    expect(card.text()).toContain('Plus')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.activeSubscription)
    expect(card.text()).toContain('2026-01-26')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.activeHint)
    expect(card.find('.h-2').classes()).toContain('bg-destructive')

    const buy = buyButton(wrapper)
    expect(buy?.attributes('disabled')).toBeDefined()
    // 按钮下方原因行与卡片状态文案一致
    expect(wrapper.text()).toContain(zhCN.gptRecharge.accountCard.activeSubscription)
    // 快照已判定未到期：不再发注定被拒的下单请求，也不销毁刚提交的会话。
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.destroySession).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain(zhCN.gptRecharge.accountCard.activeHint)
    // 业务规则不是报错：顶部不得出现 destructive 报错条。
    expect(wrapper.findAll('[role="alert"]').some((a: any) => a.classes().some((c: string) => c.includes('destructive')))).toBe(false)
    wrapper.unmount()
  })

  it('已过期（expired）：展示到期日期与已过期文案，状态点仍为可充值', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'old@example.com',
      name: 'Wang Wu',
      plan_type: 'pro',
      plan_label: 'Pro',
      active_until: '2026-01-10T00:00:00Z',
      subscription_status: 'expired',
      check_status: 'ok',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Wang Wu')
    expect(card.text()).toContain('old@example.com')
    expect(card.text()).toContain('Pro')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.expiredAt.replace('{date}', '2026-01-10'))
    expect(card.text()).toContain('2026-01-10')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.canRecharge)
    expect(card.find('.h-2').classes()).toContain('bg-success')
    wrapper.unmount()
  })

  it('核验不可用（unavailable）：按钮保持可点，页面顶部出现中性警示条（非破坏性样式）', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'ghost@example.com',
      name: '',
      plan_type: '',
      plan_label: '',
      active_until: '',
      subscription_status: 'unknown',
      check_status: 'unavailable',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    // name 缺失时退化到邮箱本地部分
    expect(card.text()).toContain('ghost')
    expect(card.text()).toContain('ghost@example.com')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.statusUnknown)
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.planUnknown)
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.unavailableHint)

    const alerts = wrapper.findAll('[role="alert"]')
    const warning = alerts.find((a: any) => a.text().includes(zhCN.gptRecharge.accountCard.unavailableWarning))
    expect(warning, '顶部应有中性警示条').toBeTruthy()
    expect(warning.classes().some((c: string) => c.includes('destructive'))).toBe(false)

    // 提交成功后凭据框已清空，按钮按既有规则禁用；补回一段有效会话后再验证本卡片闸门没有额外禁用它。
    await wrapper.find('textarea').setValue(validSession())
    const buy = buyButton(wrapper)
    expect(buy?.attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('下单遇到核验不可用（HTTP 503）：页面显示后端本地化文案，不是"网络错误"或通用兜底', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const backendMsg = '暂时无法核验账号订阅状态，请稍后重试。'
    hoisted.submitSession.mockResolvedValue({
      data: {
        data: {
          session_ref: 'sess-1',
          expires_at: '',
          account: { subscription_status: 'unknown', check_status: 'unavailable', checked_at: '' },
        },
      },
    })
    // 真实传输层（src/api/client.ts）对非 2xx + JSON body 的产出：Error 带 status/statusCode 与后端 msg。
    hoisted.createOrder.mockRejectedValue(Object.assign(new Error(backendMsg), { status: 503, statusCode: 503 }))

    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await wrapper.find('[role="checkbox"]').trigger('click')
    await flushPromises()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    const alerts = wrapper.findAll('[role="alert"]')
    const shown = alerts.find((a: any) => a.text().includes(backendMsg))
    expect(shown, '必须原样展示后端文案').toBeTruthy()
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.errors.network)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.errors.generic)
    // 会话引用仍在，买家可以点重试（不跳走、不清空联系方式）。
    expect(wrapper.find('input[type="text"]').element.value).toBe('buyer@example.com')
    wrapper.unmount()
  })

  it('响应没有 account 对象（旧后端）：不渲染卡片、不抛异常', async () => {
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, null)
    expect(wrapper.find('div[aria-label]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.accountCard.canRecharge)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.accountCard.statusUnknown)
    expect(errorSpy).not.toHaveBeenCalled()
    errorSpy.mockRestore()
    wrapper.unmount()
  })
})
