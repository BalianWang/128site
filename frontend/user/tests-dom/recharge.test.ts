import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import zhCN from '../src/i18n/locales/zh-CN.json'

/**
 * 挂载级用例：这些结论只有把组件真挂起来、真点按钮才能证明——
 * 「粘贴后 400ms 防抖自动探测，无需点击」「同一段内容不重复探测」「探测失败保留输入」、
 * 「已有会话引用不再重复提交、直接下单」「在订账号置灰且不发下单请求」、
 * 「授权说明默认勾选、取消后仍被拦」，以及档位预选 / 会话凭据区块 / 找回入口回归。
 */

const hoisted = vi.hoisted(() => ({
  establishBrowser: vi.fn(),
  plans: vi.fn(),
  submitSession: vi.fn(),
  createOrder: vi.fn(),
  pay: vi.fn(),
  destroySession: vi.fn(),
}))

vi.mock('../src/api', () => ({
  gptRechargeAPI: {
    establishBrowser: hoisted.establishBrowser,
    plans: hoisted.plans,
    submitSession: hoisted.submitSession,
    createOrder: hoisted.createOrder,
    pay: hoisted.pay,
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
      plans: [{ sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true, available: 5 }],
    },
  },
}

const SOLD_OUT = {
  data: {
    data: {
      plans: [{ sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: false, available: 0 }],
    },
  },
}

/**
 * 线上真实形状的目录：PRO50/PRO20/PRO5 三档售罄（available=0、saleable=false），
 * 只有 PLUS 有货。顺序即面板里的顺序。
 */
const FOUR_TIERS = {
  data: {
    data: {
      plans: [
        { sku_id: '6', sku_code: 'PRO50', name: 'PRO50', price: '3128.00', currency: 'CNY', saleable: false, available: 0 },
        { sku_id: '5', sku_code: 'PRO20', name: 'PRO20', price: '1128.00', currency: 'CNY', saleable: false, available: 0 },
        { sku_id: '4', sku_code: 'PRO5', name: 'PRO5', price: '658.00', currency: 'CNY', saleable: false, available: 0 },
        { sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true, available: 1 },
      ],
    },
  },
}

// 目录响应按用例切换：首次加载与点击时的实时库存闸可分别返回不同结果。
let plansResponse: any = PLUS_ONLY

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

/** 套餐选择器：触发器（combobox）+ 展开后的选项（option）。 */
const planTrigger = (wrapper: any) => wrapper.find('button[role="combobox"]')
const planOptions = (wrapper: any) => wrapper.findAll('[role="option"]')
const openPlanPanel = async (wrapper: any) => {
  await planTrigger(wrapper).trigger('click')
  await flushPromises()
}
const triggerText = (wrapper: any) => planTrigger(wrapper).text()
const selectedOption = (wrapper: any) => wrapper.find('[role="option"][aria-selected="true"]')
const choosePlanByText = async (wrapper: any, text: string) => {
  if (planTrigger(wrapper).attributes('aria-expanded') !== 'true') await openPlanPanel(wrapper)
  const target = planOptions(wrapper).find((o: any) => o.text().includes(text))
  expect(target, `面板里找不到档位：${text}`).toBeTruthy()
  await target!.trigger('click')
  await flushPromises()
}
const clickButtonByText = async (wrapper: any, text: string) => {
  const target = wrapper.findAll('button').find((b: any) => b.text().includes(text))
  expect(target, `找不到按钮：${text}`).toBeTruthy()
  await target.trigger('click')
  await flushPromises()
}

const buyButton = (wrapper: any) =>
  wrapper.findAll('button').find((b: any) => b.text().includes(zhCN.gptRecharge.buyButton))

/** 第三态：选中档已售罄时的「联系客服补货」按钮。 */
const restockButton = (wrapper: any) =>
  wrapper.findAll('button').find((b: any) => b.text().includes(zhCN.common.planRestock))

/** 卡片底部状态带里的状态点（第一个 span）。 */
const statusDot = (card: any) => card.find('[role="status"]').findAll('span')[0]

/** 卡片内某段文案出现的次数（用于断言结论只出现一次）。 */
const countInCard = (card: any, text: string) => card.element.textContent!.split(text).length - 1

/** 会话成功回执：account 为 null 时整块不渲染卡片。 */
const sessionResponse = (account: Record<string, unknown> | null) => ({
  data: { data: { session_ref: 'sess-1', expires_at: '', account } },
})

const rechargeableAccount = (overrides: Record<string, unknown> = {}) => ({
  email: 'zhang.san@example.com',
  name: 'Zhang San',
  plan_type: 'free',
  plan_label: 'Free',
  active_until: '',
  subscription_status: 'none',
  check_status: 'ok',
  ...overrides,
})

let storageSpy: ReturnType<typeof vi.spyOn>

beforeEach(() => {
  hoisted.establishBrowser.mockResolvedValue({ data: { data: { csrf_token: 'csrf' } } })
  plansResponse = PLUS_ONLY
  hoisted.plans.mockReset()
  // 每次返回深拷贝：页面在库存闸里会把本地条目就地标成售罄，不能污染共享夹具。
  hoisted.plans.mockImplementation(() => Promise.resolve(structuredClone(plansResponse)))
  hoisted.submitSession.mockReset()
  hoisted.createOrder.mockReset()
  hoisted.pay.mockReset()
  hoisted.destroySession.mockReset()
  // 默认支付响应：无 pay_url / 二维码 / processing，落到订单页兜底路径。
  hoisted.pay.mockResolvedValue({ data: { data: {} } })
  storageSpy = vi.spyOn(Storage.prototype, 'setItem')
})

afterEach(() => {
  storageSpy.mockRestore()
})

describe('充值页：档位预选与提示', () => {
  it('带 ?plan=pro100 但目录只有 PLUS 时：不预选任何档，且给出不可售提示', async () => {
    const { wrapper } = await mountPage('/recharge?plan=pro100')
    // 不预选 → 触发器退回占位文案，按钮禁用，买不了「不是自己选的那一档」
    expect(triggerText(wrapper)).toContain(zhCN.gptRecharge.selectPlan)
    expect(triggerText(wrapper)).not.toContain('PLUS')
    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    const buy = wrapper.findAll('button').find((b: any) => b.text().includes(zhCN.gptRecharge.buyButton))
    expect(buy?.attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('带 ?plan=plus 时预选 PLUS', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(triggerText(wrapper)).toContain('PLUS')
    expect(triggerText(wrapper)).toContain('128.00')
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
    wrapper.unmount()
  })

  it('买家改选可售档后，不可售提示立刻消失（M2）', async () => {
    const { wrapper } = await mountPage('/recharge?plan=pro100')
    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    await choosePlanByText(wrapper, 'PLUS')
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
    expect(triggerText(wrapper)).toContain('PLUS')
    wrapper.unmount()
  })

  it('同一路由只换 ?plan= 时就地重算，不重取目录、不闪骨架（M3）', async () => {
    const { wrapper, router } = await mountPage('/recharge?plan=pro100')
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(triggerText(wrapper)).toContain(zhCN.gptRecharge.selectPlan)

    await router.push('/recharge?plan=plus')
    await flushPromises()
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(triggerText(wrapper)).toContain('PLUS')
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
    wrapper.unmount()
  })
})

describe('充值页：套餐下拉选择器', () => {
  it('直接打开（无 ?plan=）：默认选中第一个可售档，跳过前面售罄的档', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge')
    const trigger = planTrigger(wrapper)
    expect(trigger.attributes('role')).toBe('combobox')
    expect(trigger.attributes('aria-expanded')).toBe('false')
    expect(trigger.attributes('aria-haspopup')).toBe('listbox')
    // 收起态不渲染 listbox，就不留悬空的 aria-controls（展开后再指向面板，见下方展开用例）
    expect(trigger.attributes('aria-controls')).toBeUndefined()
    // 前三档都售罄 → 落 PLUS（第一个能买的），不是 PRO50
    expect(trigger.text()).toContain('PLUS')
    expect(trigger.text()).toContain('128.00')
    expect(trigger.text()).not.toContain(zhCN.gptRecharge.stockSoldOut)
    wrapper.unmount()
  })

  it('?plan= 是认不出来的值（SKU 编码 / 乱码）时，退回第一个可售档', async () => {
    plansResponse = FOUR_TIERS
    for (const bad of ['PRO20', 'pro20', 'plus9', '%%%']) {
      const { wrapper } = await mountPage(`/recharge?plan=${encodeURIComponent(bad)}`)
      expect(triggerText(wrapper), `?plan=${bad} 应落到第一个可售档`).toContain('PLUS')
      expect(wrapper.text()).not.toContain(zhCN.gptRecharge.planUnavailable)
      wrapper.unmount()
    }
  })

  it('展开面板：四档齐列，售罄档带库存徽标，当前档是唯一 aria-selected=true', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await openPlanPanel(wrapper)

    expect(planTrigger(wrapper).attributes('aria-expanded')).toBe('true')
    expect(planTrigger(wrapper).attributes('aria-controls')).toBe('recharge-plan-listbox')
    const options = planOptions(wrapper)
    expect(options).toHaveLength(4)
    expect(options.map((o: any) => o.text().replace(/\s+/g, ' ').trim())).toEqual([
      expect.stringContaining('PRO50'),
      expect.stringContaining('PRO20'),
      expect.stringContaining('PRO5'),
      expect.stringContaining('PLUS'),
    ])
    // 三档售罄各带一次徽标，PLUS 不带
    const badges = planOptions(wrapper).filter((o: any) => o.text().includes(zhCN.gptRecharge.stockSoldOut))
    expect(badges).toHaveLength(3)
    expect(options[3].text()).not.toContain(zhCN.gptRecharge.stockSoldOut)
    // 价格右对齐 + 等宽数字
    for (const o of options) {
      const price = o.findAll('span').find((sp: any) => sp.classes().includes('tabular-nums'))
      expect(price, '每档价格必须用等宽数字').toBeTruthy()
    }
    // 选中标记唯一
    const selected = planOptions(wrapper).filter((o: any) => o.attributes('aria-selected') === 'true')
    expect(selected).toHaveLength(1)
    expect(selected[0].text()).toContain('PLUS')
    wrapper.unmount()
  })

  it('点某档：选中、收起、焦点回到触发器', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await openPlanPanel(wrapper)
    const target = planOptions(wrapper)[1]
    await target.trigger('click')
    await flushPromises()

    expect(planTrigger(wrapper).attributes('aria-expanded')).toBe('false')
    expect(planOptions(wrapper)).toHaveLength(0)
    expect(triggerText(wrapper)).toContain('PRO20')
    expect(triggerText(wrapper)).toContain('1128.00')
    expect(triggerText(wrapper)).toContain(zhCN.gptRecharge.stockSoldOut)
    expect(document.activeElement).toBe(planTrigger(wrapper).element)
    wrapper.unmount()
  })

  it('Esc 关闭面板且不改变选择', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await openPlanPanel(wrapper)
    await planTrigger(wrapper).trigger('keydown', { key: 'Escape' })
    await flushPromises()

    expect(planTrigger(wrapper).attributes('aria-expanded')).toBe('false')
    expect(planOptions(wrapper)).toHaveLength(0)
    expect(triggerText(wrapper)).toContain('PLUS')
    expect(restockButton(wrapper)).toBeUndefined()
    wrapper.unmount()
  })

  it('点面板外关闭且不改变选择', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await openPlanPanel(wrapper)
    document.body.dispatchEvent(new Event('pointerdown', { bubbles: true }))
    await flushPromises()

    expect(planTrigger(wrapper).attributes('aria-expanded')).toBe('false')
    expect(triggerText(wrapper)).toContain('PLUS')
    wrapper.unmount()
  })

  it('键盘：方向键打开并移动 aria-activedescendant，Enter 选中', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const trigger = planTrigger(wrapper)

    // 关闭态按 ↓ 展开，高亮停在当前档（PLUS = 第 4 项）
    await trigger.trigger('keydown', { key: 'ArrowDown' })
    await flushPromises()
    expect(trigger.attributes('aria-expanded')).toBe('true')
    expect(trigger.attributes('aria-activedescendant')).toBe('recharge-plan-option-3')

    // 连按两次 ↑ 移到 PRO20（第 2 项），Enter 选中
    await trigger.trigger('keydown', { key: 'ArrowUp' })
    await trigger.trigger('keydown', { key: 'ArrowUp' })
    await flushPromises()
    // option id 用 sku_id 收尾：PRO20 是 sku_id=5
    expect(trigger.attributes('aria-activedescendant')).toBe('recharge-plan-option-5')

    await trigger.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(trigger.attributes('aria-expanded')).toBe('false')
    expect(triggerText(wrapper)).toContain('PRO20')
    wrapper.unmount()
  })

  it('键盘：Home / End 跳到首尾，Tab 收起但不动选择', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const trigger = planTrigger(wrapper)

    await trigger.trigger('keydown', { key: 'ArrowDown' })
    await trigger.trigger('keydown', { key: 'Home' })
    // 首项 PRO50 的 sku_id=6
    expect(trigger.attributes('aria-activedescendant')).toBe('recharge-plan-option-6')
    await trigger.trigger('keydown', { key: 'End' })
    expect(trigger.attributes('aria-activedescendant')).toBe('recharge-plan-option-3')

    await trigger.trigger('keydown', { key: 'Tab' })
    await flushPromises()
    expect(trigger.attributes('aria-expanded')).toBe('false')
    expect(triggerText(wrapper)).toContain('PLUS')
    wrapper.unmount()
  })

  it('切换档位不清空已填的联系方式与会话内容', async () => {
    plansResponse = FOUR_TIERS
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())

    await choosePlanByText(wrapper, 'PRO20')
    await flushPromises()

    expect((wrapper.find('input[type="text"]').element as HTMLInputElement).value).toBe('buyer@example.com')
    expect((wrapper.find('textarea').element as HTMLTextAreaElement).value).toBe(validSession())
    expect(triggerText(wrapper)).toContain('PRO20')
    wrapper.unmount()
  })

  it('库存未知（available 缺失）：触发器与面板都标「库存待确认」，仍可选', async () => {
    plansResponse = {
      data: {
        data: {
          plans: [{ sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true }],
        },
      },
    }
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(triggerText(wrapper)).toContain(zhCN.gptRecharge.stockUnknown)
    await openPlanPanel(wrapper)
    expect(planOptions(wrapper)[0].text()).toContain(zhCN.gptRecharge.stockUnknown)
    expect(restockButton(wrapper)).toBeUndefined()
    wrapper.unmount()
  })

  it('全部档都买不了：不预选、触发器给占位、付款禁用', async () => {
    plansResponse = {
      data: {
        data: {
          plans: [
            { sku_id: '6', sku_code: 'PRO50', name: 'PRO50', price: '3128.00', currency: 'CNY', saleable: true, available: 0 },
            { sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: false, available: 9 },
          ],
        },
      },
    }
    const { wrapper } = await mountPage('/recharge')
    expect(triggerText(wrapper)).toContain(zhCN.gptRecharge.selectPlan)
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })
})

describe('充值页：会话凭据区块', () => {
  it('操作说明是四步有序列表：文案逐字、list-decimal、与授权说明共用同一套排版 token', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const steps = wrapper.findAll('ol li')
    expect(steps).toHaveLength(4)

    // 逐字断言（zh-CN 原文，一个标点都不许改）
    const expected = [
      zhCN.gptRecharge.sessionStep1,
      zhCN.gptRecharge.sessionStep2,
      zhCN.gptRecharge.sessionStep3,
      zhCN.gptRecharge.sessionStep4,
    ]
    expect(steps.map((s: any) => s.text())).toEqual(expected)
    // 快捷键串必须真的出现在页面上（不是只躺在语言包里）
    expect(steps[2].text()).toContain('⌘/Ctrl+A')
    expect(steps[2].text()).toContain('Ctrl+A')
    expect(steps[2].text()).toContain('⌘+C')
    expect(steps[3].text()).toContain('⌘/Ctrl+V')
    expect(steps[3].text()).toContain('Ctrl+V')

    const list = wrapper.get('ol')
    expect(list.classes()).toContain('list-decimal')
    expect(list.classes()).toContain('space-y-1')
    expect(list.classes()).toContain('pl-5')
    expect(list.classes()).toContain('text-muted-foreground')
    // 与授权说明那个 ul 同一套间距/缩进/颜色 token（只允许编号样式不同）
    const consent = wrapper.get('ul')
    for (const token of ['space-y-1', 'pl-5', 'text-muted-foreground']) {
      expect(consent.classes()).toContain(token)
    }
    // 每一步都不自带颜色/字重（上次刚统一过：不许某一步单独加粗加深）
    for (const [index, step] of steps.entries()) {
      const own = step.classes().filter((c: string) => /^(text-|font-|leading-|tracking-)/.test(c))
      expect(own, `第 ${index + 1} 步自己带了排版 class：${own.join(',')}`).toEqual([])
    }
    wrapper.unmount()
  })

  it('输入框 placeholder 是「粘贴会话页全部内容（JSON），务必完整」', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(wrapper.get('textarea').attributes('placeholder')).toBe('粘贴会话页全部内容（JSON），务必完整')
    expect(zhCN.gptRecharge.sessionPlaceholder).toBe('粘贴会话页全部内容（JSON），务必完整')
    wrapper.unmount()
  })

  it('只有「进入 ChatGPT 会话页」一个辅助按钮：新标签外链、带 noopener noreferrer', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const link = wrapper.find('a[href="https://chatgpt.com/api/auth/session"]')
    expect(link.exists()).toBe(true)
    expect(link.attributes('target')).toBe('_blank')
    expect(link.attributes('rel')).toBe('noopener noreferrer')
    // 按钮标题与第 2 步的指代必须是同一个名字（正文里保留无空格写法，按钮里有空格）
    expect(link.text()).toBe('进入 ChatGPT 会话页')
    expect(link.text()).toContain(zhCN.gptRecharge.openSessionButton)
    expect(zhCN.gptRecharge.sessionStep2).toContain('进入ChatGPT会话页')

    // 剪贴板按钮已下线：辅助入口只剩这一个，页面也不再出现任何「从剪贴板…」按钮
    const helperButtons = wrapper.findAll('button').filter((b: any) => b.text().includes('ChatGPT'))
    expect(helperButtons).toHaveLength(0)
    expect(wrapper.find('[role="status"]').exists()).toBe(false)
    expect(wrapper.find('textarea').exists()).toBe(true)
    wrapper.unmount()
  })

  it('探测进行中：输入框与勾选框保持可用，不冻结整个页面', async () => {
    // 让第一次探测停在 pending：probing 一直是 true，但输入与勾选框不得被禁用。
    hoisted.submitSession.mockReturnValue(new Promise(() => {}))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    // 没有会话引用时点付款：直接进入探测，submitSession 挂起。
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)

    expect(wrapper.find('textarea').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('input[type="text"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[role="checkbox"]').attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('全程不落 localStorage / sessionStorage，页面不出现凭据留存或有效期字样', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    vi.advanceTimersByTime(400)
    await flushPromises()

    expect(storageSpy).not.toHaveBeenCalled()
    const pageText = wrapper.text()
    expect(pageText).not.toContain('加密保存')
    expect(pageText).not.toContain('30 分钟')
    expect(pageText).not.toContain('30分鐘')
    expect(pageText).not.toContain('valid for 30')
    expect(pageText).not.toContain('TTL')
    expect(pageText).not.toContain('cached')
    wrapper.unmount()
    vi.useRealTimers()
  })
})

describe('充值页：授权说明与操作行', () => {
  it('授权说明只有两条，且两条排版完全一致（不再一条加粗加深、一条常规灰）', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const bullets = wrapper.findAll('ul li')
    expect(bullets).toHaveLength(2)
    expect(bullets[0].text()).toBe(zhCN.gptRecharge.consentPoint1)
    expect(bullets[1].text()).toBe(zhCN.gptRecharge.consentPoint2)
    expect(bullets[1].text()).toContain('质保30天')

    // 守卫：两条 li 的 class 逐字相同，且都不自带颜色/字重/行高类。
    // 排版只由上面那个 ul（text-muted-foreground）决定 —— 任何一条被单独加 `font-semibold`
    // 或 `text-foreground` 都会在这里断掉。
    const classOf = (node: any) => node.attributes('class') ?? ''
    expect(classOf(bullets[0])).toBe(classOf(bullets[1]))
    for (const [index, bullet] of bullets.entries()) {
      const own = bullet.classes().filter((c: string) => /^(text-|font-|leading-|tracking-)/.test(c))
      expect(own, `第 ${index + 1} 条自己带了排版 class：${own.join(',')}`).toEqual([])
    }
    const list = wrapper.get('ul')
    expect(list.classes()).toContain('text-muted-foreground')
    expect(list.classes()).toContain('list-disc')
    wrapper.unmount()
  })

  it('复选框文案是「我已阅读并同意下面说明」，不再出现「上述 / 授权说明」措辞', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(zhCN.gptRecharge.consentCheck).toBe('我已阅读并同意下面说明')
    // 从列表项反查它所在的 <label>，避免误取页面上别的 label
    const consentLabel = wrapper.get('ul li').element.closest('label')
    expect(consentLabel).not.toBeNull()
    const labelText = consentLabel!.textContent ?? ''
    expect(labelText).toContain(zhCN.gptRecharge.consentCheck)
    expect(labelText).not.toContain('上述')
    expect(labelText).not.toContain('授权说明')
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

  it('授权说明默认勾选；取消勾选后付款按钮置灰，不发任何请求', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    hoisted.createOrder.mockResolvedValue({ data: { data: {} } })
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const checkbox = wrapper.find('[role="checkbox"]')
    // 进入页面即勾选：默认值为 true，不随后端校验绕过。
    expect(checkbox.attributes('data-state')).toBe('checked')

    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    await checkbox.trigger('click')
    await flushPromises()
    expect(checkbox.attributes('data-state')).toBe('unchecked')

    // 授权未勾选：付款按钮直接置灰，点不到；会话探测与下单都不得发生。
    const buy = buyButton(wrapper)
    expect(buy?.attributes('disabled')).toBeDefined()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.submitSession).not.toHaveBeenCalled()
    wrapper.unmount()
    vi.useRealTimers()
  })
})

describe('充值页：自动探测', () => {
  it('粘贴后无需点击：400ms 防抖后自动提交会话，卡片渲染姓名/套餐', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const session = validSession()
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(session)
    await flushPromises()

    // 粘贴当下不发请求；推进防抖时长后才自动探测一次。
    expect(hoisted.submitSession).not.toHaveBeenCalled()
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Zhang San')
    expect(card.text()).toContain('zhang.san@example.com')
    expect(card.text()).toContain('Free')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('探测成功后：输入框原文保留、可复制，不是 password / readonly', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const session = validSession()
    await wrapper.find('textarea').setValue(session)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()

    const textarea = wrapper.find('textarea')
    expect(textarea.element.value).toBe(session)
    expect(textarea.attributes('type')).not.toBe('password')
    expect(textarea.attributes('readonly')).toBeUndefined()
    expect(textarea.element.getAttribute('readonly')).toBeNull()
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('同一段内容不重复探测：成功后再贴同一段，以及 watch 抖动，submitSession 仍只调一次', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const sessionA = validSession(3600)

    // watch 抖动：400ms 内连续改两次，防抖只留最后一次。
    await wrapper.find('textarea').setValue(sessionA)
    await wrapper.find('textarea').setValue(validSession(7200))
    await wrapper.find('textarea').setValue(sessionA)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    // 成功后原文仍在；再贴回同一段内容，不重复请求。
    expect(wrapper.find('textarea').element.value).toBe(sessionA)
    await wrapper.find('textarea').setValue(sessionA)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('探测失败：输入原样保留、错误可见、不发下单请求', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockRejectedValue(Object.assign(new Error('bad session'), { status: 400, statusCode: 400 }))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const session = validSession()
    await wrapper.find('textarea').setValue(session)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()

    expect(wrapper.find('textarea').element.value).toBe(session)
    const alerts = wrapper.findAll('[role="alert"]')
    expect(alerts.some((a: any) => a.text().includes('bad session'))).toBe(true)
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('探测成功后再点付款：复用同一 session_ref，不重复提交会话，createOrder 只调一次', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    // 下单复用本轮探测产生的同一个 session_ref，不重新提交会话。
    expect(hoisted.createOrder.mock.calls[0][0].session_ref).toBe('sess-1')
    expect(router.currentRoute.value.path).toBe('/recharge/orders/R2026001')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('探测在途时点付款：复用同一次请求，不重复提交会话', async () => {
    vi.useFakeTimers()
    let release!: (value: unknown) => void
    hoisted.submitSession.mockReturnValue(new Promise((resolve) => { release = resolve }))
    hoisted.createOrder.mockResolvedValue({ data: { data: {} } })
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()

    // 防抖到点，探测发出但仍未回来。
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    // 此时点付款：必须复用那次在途请求，不得再发一次提交会话。
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    release(sessionResponse(rechargeableAccount()))
    await flushPromises()
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('探测在途时手动清空再贴同一段：重新发起探测，不卡在核验中', async () => {
    vi.useFakeTimers()
    let releaseFirst!: (value: unknown) => void
    hoisted.submitSession
      .mockReturnValueOnce(new Promise((resolve) => { releaseFirst = resolve }))
      .mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const session = validSession()
    await wrapper.find('textarea').setValue(session)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    // 在途时清空再贴回同一段：旧任务已作废，必须重新探测一次。
    await wrapper.find('textarea').setValue('')
    await flushPromises()
    await wrapper.find('textarea').setValue(session)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(2)
    expect(wrapper.find('div[aria-label]').exists()).toBe(true)

    // 旧响应迟到：已被序号作废，不得覆盖卡片状态。
    releaseFirst(sessionResponse(rechargeableAccount({ email: 'old@example.com', name: 'Old Account' })))
    await flushPromises()
    expect(wrapper.find('div[aria-label]').text()).not.toContain('Old Account')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('竞态：上一次请求未回来时内容又变，旧响应迟到不得覆盖新卡片', async () => {
    vi.useFakeTimers()
    let resolveA!: (value: unknown) => void
    let resolveB!: (value: unknown) => void
    const pendingA = new Promise((resolve) => { resolveA = resolve })
    const pendingB = new Promise((resolve) => { resolveB = resolve })
    hoisted.submitSession.mockReturnValueOnce(pendingA).mockReturnValueOnce(pendingB)
    const { wrapper } = await mountPage('/recharge?plan=plus')

    await wrapper.find('textarea').setValue(validSession(3600))
    vi.advanceTimersByTime(400)
    await flushPromises()
    await wrapper.find('textarea').setValue(validSession(7200))
    vi.advanceTimersByTime(400)
    await flushPromises()

    // 旧回执迟到：A 账号不得覆盖 B 账号卡片。
    resolveA({ data: { data: { session_ref: 'sess-A', expires_at: '', account: { name: 'Account A', subscription_status: 'none', check_status: 'ok' } } } })
    await flushPromises()
    resolveB({ data: { data: { session_ref: 'sess-B', expires_at: '', account: { name: 'Account B', subscription_status: 'none', check_status: 'ok' } } } })
    await flushPromises()

    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Account B')
    expect(card.text()).not.toContain('Account A')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('改文本后：旧 session_ref 被销毁并重新探测，卡片换成新账号', async () => {
    vi.useFakeTimers()
    hoisted.submitSession
      .mockResolvedValueOnce(sessionResponse(rechargeableAccount({ email: 'first@example.com', name: 'First' })))
      .mockResolvedValueOnce({ data: { data: { session_ref: 'sess-2', expires_at: '', account: rechargeableAccount({ email: 'second@example.com', name: 'Second' }) } } })
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('textarea').setValue(validSession(3600))
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)
    expect(hoisted.destroySession).not.toHaveBeenCalled()

    // 换成另一段会话：旧引用先尽力销毁，再发新探测。
    await wrapper.find('textarea').setValue(validSession(7200))
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(2)
    expect(hoisted.destroySession).toHaveBeenCalledWith('sess-1')
    const card = wrapper.find('div[aria-label]')
    expect(card.text()).toContain('Second')
    expect(card.text()).not.toContain('First')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('改文本后：卡片与旧引用立即作废，不等防抖到期', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('textarea').setValue(validSession(3600))
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(wrapper.find('div[aria-label]').exists()).toBe(true)
    expect(hoisted.destroySession).not.toHaveBeenCalled()

    // 换成另一段：不推进防抖定时器，watch 也必须同步拆掉旧卡片、销毁旧引用。
    await wrapper.find('textarea').setValue(validSession(7200))
    await flushPromises()
    expect(wrapper.find('div[aria-label]').exists()).toBe(false)
    expect(hoisted.destroySession).toHaveBeenCalledWith('sess-1')
    // 防抖未到期：新探测还没发出，submitSession 仍只有第一次。
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('改文本后立刻点付款：旧 ref 被销毁，下单只用新一次探测返回的 ref', async () => {
    vi.useFakeTimers()
    hoisted.submitSession
      .mockResolvedValueOnce(sessionResponse(rechargeableAccount()))
      .mockResolvedValueOnce({ data: { data: { session_ref: 'sess-2', expires_at: '', account: rechargeableAccount({ email: 'second@example.com', name: 'Second' }) } } })
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026002' } } })
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession(3600))
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    // 文本换掉，不等防抖、不等新探测回来就点付款。
    await wrapper.find('textarea').setValue(validSession(7200))
    await flushPromises()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    // 旧引用已尽力销毁；下单请求携带的必须是新探测返回的 sess-2，绝不能是旧 sess-1。
    expect(hoisted.destroySession).toHaveBeenCalledWith('sess-1')
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.createOrder.mock.calls[0][0].session_ref).toBe('sess-2')
    for (const call of hoisted.createOrder.mock.calls) {
      expect(call[0].session_ref).not.toBe('sess-1')
    }
    expect(router.currentRoute.value.path).toBe('/recharge/orders/R2026002')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('手动清空：卡片消失、旧引用被销毁，在途请求与定时器作废', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('textarea').setValue(validSession())
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(wrapper.find('div[aria-label]').exists()).toBe(true)

    await wrapper.find('textarea').setValue('')
    await flushPromises()
    expect(wrapper.find('div[aria-label]').exists()).toBe(false)
    expect(hoisted.destroySession).toHaveBeenCalledWith('sess-1')
    // 清空后不再有新的探测请求。
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)
    expect(wrapper.find('textarea').element.value).toBe('')
    wrapper.unmount()
    vi.useRealTimers()
  })
})

describe('充值页：账号确认卡', () => {
  /** 填联系方式与会话；授权默认勾选。点付款时无会话引用，先探测一次再下单。 */
  const fillAndSubmit = async (wrapper: any, account: Record<string, unknown> | null) => {
    hoisted.submitSession.mockResolvedValue(sessionResponse(account))
    hoisted.createOrder.mockResolvedValue({ data: { data: {} } })
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
  }

  it('可充值（none）：首字母头像、姓名/邮箱、套餐胶囊、绿色状态点齐全，无到期日元信息', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, rechargeableAccount())
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Zhang San')
    expect(card.text()).toContain('zhang.san@example.com')
    expect(card.text()).toContain('Free')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.canRecharge)
    expect(statusDot(card).classes()).toContain('bg-success')
    // none 没有真实到期日：到期日元信息整段不渲染。
    expect(card.text()).not.toContain('到期')
    // 头像为墨色实心圆 + 反白首字母，不是灰块。
    const avatar = card.find('.h-10.w-10')
    expect(avatar.classes()).toContain('bg-foreground')
    expect(avatar.classes()).toContain('text-background')
    wrapper.unmount()
  })

  it('订阅未到期（active）：拦截文案在卡片内只出现一次，按钮置灰，不发下单请求', async () => {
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
    const blockedText = zhCN.gptRecharge.accountCard.activeBlocked.replace('{plan}', 'Plus')
    // 结论只在底部状态带出现一次：卡片内计数为 1，按钮下方不再重复一行。
    const occurrences = card.element.textContent!.split(blockedText).length - 1
    expect(occurrences).toBe(1)
    expect(card.find('[role="status"]').exists()).toBe(true)
    expect(card.text()).toContain('2026-01-26')
    expect(statusDot(card).classes()).toContain('bg-destructive')

    const buy = buyButton(wrapper)
    expect(buy?.attributes('disabled')).toBeDefined()
    // 快照已判定未到期：不再发注定被拒的下单请求，也不销毁刚提交的会话。
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.destroySession).not.toHaveBeenCalled()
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
    expect(statusDot(card).classes()).toContain('bg-success')
    wrapper.unmount()
  })

  it('核验不可用（unavailable）：卡片内灰点 + 提示语，页面顶部不再出警示条', async () => {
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
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.unavailableHint)
    expect(countInCard(card, zhCN.gptRecharge.accountCard.unavailableHint)).toBe(1)
    expect(card.find('[role="status"]').exists()).toBe(true)
    expect(statusDot(card).classes()).toContain('bg-muted')

    // 顶部不再有独立警示条；旧的结论键文案不再出现。
    expect(wrapper.findAll('[role="alert"]').filter((a: any) =>
      a.text().includes(zhCN.gptRecharge.accountCard.unavailableHint),
    )).toHaveLength(0)
    expect(wrapper.text()).not.toContain('暂时无法读取账号信息')
    expect(wrapper.text()).not.toContain('套餐状态无法确认')
    wrapper.unmount()
  })

  it('Free 账号读不到订阅但核验成功（none）：绿点「可以充值」，套餐胶囊为 Free', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'balian.wang1997@gmail.com',
      name: 'balian wang',
      plan_type: 'free',
      plan_label: 'Free',
      active_until: '',
      subscription_status: 'none',
      check_status: 'ok',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('balian wang')
    expect(card.text()).toContain('Free')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.canRecharge)
    expect(statusDot(card).classes()).toContain('bg-success')
    expect(card.text()).not.toContain(zhCN.gptRecharge.accountCard.unavailableHint)
    wrapper.unmount()
  })

  it('核验不可用且套餐未读到：不凭空显示 Free 胶囊', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'ghost@example.com',
      name: 'Ghost',
      plan_type: '',
      plan_label: '',
      active_until: '',
      subscription_status: 'unknown',
      check_status: 'unavailable',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    // "读不到"≠"免费账号"：胶囊整块不渲染，结论带仍是读不到
    expect(card.text()).not.toContain('Free')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.unavailableHint)
    expect(statusDot(card).classes()).toContain('bg-muted')
    wrapper.unmount()
  })

  it('核验不可用但已认出套餐：胶囊照实显示 Plus，不显示 Free', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'ghost@example.com',
      name: 'Ghost',
      plan_type: 'plus',
      plan_label: 'Plus',
      active_until: '',
      subscription_status: 'unknown',
      check_status: 'unavailable',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Plus')
    expect(card.text()).not.toContain('Free')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.unavailableHint)
    wrapper.unmount()
  })

  it('状态未知（check_status=ok + subscription_status=unknown）：与 unavailable 共用灰点同一句结论，卡片内只出现一次', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillAndSubmit(wrapper, {
      email: 'ghost@example.com',
      name: 'Ghost',
      plan_type: '',
      plan_label: '',
      active_until: '',
      subscription_status: 'unknown',
      check_status: 'ok',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.find('[role="status"]').exists()).toBe(true)
    expect(statusDot(card).classes()).toContain('bg-muted')
    const hint = zhCN.gptRecharge.accountCard.unavailableHint
    expect(card.text()).toContain(hint)
    // 合并结论：卡片内只出现一次，页面其它位置不再有第二句区分文案。
    expect(countInCard(card, hint)).toBe(1)
    expect(wrapper.text()).not.toContain('套餐状态无法确认')
    expect(wrapper.text()).not.toContain('暂时无法读取账号信息')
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
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.accountCard.unavailableHint)
    expect(errorSpy).not.toHaveBeenCalled()
    errorSpy.mockRestore()
    wrapper.unmount()
  })
})

/**
 * 支付宝标记守卫。
 *
 * 这条用例守的是两件已经踩过的坑：
 * 1) 按钮里的 svg 必须是官方 `alipay-dark.svg`（viewBox 0 0 24 24）——被换成自绘图形或别的
 *    渠道图标都会当场失败；
 * 2) svg 上不许出现 width/height 属性。上游 qq.svg 根节点带着 width="1200" height="800"，
 *    一旦有人「顺手把原始属性内联进来」，图标就会被按属性拉扁，而 class 尺寸救不回来。
 */
describe('充值页：付款按钮的支付宝标记', () => {
  it('按钮内存在官方 alipay svg，viewBox 正确且不自带宽高', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const buy = buyButton(wrapper)
    expect(buy, '必须找到付款按钮').toBeTruthy()

    const svg = buy!.find('svg')
    expect(svg.exists(), '付款按钮里必须有支付宝图标').toBe(true)
    expect(svg.attributes('viewBox')).toBe('0 0 24 24')
    // 白色图形（alipay-dark）与墨色胶囊：颜色在 svg 的 fill 上，胶囊在 svg 的父节点上
    expect(svg.attributes('fill')).toBe('#FFFFFF')
    expect(svg.attributes('width')).toBeUndefined()
    expect(svg.attributes('height')).toBeUndefined()

    // 图形是纯装饰，不能进无障碍树，也不许打断按钮文字
    expect(svg.attributes('aria-hidden')).toBe('true')
    const capsule = svg.element.parentElement as HTMLElement
    expect(capsule.getAttribute('aria-hidden')).toBe('true')
    expect(capsule.className).toContain('bg-[#111114]')
    expect(buy!.text()).toContain(zhCN.gptRecharge.buyButton)
    wrapper.unmount()
  })

  it('文案在「购买」与「提交中」之间切换时图标不消失、不变形', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    hoisted.submitSession.mockResolvedValue(
      sessionResponse(rechargeableAccount()),
    )
    // 下单永不返回：停在 loading 态，检查图标仍在原位
    hoisted.createOrder.mockReturnValue(new Promise(() => {}))
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()

    const before = buyButton(wrapper)!.find('svg')
    expect(before.attributes('viewBox')).toBe('0 0 24 24')

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    const submitting = wrapper
      .findAll('button')
      .find((b: any) => b.text().includes(zhCN.gptRecharge.buying))
    expect(submitting, '提交中必须换成 buying 文案').toBeTruthy()
    const after = submitting!.find('svg')
    expect(after.exists(), 'loading 态图标不能消失').toBe(true)
    expect(after.attributes('viewBox')).toBe('0 0 24 24')
    wrapper.unmount()
  })
})

describe('充值页：一条直线（库存闸 → 建单 → 直跳收银台）', () => {
  const fillContactAndSession = async (
    wrapper: any,
    account: Record<string, unknown> | null = rechargeableAccount(),
  ) => {
    hoisted.submitSession.mockResolvedValue(sessionResponse(account))
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    vi.advanceTimersByTime(400)
    await flushPromises()
  }

  it('目录售罄条目：可以选中、带「暂时无库存」徽标，选中后按钮换成不可点的「联系客服补货」', async () => {
    plansResponse = SOLD_OUT
    const { wrapper } = await mountPage('/recharge?plan=plus')
    // ?plan=plus 指向的档售罄：不预选（沿用「不猜别的档」的规则），但面板里的条目点得中
    await openPlanPanel(wrapper)
    const option = planOptions(wrapper)[0]
    expect(option.attributes('aria-disabled')).toBeUndefined()
    expect(option.attributes('aria-selected')).toBe('false')
    expect(option.text()).toContain(zhCN.gptRecharge.stockSoldOut)

    await option.trigger('click')
    await flushPromises()

    // 选中后不再给「支付宝付款」入口，改成与首页同一套三态里的第三态
    expect(buyButton(wrapper)).toBeUndefined()
    const restock = restockButton(wrapper)
    expect(restock).toBeTruthy()
    expect(restock!.text()).toContain(zhCN.common.planRestock)
    expect(restock!.attributes('disabled')).toBeDefined()
    expect(restock!.attributes('aria-disabled')).toBe('true')
    expect(restock!.attributes('aria-label')).toBe(zhCN.common.planRestockAria.replace('{name}', 'PLUS'))
    expect(restock!.classes()).toContain('cursor-not-allowed')
    wrapper.unmount()
  })

  it('售罄档选中后点「联系客服补货」：零请求、零跳转', async () => {
    plansResponse = SOLD_OUT
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await choosePlanByText(wrapper, 'PLUS')
    const before = { plans: hoisted.plans.mock.calls.length, path: router.currentRoute.value.fullPath }

    const restock = restockButton(wrapper)!
    await restock.trigger('click')
    restock.element.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await flushPromises()

    expect(hoisted.plans.mock.calls.length).toBe(before.plans)
    expect(hoisted.submitSession).not.toHaveBeenCalled()
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.pay).not.toHaveBeenCalled()
    expect(router.currentRoute.value.fullPath).toBe(before.path)
    wrapper.unmount()
  })

  it('库存未知（available 缺失）：按钮仍是可点的「支付宝付款」，由点击时的实时闸兜住', async () => {
    // 旧后端 / 目录未给 available：不许当成售罄去拦，退回"可点"，闸在看得到实时库存的那一侧
    plansResponse = {
      data: {
        data: {
          plans: [{ sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true }],
        },
      },
    }
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(triggerText(wrapper)).toContain('PLUS')
    expect(restockButton(wrapper)).toBeUndefined()
    const buy = buyButton(wrapper)!
    expect(buy.text()).toContain(zhCN.gptRecharge.buyButton)
    // 付款按钮本身没被"未知库存"冻住（其它必填项另算）
    expect(buy.text()).not.toContain(zhCN.common.planRestock)
    wrapper.unmount()
  })

  it('点击时实时库存为 0：不建单、不发支付，就地提示且按钮禁用', async () => {
    vi.useFakeTimers()
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillContactAndSession(wrapper)
    // 点击前实时再拉一次目录：套餐已售罄。
    plansResponse = SOLD_OUT

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(hoisted.plans).toHaveBeenCalledTimes(2)
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.pay).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain(zhCN.gptRecharge.stockUnavailable)
    // 选择器不再做成点不动的：售罄是可选中状态，闸只是把选择清掉、把付款挡住
    expect(planTrigger(wrapper).attributes('disabled')).toBeUndefined()
    expect(triggerText(wrapper)).toContain(zhCN.gptRecharge.selectPlan)
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('正路径：建单后同次点击发起支付，同标签页 assign 收银台，不开新标签', async () => {
    vi.useFakeTimers()
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: 'https://cashier.alipay.example/pay?order=R1' } } })
    const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null)
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => {})

    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillContactAndSession(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    expect(hoisted.pay.mock.calls[0][0]).toBe('R2026001')
    expect(assignSpy).toHaveBeenCalledTimes(1)
    expect(assignSpy).toHaveBeenCalledWith('https://cashier.alipay.example/pay?order=R1')
    expect(openSpy).not.toHaveBeenCalled()
    // 同标签直跳收银台：不经过订单页路由。
    expect(router.currentRoute.value.path).toBe('/recharge')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('支付发起失败：落订单页带 pay_failed=1，会话引用保留不销毁', async () => {
    vi.useFakeTimers()
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026002' } } })
    hoisted.pay.mockRejectedValue(Object.assign(new Error('upstream down'), { status: 502, statusCode: 502 }))
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillContactAndSession(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    expect(router.currentRoute.value.path).toBe('/recharge/orders/R2026002')
    expect(router.currentRoute.value.query.pay_failed).toBe('1')
    // 已绑单的会话引用不得销毁：不调 destroySession，会话文本与联系方式保留。
    expect(hoisted.destroySession).not.toHaveBeenCalled()
    expect(wrapper.find('textarea').element.value).not.toBe('')
    expect(wrapper.find('input[type="text"]').element.value).toBe('buyer@example.com')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('连点两次：submitting 锁保证只建一单、支付只发一次', async () => {
    vi.useFakeTimers()
    // 建单挂起：第一次点击在途期间 submitting=true，第二次点击必须被锁挡下。
    let resolveOrder: ((v: any) => void) | undefined
    hoisted.createOrder.mockImplementation(() => new Promise((res) => { resolveOrder = res }))
    hoisted.pay.mockResolvedValue({ data: { data: {} } })
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillContactAndSession(wrapper)

    const buy = buyButton(wrapper)
    await buy!.trigger('click')
    await flushPromises()
    // 第一次建单仍在途：第二次点击被 submitting 锁挡下，不重复建单。
    await buy!.trigger('click')
    await flushPromises()
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)

    resolveOrder!({ data: { data: { order_no: 'R2026003' } } })
    await flushPromises()
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('库存闸在途时连点：入口重入锁挡下第二次点击，第二次连闸请求都不发', async () => {
    vi.useFakeTimers()
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillContactAndSession(wrapper)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026004' } } })
    // 首次加载已经拉过一次目录；之后把点击闸的响应挂起，模拟"实时库存还在路上"。
    const gateCallsBefore = hoisted.plans.mock.calls.length
    let resolveGate: ((v: any) => void) | undefined
    hoisted.plans.mockImplementation(() => new Promise((res) => { resolveGate = res }))

    const buy = buyButton(wrapper)
    await buy!.trigger('click')
    await flushPromises()
    // 闸在途、submitting 尚未置位（探测段不冻结）：第二次点击必须被入口锁直接挡回。
    await buy!.trigger('click')
    await flushPromises()
    expect(hoisted.plans.mock.calls.length).toBe(gateCallsBefore + 1)
    expect(hoisted.createOrder).not.toHaveBeenCalled()

    resolveGate!(structuredClone(PLUS_ONLY))
    await flushPromises()
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })
})
