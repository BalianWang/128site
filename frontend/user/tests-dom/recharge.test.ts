import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import zhCN from '../src/i18n/locales/zh-CN.json'
import zhTW from '../src/i18n/locales/zh-TW.json'
import enUS from '../src/i18n/locales/en-US.json'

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
  getOrder: vi.fn(),
  destroySession: vi.fn(),
}))

vi.mock('../src/api', () => ({
  gptRechargeAPI: {
    establishBrowser: hoisted.establishBrowser,
    plans: hoisted.plans,
    submitSession: hoisted.submitSession,
    createOrder: hoisted.createOrder,
    pay: hoisted.pay,
    getOrder: hoisted.getOrder,
    destroySession: hoisted.destroySession,
  },
  parsePlanCatalog: (raw: unknown) => ((raw as { plans?: unknown })?.plans ?? []) as unknown[],
}))

// SEO 头与本次行为无关，避免把 unhead 拖进 DOM 用例。
vi.mock('../src/composables/usePageSeo', () => ({ usePageSeo: () => {} }))

import Recharge from '../src/views/Recharge.vue'
import { SESSION_SAMPLE_JSON, SESSION_SAMPLE_PREVIEW } from '../src/constants/sessionSample'
import { TEST_PLAN_KEY, TEST_SKU_CODE } from '../src/constants/plans'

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

const MOCK_PLAN = {
  sku_id: 'mock-sku-1',
  sku_code: TEST_SKU_CODE,
  // 与真实四档夹具一致：目录名即 SKU 编码（后端后台配置的套餐名）。
  name: TEST_SKU_CODE,
  price: '0.01',
  currency: 'CNY',
  saleable: true,
  available: 99,
}

/** 测试模式就绪时后端只回 MOCK001 一条（Task 8 契约）。 */
const MOCK_ONLY = {
  data: { data: { plans: [MOCK_PLAN] } },
}

/** MOCK001 停售/无库存：条目仍在，但不可选成可购买状态。 */
const MOCK_UNSALEABLE = {
  data: {
    data: {
      plans: [{ ...MOCK_PLAN, saleable: false, available: 0 }],
    },
  },
}

const EMPTY_CATALOG = { data: { data: { plans: [] } } }

// 目录响应按用例切换：首次加载与点击时的实时库存闸可分别返回不同结果。
let plansResponse: any = PLUS_ONLY

/**
 * 造一段本地预校验能通过的会话：形状对齐后端 `credential.ParseSessionJSON` 的必填口径
 * （user.email / account.id / accessToken / sessionToken），token 是带 exp 的三段式。
 * 少了任何一项都会被判 `incomplete`，付款按钮不会放行。
 */
const validSession = (expSecondsFromNow = 3600) => {
  const encode = (obj: unknown) =>
    Buffer.from(JSON.stringify(obj)).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
  const payload = encode({ exp: Math.floor(Date.now() / 1000) + expSecondsFromNow })
  return JSON.stringify({
    accessToken: `h.${payload}.s`,
    sessionToken: 'fake-session-token',
    user: { email: 'buyer@example.com' },
    account: { id: 'acct-fake' },
  })
}

/** 只造 accessToken（内部复用），给「缺字段」用例拼不完整 JSON 用。 */
const validSessionPayload = () => {
  const encode = (obj: unknown) =>
    Buffer.from(JSON.stringify(obj)).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
  return `h.${encode({ exp: Math.floor(Date.now() / 1000) + 3600 })}.s`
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

const sessionField = (wrapper: any) => wrapper.find('textarea#recharge-session')

/** 会话框正下方那条错误（不存在时返回空 wrapper）。 */
const sessionErrorText = (wrapper: any) => {
  const el = wrapper.find('#recharge-session-error')
  return el.exists() ? el.text() : ''
}

/** 付款按钮右侧那行禁用原因（没有则空串）。 */
const actionHint = (wrapper: any) => {
  const known = [
    zhCN.gptRecharge.payHints.probing,
    zhCN.gptRecharge.payHints.notVerified,
  ]
  const found = wrapper.findAll('span').find((s: any) => known.includes(s.text()))
  return found ? found.text() : ''
}

/** 页面顶部那条红色全局报错（会话类错误不允许再出现在这里）。 */
const topAlerts = (wrapper: any) =>
  wrapper.findAll('[role="alert"]').filter((a: any) => a.attributes('id') !== 'recharge-session-error')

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

/** 填联系方式 + 一段能通过本地校验、并让探测返回 free 账号的会话。 */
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

let storageSpy: ReturnType<typeof vi.spyOn>
let openSpy: ReturnType<typeof vi.spyOn>

/**
 * 模拟视口 / 指针环境。组件在 setup 时读一次，之后靠 resize 事件同步，
 * 所以必须在 mountPage 之前调用。
 */
const setPointerEnv = (width: number, coarse = false) => {
  Object.defineProperty(window, 'innerWidth', { value: width, configurable: true, writable: true })
  vi.spyOn(window, 'matchMedia').mockImplementation(
    (query: string) =>
      ({
        matches: coarse && query.includes('coarse'),
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
      }) as any,
  )
}

/** 假的 about:blank 句柄：只记录 replace / close 调用，不真的导航。 */
const fakeBlankWindow = () => {
  const replace = vi.fn()
  const close = vi.fn()
  const handle = { location: { replace }, close, opener: {} as unknown } as unknown as Window
  return { replace, close, handle }
}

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
  // window.open 默认返回 null（等价于「新窗口被拦截」）；要真句柄的用例自己覆盖。
  openSpy = vi.spyOn(window, 'open').mockImplementation(() => null)
})

afterEach(() => {
  storageSpy.mockRestore()
  openSpy.mockRestore()
  // 视口与指针是全局状态：每个用例后回到 happy-dom 默认（桌面、1024 宽），别串到下一个用例。
  Object.defineProperty(window, 'innerWidth', { value: 1024, configurable: true, writable: true })
  vi.restoreAllMocks()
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
    // 第 3、4 步逐字（快捷键写法不许被「统一」成 Cmd，也不许合写成 ⌘/Ctrl）
    expect(zhCN.gptRecharge.sessionStep3).toBe(
      '全选会话页整页内容并复制（Windows快捷键：Ctrl+A、Ctrl+C；Mac快捷键：⌘+A、⌘+C）',
    )
    expect(zhCN.gptRecharge.sessionStep4).toBe('粘贴至下方输入框（Windows快捷键：Ctrl+V；Mac快捷键：⌘+V）')
    // 快捷键串必须真的出现在页面上（不是只躺在语言包里）
    for (const text of ['Ctrl+A', 'Ctrl+C', '⌘+A', '⌘+C', 'Windows快捷键', 'Mac快捷键']) {
      expect(steps[2].text()).toContain(text)
    }
    for (const text of ['Ctrl+V', '⌘+V', 'Windows快捷键', 'Mac快捷键']) {
      expect(steps[3].text()).toContain(text)
    }
    expect(steps[2].text()).not.toContain('Cmd')
    expect(steps[3].text()).not.toContain('Cmd')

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

  it('输入框 placeholder 带完整形态的示例，且示例里只有假 token、绝不预填', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const textarea = sessionField(wrapper)
    const placeholder = textarea.attributes('placeholder') ?? ''

    // 一句引导 + 示例开头默认就能看见；整段 JSON 太长会被裁成半截 token，所以这里只放开头
    expect(placeholder.startsWith('粘贴会话页全部内容，务必完整。示例：')).toBe(true)
    expect(zhCN.gptRecharge.sessionPlaceholder).toBe('粘贴会话页全部内容，务必完整。示例：')
    expect(placeholder).toBe(zhCN.gptRecharge.sessionPlaceholder + SESSION_SAMPLE_PREVIEW)
    expect(SESSION_SAMPLE_PREVIEW.endsWith('…')).toBe(true)
    // 开头必须是完整示例的前缀（同一份常量切出来的，不会各写一份漂移）
    expect(SESSION_SAMPLE_JSON.startsWith(SESSION_SAMPLE_PREVIEW.slice(0, -1))).toBe(true)

    // 输入框下方不再提供「查看示例」展开区
    expect(wrapper.find('#recharge-session-sample').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('查看示例')
    expect((textarea.element as HTMLTextAreaElement).value).toBe('')

    // 示例是完整形态的会话 JSON：字段结构与真实会话页一致，但每一个值都是假化过的
    const sample = JSON.parse(SESSION_SAMPLE_JSON) as Record<string, any>
    expect(Object.keys(sample)).toEqual(
      expect.arrayContaining([
        'WARNING_BANNER',
        'accessToken',
        'account',
        'user',
        'authProvider',
        'expires',
        'sessionToken',
      ]),
    )
    expect(sample.account).toEqual({
      id: expect.stringMatching(/^0{8}-0{4}-4000-8000-0{12}$/),
      planType: expect.any(String),
      structure: expect.any(String),
    })
    expect(sample.user.email).toMatch(/@example\.com$/)
    expect(sample.user.id).toMatch(/^user-/)
    expect(sample.authProvider).toBe('openai')

    // token 只留 header 开头 + 省略号：绝不是可用凭据，也不可能解码出真实账号
    const [alg, payload] = sample.accessToken.split('.')
    expect(JSON.parse(Buffer.from(alg, 'base64url').toString('utf8'))).toMatchObject({
      alg: 'RS256',
      kid: 'EXAMPLE',
    })
    expect(JSON.parse(Buffer.from(payload, 'base64url').toString('utf8'))).toEqual({ sub: 'example' })
    expect(sample.accessToken).toContain('fake-signature')
    // sessionToken 只留 JWE header 开头 + 省略号：后面没有可用的密文
    expect(sample.sessionToken).toBe('eyJhbGciOiJkaXIi…')

    // 三语共用同一串示例，只换前面的引导语（示例本身只有一份常量，不会各自漂移）
    // 示例串只有一份常量，三语只各自提供引导语（拼在示例前面）
    expect(zhTW.gptRecharge.sessionPlaceholder).toBe('貼上會話頁全部內容，務必完整。範例：')
    expect(enUS.gptRecharge.sessionPlaceholder).toBe(
      'Paste the entire session page content — it must be complete. Example: ',
    )
    // 结构性守卫（不写任何真实值，免得守卫生效的同时又把真实凭据写进仓库）：
    // 全串只允许出现 example.com 系邮箱、user-example 这类明显假 id、全零 UUID、fake-* 与 `…` 截断。
    expect(placeholder).not.toMatch(/@gmail\.com/)
    expect(placeholder).not.toMatch(/\b\d{1,3}(\.\d{1,3}){3}\b/) // 不许出现任何 IP
    expect(placeholder).not.toMatch(/https?:\/\//) // 不许出现任何头像 / 外链
    expect(sample.sessionToken).not.toMatch(/[A-Za-z0-9_-]{40,}/) // 没有可用的长密文
    expect(JSON.stringify(sample)).not.toMatch(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(?<!0{12})/)

    // 只是占位：输入框本身是空的，聚焦/输入都不会被预填
    expect((textarea.element as HTMLTextAreaElement).value).toBe('')
    await textarea.trigger('focus')
    expect((textarea.element as HTMLTextAreaElement).value).toBe('')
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

  it('探测进行中：按钮禁用且写明「正在核验账号…」，输入框与勾选框仍可用', async () => {
    // 让探测停在 pending：submitSession 永不返回。
    vi.useFakeTimers()
    hoisted.submitSession.mockReturnValue(new Promise(() => {}))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()

    // 核验没回来之前一律不放行，但（与旧版不同）按钮上要写清"在核验"，不是默默点不动。
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    expect(actionHint(wrapper)).toBe(zhCN.gptRecharge.payHints.probing)
    // 检测本身不冻结输入：用户可以继续改粘贴内容 / 取消勾选。
    expect(wrapper.find('textarea').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('input[type="text"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[role="checkbox"]').attributes('disabled')).toBeUndefined()
    // 边框也不是红色：核验中不是失败。
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('neutral')
    wrapper.unmount()
    vi.useRealTimers()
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
    // 先让核验通过：此时按钮本来是可点的（否则下面"取消勾选才禁用"就没有因果）。
    vi.advanceTimersByTime(400)
    await flushPromises()
    expect(buyButton(wrapper)?.attributes('disabled')).toBeUndefined()

    await checkbox.trigger('click')
    await flushPromises()
    expect(checkbox.attributes('data-state')).toBe('unchecked')

    // 授权未勾选：付款按钮直接置灰，点不到，也不发下单与支付请求。
    const buy = buyButton(wrapper)
    expect(buy?.attributes('disabled')).toBeDefined()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.pay).not.toHaveBeenCalled()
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

  it('服务端拒掉这段会话（4xx）：输入原样保留、红框 + 框下文案，顶部不出红条', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockRejectedValue(Object.assign(new Error('bad session'), { status: 400, statusCode: 400 }))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const session = validSession()
    await wrapper.find('textarea').setValue(session)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()

    expect(wrapper.find('textarea').element.value).toBe(session)
    // 错误落在会话框正下方，用买家能看懂的话，不露服务端原文、也不露内部状态词。
    expect(sessionErrorText(wrapper)).toBe(zhCN.gptRecharge.sessionErrors.rejected)
    expect(sessionErrorText(wrapper)).not.toContain('bad session')
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('invalid')
    expect(sessionField(wrapper).attributes('aria-invalid')).toBe('true')
    expect(sessionField(wrapper).attributes('aria-describedby')).toBe('recharge-session-error')
    // 顶部不再出现任何会话类红条
    expect(topAlerts(wrapper)).toHaveLength(0)
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    expect(actionHint(wrapper)).toBe(zhCN.gptRecharge.payHints.notVerified)
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('核验服务 5xx / 网络失败：框下换成"稍后重试"口径，不误导买家重贴会话', async () => {
    vi.useFakeTimers()
    hoisted.submitSession.mockRejectedValue(Object.assign(new Error('upstream down'), { status: 502, statusCode: 502 }))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()

    expect(sessionErrorText(wrapper)).toBe(zhCN.gptRecharge.sessionErrors.failed)
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('invalid')
    expect(topAlerts(wrapper)).toHaveLength(0)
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

  it('探测在途时点付款：按钮禁用点不动；核验回来后复用同一次请求，不重复提交会话', async () => {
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

    // 此时按钮必须点不动：核验没回来就不许下单（旧版这里会复用请求直接放行）。
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(hoisted.submitSession).toHaveBeenCalledTimes(1)

    // 核验通过 → 按钮自动放行，点一次只用这一个 ref 下单。
    release(sessionResponse(rechargeableAccount()))
    await flushPromises()
    expect(buyButton(wrapper)?.attributes('disabled')).toBeUndefined()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.createOrder.mock.calls[0][0].session_ref).toBe('sess-1')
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

    // 文本换掉，不等防抖、不等新探测回来就点付款：这一下必须点不动（旧结论已随文本作废）。
    await wrapper.find('textarea').setValue(validSession(7200))
    await flushPromises()
    expect(hoisted.destroySession).toHaveBeenCalledWith('sess-1')
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    expect(hoisted.createOrder).not.toHaveBeenCalled()

    // 新一段核验回来（sess-2）后才放行：下单携带的必须是 sess-2，绝不能是旧 sess-1。
    vi.advanceTimersByTime(400)
    await flushPromises()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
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
  /**
   * 填联系方式与会话 → 推进 400ms 让防抖自动探测跑完 → 再点付款。
   * 新版按钮只认「核验通过 + Free」，所以顺序不能反：粘贴后立刻点是点不动的。
   */
  const fillAndSubmit = async (wrapper: any, account: Record<string, unknown> | null) => {
    hoisted.submitSession.mockResolvedValue(sessionResponse(account))
    hoisted.createOrder.mockResolvedValue({ data: { data: {} } })
    vi.useFakeTimers()
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    vi.useRealTimers()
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
      email: 'free.owner@example.com',
      name: 'Free Owner',
      plan_type: 'free',
      plan_label: 'Free',
      active_until: '',
      subscription_status: 'none',
      check_status: 'ok',
    })
    const card = wrapper.find('div[aria-label]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Free Owner')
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

  it('下单时后端回 503（核验不可用）：顶部照原样显示后端本地化文案，不是"网络错误"或通用兜底', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    const backendMsg = '暂时无法核验账号订阅状态，请稍后重试。'
    // 页面侧核验已通过（Free），到下单那一步后端才拒：这类全局失败仍走顶部红条。
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    // 真实传输层（src/api/client.ts）对非 2xx + JSON body 的产出：Error 带 status/statusCode 与后端 msg。
    hoisted.createOrder.mockRejectedValue(Object.assign(new Error(backendMsg), { status: 503, statusCode: 503 }))

    vi.useFakeTimers()
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    vi.useRealTimers()
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    const alerts = wrapper.findAll('[role="alert"]')
    const shown = alerts.find((a: any) => a.text().includes(backendMsg))
    expect(shown, '必须原样展示后端文案').toBeTruthy()
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.errors.network)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.errors.generic)
    // 不跳走、不清空联系方式；会话按新口径重新排队核验（按钮此时禁用，核验回来才再次放行）。
    expect(wrapper.find('input[type="text"]').element.value).toBe('buyer@example.com')
    expect(wrapper.find('textarea').element.value).not.toBe('')
    wrapper.unmount()
  })

  it('响应没有 account 对象（旧后端）：不渲染卡片、不抛异常，且不放行付款', async () => {
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const { wrapper } = await mountPage('/recharge?plan=plus')
    vi.useFakeTimers()
    hoisted.submitSession.mockResolvedValue(sessionResponse(null))
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    vi.useRealTimers()

    expect(wrapper.find('div[aria-label]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.accountCard.canRecharge)
    expect(wrapper.text()).not.toContain(zhCN.gptRecharge.accountCard.unavailableHint)
    expect(errorSpy).not.toHaveBeenCalled()
    // 读不到账号就等于不知道是不是 Free：按钮禁用于是不卖（不是"读不到就默认能卖"）。
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    // 读不到账号快照 = 没有结论：边框保持中性，也不写红字（禁止付款 ≠ session 无效）。
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('neutral')
    expect(sessionErrorText(wrapper)).toBe('')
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
    vi.useFakeTimers()
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    vi.useRealTimers()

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

    // 选中后不再给「付款」入口，改成与首页同一套三态里的第三态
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

  it('库存未知（available 缺失）：按钮仍是可点的「付款」，由点击时的实时闸兜住', async () => {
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

  it('正路径（手机端）：建单后同次点击发起支付，当前标签页 assign 收银台，不开新标签', async () => {
    vi.useFakeTimers()
    // 375 宽 → 走「当前标签页跳转」旧行为（手机收银台靠 App 深链 / 页内渲染）。
    setPointerEnv(375)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: 'https://cashier.alipay.example/pay?order=R1' } } })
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
    // 手机端不出现原地回执面板（页面已经被收银台接走）。
    expect(wrapper.find('#recharge-checkout-title').exists()).toBe(false)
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

/**
 * 付款闸的六条验收。
 *
 * 守的是「核验失败=不卖」这条资金安全口径：按钮只在「这段 session 有效 + check_status=ok +
 * 账号确为 Free」时可用，其它一切状态都禁用，并且禁用原因要写在站点既有的 notice 位（按钮右侧那行），
 * 不是新造浮层。另外守 session 框的边框语义（只表达有效性，不表达能否付款）、必填星号、
 * 具体化的错误文案，以及 placeholder 里的假示例。
 */
describe('充值页：付款闸与 session 状态', () => {
  /** 贴一段会话并推进防抖，让自动探测跑完。 */
  const paste = async (wrapper: any, session: string) => {
    vi.useFakeTimers()
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(session)
    await flushPromises()
    vi.advanceTimersByTime(400)
    await flushPromises()
    vi.useRealTimers()
  }

  const isDisabled = (wrapper: any) => buyButton(wrapper)?.attributes('disabled') !== undefined

  it('空会话：按钮禁用，右侧不再提示文案，一个请求都不发', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(isDisabled(wrapper)).toBe(true)
    expect(actionHint(wrapper)).toBe('')
    expect(wrapper.text()).not.toContain('粘贴会话后自动核验')
    expect(sessionErrorText(wrapper)).toBe('')
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('neutral')
    expect(hoisted.submitSession).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('核验通过且账号 Free：唯一放行的组合——按钮可点，框是绿的，无红字', async () => {
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await paste(wrapper, validSession())

    expect(isDisabled(wrapper)).toBe(false)
    expect(actionHint(wrapper)).toBe('')
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('valid')
    expect(sessionErrorText(wrapper)).toBe('')
    expect(sessionField(wrapper).attributes('aria-invalid')).toBeUndefined()
    expect(sessionField(wrapper).attributes('aria-describedby')).toBeUndefined()
    wrapper.unmount()
  })

  it('本地就能判死的三种：各给一条具体文案、红框、禁用，且不去打接口', async () => {
    const cases: Array<[string, string, string]> = [
      ['不是 JSON', '这不是 JSON，只是一段话：', zhCN.gptRecharge.sessionErrors.malformed],
      ['缺必填字段', JSON.stringify({ accessToken: validSessionPayload(), user: { email: 'a@b.com' } }), zhCN.gptRecharge.sessionErrors.incomplete],
      ['令牌已过期', validSession(-60), zhCN.gptRecharge.sessionErrors.expired],
    ]
    for (const [label, session, expected] of cases) {
      const { wrapper } = await mountPage('/recharge?plan=plus')
      await paste(wrapper, session)
      expect(sessionErrorText(wrapper), label).toBe(expected)
      expect(sessionField(wrapper).attributes('data-session-state'), label).toBe('invalid')
      expect(isDisabled(wrapper), label).toBe(true)
      expect(actionHint(wrapper), label).toBe(zhCN.gptRecharge.payHints.notVerified)
      // 本地判死的文本不值得再打一次接口
      expect(hoisted.submitSession, label).not.toHaveBeenCalled()
      // 三种文案必须彼此不同（不许一律「会话信息无效」）
      expect(sessionErrorText(wrapper), label).not.toBe(zhCN.gptRecharge.sessionErrors.rejected)
      wrapper.unmount()
    }
    // 三条文案确实互不相同
    const texts = [
      zhCN.gptRecharge.sessionErrors.malformed,
      zhCN.gptRecharge.sessionErrors.incomplete,
      zhCN.gptRecharge.sessionErrors.expired,
      zhCN.gptRecharge.sessionErrors.rejected,
      zhCN.gptRecharge.sessionErrors.failed,
      zhCN.gptRecharge.sessionErrors.unreadable,
    ]
    expect(new Set(texts).size).toBe(texts.length)
  })

  it('核验不可用（check_status≠ok）：框下说"读不到"，按钮禁用，但框不是红的', async () => {
    hoisted.submitSession.mockResolvedValue(
      sessionResponse(rechargeableAccount({ check_status: 'unavailable', subscription_status: 'unknown' })),
    )
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await paste(wrapper, validSession())

    expect(sessionErrorText(wrapper)).toBe(zhCN.gptRecharge.sessionErrors.unreadable)
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('invalid')
    expect(isDisabled(wrapper)).toBe(true)
    // 内部词一个都不许露给买家
    expect(wrapper.text()).not.toContain('check_status')
    expect(wrapper.text()).not.toContain('unavailable')
    expect(wrapper.text()).not.toContain('subscription_status')
    wrapper.unmount()
  })

  it('交叉用例：非 Free（已订阅）→ session 有效所以绿框，但按钮必须禁用、原因在卡片里', async () => {
    hoisted.submitSession.mockResolvedValue(
      sessionResponse({
        email: 'active@example.com',
        name: 'Li Si',
        plan_type: 'plus',
        plan_label: 'Plus',
        active_until: '2026-01-26T00:00:00Z',
        subscription_status: 'active',
        check_status: 'ok',
      }),
    )
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await paste(wrapper, validSession())

    // 颜色只表达 session 有效性：有效 → 绿框，且没有红色错误文案
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('valid')
    expect(sessionErrorText(wrapper)).toBe('')
    // 但能不能充值由订阅状态决定：按钮禁用，原因由账号卡的状态带给出
    expect(isDisabled(wrapper)).toBe(true)
    expect(actionHint(wrapper)).toBe('')
    const card = wrapper.find('div[aria-label]')
    expect(card.text()).toContain(zhCN.gptRecharge.accountCard.activeBlocked.replace('{plan}', 'Plus'))
    wrapper.unmount()
  })

  it('未知（后端没给 account 快照）：禁用，且不报"会话无效"', async () => {
    hoisted.submitSession.mockResolvedValue(sessionResponse(null))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await paste(wrapper, validSession())
    expect(isDisabled(wrapper)).toBe(true)
    expect(sessionErrorText(wrapper)).toBe('')
    expect(wrapper.find('div[aria-label]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('改回空文本：旧结论与红字一起清掉，重新回到"请粘贴会话"', async () => {
    hoisted.submitSession.mockRejectedValue(Object.assign(new Error('bad'), { status: 400 }))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await paste(wrapper, validSession())
    expect(sessionErrorText(wrapper)).toBe(zhCN.gptRecharge.sessionErrors.rejected)

    await wrapper.find('textarea').setValue('')
    await flushPromises()
    expect(sessionErrorText(wrapper)).toBe('')
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('neutral')
    expect(actionHint(wrapper)).toBe('')
    wrapper.unmount()
  })

  it('两个必填标签前有装饰性小星号：aria-hidden、站点红系 token，语义侧 required + aria-required', async () => {
    const { wrapper } = await mountPage('/recharge?plan=plus')
    for (const id of ['recharge-contact', 'recharge-session']) {
      const label = wrapper.get(`label[for="${id}"]`)
      const star = label.find('span')
      expect(star.exists(), `${id} 缺少星号`).toBe(true)
      expect(star.text()).toBe('*')
      // 纯装饰：不念给读屏，也不进无障碍名
      expect(star.attributes('aria-hidden')).toBe('true')
      // 不许刺眼纯红：走站点 destructive token，字号 13px、常规字重
      const classes = star.classes()
      expect(classes).toContain('text-destructive')
      expect(classes).toContain('text-[13px]')
      expect(classes).toContain('font-normal')
      expect(classes.join(' ')).not.toMatch(/#(f00|ff0000|e00|d00)\b/i)
      expect(label.attributes('style')).toBeUndefined()
    }
    // 语义同步：两个控件都是原生 required + aria-required
    const contact = wrapper.get('#recharge-contact')
    const session = sessionField(wrapper)
    for (const field of [contact, session]) {
      expect(field.attributes('required')).toBeDefined()
      expect(field.attributes('aria-required')).toBe('true')
    }
    wrapper.unmount()
  })

  it('边框三态：默认发丝线 / 聚焦蓝 / 失败红 / 成功绿，全部走站点 token，150ms 过渡 + reduced-motion 关闭', async () => {
    const source = readFileSync(join(process.cwd(), 'src/views/Recharge.vue'), 'utf8')

    // 三条状态规则都在，且用的是 token 而不是浏览器默认色
    expect(source).toMatch(/\.session-credential\s*\{[^}]*border-color:\s*var\(--ui-border\)/)
    expect(source).toMatch(/\.session-credential:hover:not\(:disabled\)\s*\{[^}]*--ui-border-strong/)
    expect(source).toMatch(/\.session-credential:focus-visible\s*\{[^}]*border-color:\s*var\(--ui-info\)/)
    expect(source).toMatch(/\[data-session-state='invalid'\][\s\S]{0,80}border-color:\s*var\(--ui-danger\)/)
    expect(source).toMatch(/\[data-session-state='valid'\][\s\S]{0,80}border-color:\s*var\(--ui-success\)/)
    // 状态色写在聚焦规则之后：有效/无效比"正在输入"更该被看见
    expect(source.indexOf("[data-session-state='invalid']")).toBeGreaterThan(
      source.indexOf('.session-credential:focus-visible'),
    )
    // 不发光：只有 3px 的 ring，且没有 transition 之外的花哨效果
    expect(source).toMatch(/box-shadow:\s*0 0 0 3px var\(--ui-info-soft\)/)
    expect(source).not.toMatch(/box-shadow:[^;]*blur/)
    // 过渡 150ms，并在 reduced-motion 下取消
    expect(source).toMatch(/transition:\s*\n?\s*border-color 150ms ease/)
    expect(source).toMatch(/@media \(prefers-reduced-motion: reduce\)\s*\{[^}]*transition:\s*none/)

    // 运行态：同一段文本在三种结论下切 data-session-state，CSS 按它换色
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('neutral')
    await paste(wrapper, validSession())
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('valid')
    // 聚焦不会把绿框顶掉（CSS 里 valid 的规则也覆盖 :focus-visible）
    ;(sessionField(wrapper).element as HTMLTextAreaElement).focus()
    await flushPromises()
    expect(sessionField(wrapper).attributes('data-session-state')).toBe('valid')
    expect(source).toMatch(/\[data-session-state='valid'\],\s*\n?\s*\.session-credential\[data-session-state='valid'\]:focus-visible/)
    wrapper.unmount()
  })
})

/**
 * 收银台开在哪个标签页。
 *
 * 守几件事：
 * 1) 桌面默认留在本页展示扫码，不在下单前预开 about:blank（避免失败时新标签闪一下又关闭）；
 * 2) 仅 redirect 回退时开新标签；新窗口被拦截不静默失败：面板切「继续付款」形态，
 *    订单已落地、绝不重复建单；
 * 3) 「重新打开收银台」只复用同一张单的 pay_url；
 * 4) 手机（粗指针或 < 768）维持旧行为：当前标签页跳转，不开新标签、不出面板。
 */
describe('充值页：收银台新标签页与原地面板', () => {
  const PAY_URL = 'https://cashier.alipay.example/pay?order=R2026001'

  /** 贴会话 + 填联系方式，把按钮推到可用。 */
  const fillReady = async (wrapper: any) => {
    hoisted.submitSession.mockResolvedValue(sessionResponse(rechargeableAccount()))
    await wrapper.find('input[type="text"]').setValue('buyer@example.com')
    await wrapper.find('textarea').setValue(validSession())
    vi.advanceTimersByTime(400)
    await flushPromises()
  }

  const checkoutPanel = (wrapper: any) => wrapper.find('[aria-labelledby="recharge-checkout-title"]')

  const waitForQrImage = async (panel: any) => {
    await vi.waitFor(() => {
      expect(panel.find('img[src]').exists()).toBe(true)
    }, {
      timeout: 5_000,
      interval: 10,
    })
  }

  it('桌面：不预开空白页；redirect 回退在拿到 pay_url 后直接开新标签并断开 opener', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    const sequence: string[] = []
    const blank = fakeBlankWindow()
    const open = vi.spyOn(window, 'open').mockImplementation((url?: string, target?: string) => {
      sequence.push(`open:${url}:${target}`)
      return blank.handle
    })
    hoisted.createOrder.mockImplementation(async () => {
      sequence.push('createOrder')
      return { data: { data: { order_no: 'R2026001' } } }
    })
    hoisted.pay.mockImplementation(async () => {
      sequence.push('pay')
      return { data: { data: { pay_url: PAY_URL } } }
    })
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => {})

    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    // 不预开 about:blank：只有当服务端明确返回 redirect 收银台时才开窗。
    expect(sequence).toEqual(['createOrder', 'pay', `open:${PAY_URL}:_blank`])
    expect(open).toHaveBeenCalledWith(PAY_URL, '_blank')
    expect(assignSpy).not.toHaveBeenCalled()
    // 不给外部收银台反向控制原页面的能力
    expect((blank.handle as any).opener).toBeNull()
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('桌面成功开新标签后：原页换成「本单已创建」面板（订单号 + 两个操作），主付款按钮消失，表单保留', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    const blank = fakeBlankWindow()
    vi.spyOn(window, 'open').mockImplementation(() => blank.handle)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: PAY_URL } } })

    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    const panel = checkoutPanel(wrapper)
    expect(panel.exists()).toBe(true)
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.openedTitle)
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.orderNoLabel)
    expect(panel.text()).toContain('R2026001')
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.openedHint)
    // 两个操作：查看订单进度（主）+ 重新打开收银台（次）
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.viewProgress)
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.reopen)
    // 面板出现后主付款按钮不再可点（整段被替掉，连点造不出第二张单）
    expect(buyButton(wrapper)).toBeUndefined()
    // 原页留在 /recharge（没被收银台顶掉），表单三项一律保留
    expect(router.currentRoute.value.path).toBe('/recharge')
    expect((wrapper.find('textarea').element as HTMLTextAreaElement).value).not.toBe('')
    expect((wrapper.find('input[type="text"]').element as HTMLInputElement).value).toBe('buyer@example.com')
    // 面板出现后冻结表单：档位 / 联系方式 / 勾选 disabled，会话框只读（仍可选中复制自己贴的凭据）
    expect(planTrigger(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.find('input[type="text"]').attributes('disabled')).toBeDefined()
    expect(sessionField(wrapper).attributes('readonly')).toBeDefined()
    expect(wrapper.find('input[type="text"]').element.value).toBe('buyer@example.com')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('桌面但新窗口被拦截：不顶掉当前页，面板切「继续付款」，只建一单；点它只 assign 同一地址', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    vi.spyOn(window, 'open').mockImplementation(() => null)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: PAY_URL } } })
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => {})
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    // 兜底不是"静默失败"：不自动跳走，页面留着，明确告知被拦截
    expect(assignSpy).not.toHaveBeenCalled()
    expect(router.currentRoute.value.path).toBe('/recharge')
    const panel = checkoutPanel(wrapper)
    expect(panel.exists()).toBe(true)
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.blockedTitle)
    expect(panel.text()).toContain(zhCN.gptRecharge.checkoutPanel.blockedHint)
    expect(panel.text()).toContain('R2026001')
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)

    // 点「继续付款」：同一张单的收银台地址，在当前标签页打开，不新建订单
    const cont = panel.findAll('button').find((b: any) => b.text().includes(zhCN.gptRecharge.checkoutPanel.continuePay))
    expect(cont).toBeTruthy()
    await cont!.trigger('click')
    await flushPromises()
    expect(assignSpy).toHaveBeenCalledWith(PAY_URL)
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('「重新打开收银台」只复用同一张单的 pay_url：不产生第二张单；再被拦截就切回「继续付款」', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    const blank = fakeBlankWindow()
    const open = vi.spyOn(window, 'open').mockImplementation(() => blank.handle)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: PAY_URL } } })
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    const reopen = checkoutPanel(wrapper)
      .findAll('button')
      .find((b: any) => b.text().includes(zhCN.gptRecharge.checkoutPanel.reopen))
    expect(reopen).toBeTruthy()
    await reopen!.trigger('click')
    await flushPromises()

    // 第二次开窗用的是同一张单的 pay_url，不再走建单 / 支付接口
    expect(open).toHaveBeenCalledTimes(2)
    // 重新打开的窗口同样要断 opener（不能用 'noopener' 第三参：那会拿不到句柄）
    expect(open.mock.calls[1][2]).toBeUndefined()
    expect((blank.handle as any).opener).toBeNull()
    expect(open.mock.calls[1][0]).toBe(PAY_URL)
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)

    // 再被拦截一次：面板切回「继续付款」形态，仍然只有这一张单
    open.mockImplementation(() => null)
    await checkoutPanel(wrapper)
      .findAll('button')
      .find((b: any) => b.text().includes(zhCN.gptRecharge.checkoutPanel.reopen))!
      .trigger('click')
    await flushPromises()
    expect(checkoutPanel(wrapper).text()).toContain(zhCN.gptRecharge.checkoutPanel.blockedHint)
    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('「查看订单进度」进 /recharge/orders/:orderNo', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    const blank = fakeBlankWindow()
    vi.spyOn(window, 'open').mockImplementation(() => blank.handle)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: PAY_URL } } })
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    const view = checkoutPanel(wrapper)
      .findAll('button')
      .find((b: any) => b.text().includes(zhCN.gptRecharge.checkoutPanel.viewProgress))
    await view!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/recharge/orders/R2026001')
    wrapper.unmount()
    vi.useRealTimers()
  })

  /** 手机形态的公共断言：不开新标签、当前标签页 assign、不出面板。 */
  const expectSameTabCheckout = async (wrapper: any, open: any, assignSpy: any) => {
    expect(open).not.toHaveBeenCalled()
    expect(assignSpy).toHaveBeenCalledWith(PAY_URL)
    expect(checkoutPanel(wrapper).exists()).toBe(false)
  }

  it('手机（375 宽）：当前标签页跳转，不开新标签、不出面板', async () => {
    vi.useFakeTimers()
    setPointerEnv(375)
    const open = vi.spyOn(window, 'open').mockImplementation(() => fakeBlankWindow().handle)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: PAY_URL } } })
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => {})
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    await expectSameTabCheckout(wrapper, open, assignSpy)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('触屏粗指针（宽度够也不开）：当前标签页跳转，不开新标签、不出面板', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440, true)
    const open = vi.spyOn(window, 'open').mockImplementation(() => fakeBlankWindow().handle)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { pay_url: PAY_URL } } })
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => {})
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    await expectSameTabCheckout(wrapper, open, assignSpy)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('按钮提前说清「在新标签页打开」：桌面且会话已核验时才出现，并挂到 aria-describedby', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    const { wrapper } = await mountPage('/recharge?plan=plus')
    // 会话还没核验：按钮禁用，不显示新标签页提示
    expect(wrapper.find('#recharge-pay-newtab-hint').exists()).toBe(false)
    await fillReady(wrapper)
    const buy = buyButton(wrapper)!
    expect(buy.attributes('aria-describedby')).toBe('recharge-pay-newtab-hint')
    expect(wrapper.find('#recharge-pay-newtab-hint').text()).toContain('新标签页')
    wrapper.unmount()
    vi.useRealTimers()

    // 手机端不开新标签，不该有这句提示
    vi.useFakeTimers()
    setPointerEnv(375)
    const mobile = await mountPage('/recharge?plan=plus')
    await fillReady(mobile.wrapper)
    expect(mobile.wrapper.find('#recharge-pay-newtab-hint').exists()).toBe(false)
    expect(buyButton(mobile.wrapper)!.attributes('aria-describedby')).toBeUndefined()
    mobile.wrapper.unmount()
    vi.useRealTimers()
  })

  it('中途被闸拦下（实时库存为 0）：不开任何新窗口，不残留空白标签页', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    plansResponse = SOLD_OUT

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(hoisted.createOrder).not.toHaveBeenCalled()
    expect(openSpy).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain(zhCN.gptRecharge.stockUnavailable)
    expect(checkoutPanel(wrapper).exists()).toBe(false)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('建单抛错：不开任何新窗口，落框下/顶部错误', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    hoisted.createOrder.mockRejectedValue(Object.assign(new Error('upstream down'), { status: 502, statusCode: 502 }))
    const { wrapper } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(hoisted.createOrder).toHaveBeenCalledTimes(1)
    expect(hoisted.pay).not.toHaveBeenCalled()
    expect(openSpy).not.toHaveBeenCalled()
    expect(checkoutPanel(wrapper).exists()).toBe(false)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('pay 抛错：不开任何新窗口，落订单页 pay_failed', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockRejectedValue(Object.assign(new Error('upstream down'), { status: 502, statusCode: 502 }))
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(openSpy).not.toHaveBeenCalled()
    expect(router.currentRoute.value.path).toBe('/recharge/orders/R2026001')
    expect(router.currentRoute.value.query.pay_failed).toBe('1')
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('桌面扫码模式：留在本页展示二维码、3 分钟窗口与订单倒计时，不跳转易支付收银台也不开新标签', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({
      data: {
        data: {
          interaction_mode: 'qr',
          qr_code: 'https://qr.example/abc',
          pay_url: PAY_URL,
          created_at: new Date().toISOString(),
        },
      },
    })
    hoisted.getOrder.mockResolvedValue({
      data: { data: { expires_at: new Date(Date.now() + 5 * 60_000).toISOString() } },
    })
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => {})
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)
    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()
    const panel = checkoutPanel(wrapper)
    await waitForQrImage(panel)

    expect(openSpy).not.toHaveBeenCalled()
    expect(assignSpy).not.toHaveBeenCalled()
    expect(router.currentRoute.value.path).toBe('/recharge')
    expect(hoisted.pay).toHaveBeenCalledWith('R2026001', { interaction_mode: 'qr' })
    expect(panel.exists()).toBe(true)
    expect(panel.find('img[src]').exists()).toBe(true)
    expect(panel.text()).toMatch(/\d{2}:\d{2}/)
    expect(panel.text()).toContain('3')

    // 3 分钟展示窗口到期：二维码移出 DOM，出现刷新入口；刷新强制新建尝试。
    vi.advanceTimersByTime(181_000)
    await flushPromises()
    expect(panel.find('img').exists()).toBe(false)
    const refresh = panel.findAll('button').find((b: any) => b.text().includes(zhCN.payment.qrRefreshAction))
    expect(refresh).toBeTruthy()
    hoisted.pay.mockClear()
    hoisted.pay.mockResolvedValue({
      data: {
        data: {
          interaction_mode: 'qr',
          qr_code: 'https://qr.example/new',
          pay_url: PAY_URL,
          created_at: new Date().toISOString(),
        },
      },
    })
    await refresh!.trigger('click')
    await flushPromises()
    await waitForQrImage(panel)
    expect(hoisted.pay).toHaveBeenCalledWith('R2026001', { interaction_mode: 'qr', force_new: true })
    expect(panel.find('img[src]').exists()).toBe(true)
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('只回二维码 / 处理中：不打开任何新窗口，仍落订单页渲染', async () => {
    vi.useFakeTimers()
    setPointerEnv(1440)
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R2026001' } } })
    hoisted.pay.mockResolvedValue({ data: { data: { qr_code: 'https://qr.example/abc', status: 'processing' } } })
    const { wrapper, router } = await mountPage('/recharge?plan=plus')
    await fillReady(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(openSpy).not.toHaveBeenCalled()
    expect(router.currentRoute.value.path).toBe('/recharge/orders/R2026001')
    wrapper.unmount()
    vi.useRealTimers()
  })
})

describe('充值页：内部测试档 mock001 直连入口', () => {
  const lastPlansOptions = () => hoisted.plans.mock.calls.at(-1)?.[0] as
    | { plan?: string; credentials?: string; headers?: Record<string, string> }
    | undefined

  it('普通模式：目录请求不带 plan，且即使后端混入 MOCK001 也不展示', async () => {
    plansResponse = {
      data: {
        data: {
          plans: [
            { ...MOCK_PLAN, sku_id: 'mock-leak' },
            { sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true, available: 5 },
          ],
        },
      },
    }
    const { wrapper } = await mountPage('/recharge?plan=plus')

    expect(lastPlansOptions()).toEqual({ credentials: 'same-origin' })
    expect(wrapper.text()).not.toContain(TEST_SKU_CODE)
    await openPlanPanel(wrapper)
    const codes = planOptions(wrapper).map((o: any) => o.text())
    expect(codes).toHaveLength(1)
    expect(codes[0]).toContain('PLUS')
    wrapper.unmount()
  })

  it('测试模式：只展示并预选 MOCK001，价格保留两位小数显示为 ¥0.01，请求带 plan=mock001', async () => {
    // 即使后端误返回真实档，前端也只保留测试 SKU，绝不回落真实四档。
    plansResponse = {
      data: {
        data: {
          plans: [
            { sku_id: '3', sku_code: 'PLUS', name: 'PLUS', price: '128.00', currency: 'CNY', saleable: true, available: 5 },
            MOCK_PLAN,
          ],
        },
      },
    }
    const { wrapper } = await mountPage(`/recharge?plan=${TEST_PLAN_KEY}`)

    expect(lastPlansOptions()).toEqual({
      plan: TEST_PLAN_KEY,
      credentials: 'same-origin',
    })
    expect(triggerText(wrapper)).toContain(TEST_SKU_CODE)
    expect(triggerText(wrapper)).toContain('¥0.01')
    expect(triggerText(wrapper)).not.toContain('128.00')

    await openPlanPanel(wrapper)
    const options = planOptions(wrapper)
    expect(options).toHaveLength(1)
    expect(options[0].text()).toContain(TEST_SKU_CODE)
    expect(selectedOption(wrapper).text()).toContain(TEST_SKU_CODE)
    wrapper.unmount()
  })

  it('测试模式目录为空：不预选任何真实档，给出不可售提示且付款不可用', async () => {
    plansResponse = EMPTY_CATALOG
    const { wrapper } = await mountPage(`/recharge?plan=${TEST_PLAN_KEY}`)

    expect(planTrigger(wrapper).exists()).toBe(false)
    expect(wrapper.text()).not.toContain('PLUS')
    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('测试档停售/售罄：条目与不可售提示都在，但不回落真实档', async () => {
    plansResponse = MOCK_UNSALEABLE
    const { wrapper } = await mountPage(`/recharge?plan=${TEST_PLAN_KEY}`)

    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    await openPlanPanel(wrapper)
    const options = planOptions(wrapper)
    expect(options).toHaveLength(1)
    expect(options[0].text()).toContain(TEST_SKU_CODE)
    expect(options[0].text()).toContain(zhCN.gptRecharge.stockSoldOut)
    expect(wrapper.text()).not.toContain('PLUS')
    expect(buyButton(wrapper)?.attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('支付前实时库存闸同样按测试模式带 plan=mock001 与 no-store 头', async () => {
    vi.useFakeTimers()
    plansResponse = MOCK_ONLY
    hoisted.createOrder.mockResolvedValue({ data: { data: { order_no: 'R-MOCK-1' } } })
    hoisted.pay.mockResolvedValue({ data: { data: {} } })
    const { wrapper } = await mountPage(`/recharge?plan=${TEST_PLAN_KEY}`)
    await fillContactAndSession(wrapper)

    await clickButtonByText(wrapper, zhCN.gptRecharge.buyButton)
    await flushPromises()

    expect(hoisted.plans).toHaveBeenCalledTimes(2)
    expect(lastPlansOptions()).toEqual({
      plan: TEST_PLAN_KEY,
      credentials: 'same-origin',
      headers: { 'Cache-Control': 'no-store' },
    })
    wrapper.unmount()
    vi.useRealTimers()
  })

  it('快速切换 mock001→plus→mock001：过期目录响应被 seq 丢弃，最终只保留最新测试目录', async () => {
    const deferreds: Array<{ resolve: (value: unknown) => void }> = []
    hoisted.plans.mockImplementation(
      () =>
        new Promise((resolve) => {
          deferreds.push({ resolve: resolve as (value: unknown) => void })
        }),
    )

    const { wrapper, router } = await mountPage(`/recharge?plan=${TEST_PLAN_KEY}`)
    await router.push('/recharge?plan=plus')
    await flushPromises()
    await router.push(`/recharge?plan=${TEST_PLAN_KEY}`)
    await flushPromises()

    expect(hoisted.plans).toHaveBeenCalledTimes(3)
    expect(hoisted.plans.mock.calls.map((c) => c[0]?.plan ?? null)).toEqual([
      TEST_PLAN_KEY,
      null,
      TEST_PLAN_KEY,
    ])

    // 前两次是已过期的旧模式响应：加载态不应提前结束，选择器也不应出现。
    deferreds[0].resolve(MOCK_ONLY)
    await flushPromises()
    expect(planTrigger(wrapper).exists()).toBe(false)
    deferreds[1].resolve(PLUS_ONLY)
    await flushPromises()
    expect(planTrigger(wrapper).exists()).toBe(false)

    deferreds[2].resolve(MOCK_ONLY)
    await flushPromises()
    await openPlanPanel(wrapper)
    expect(planOptions(wrapper)).toHaveLength(1)
    expect(triggerText(wrapper)).toContain(TEST_SKU_CODE)
    expect(triggerText(wrapper)).not.toContain('PLUS')
    wrapper.unmount()
  })

  it('模式切换即使旧目录为空也重新拉取；同模式切换真实档位不重新请求', async () => {
    plansResponse = EMPTY_CATALOG
    const { wrapper, router } = await mountPage(`/recharge?plan=${TEST_PLAN_KEY}`)
    expect(hoisted.plans).toHaveBeenCalledTimes(1)
    expect(lastPlansOptions()?.plan).toBe(TEST_PLAN_KEY)

    // mock → 普通：模式变化，空目录也要重新请求。
    await router.push('/recharge?plan=plus')
    await flushPromises()
    expect(hoisted.plans).toHaveBeenCalledTimes(2)
    expect(lastPlansOptions()).toEqual({ credentials: 'same-origin' })

    // 普通模式内 plus → pro100：目录不变，只就地重算预选，不重载。
    await router.push('/recharge?plan=pro100')
    await flushPromises()
    expect(hoisted.plans).toHaveBeenCalledTimes(2)
    // 空目录下指名档不可售的提示随 query 重算仍然成立。
    expect(wrapper.text()).toContain(zhCN.gptRecharge.planUnavailable)
    wrapper.unmount()
  })
})
