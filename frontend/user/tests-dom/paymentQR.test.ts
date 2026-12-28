import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia } from 'pinia'
import { readFileSync } from 'node:fs'
import zhCN from '../src/i18n/locales/zh-CN.json'
import Payment from '../src/views/Payment.vue'
import { clearGuestOrderAuth } from '../src/utils/guestOrderAuth'

const ORDER_NO = 'ORD-1'

const T0 = Date.parse('2026-12-28T10:00:00.000Z')

const hoisted = vi.hoisted(() => ({
  userDetail: vi.fn(),
  guestDetail: vi.fn(),
  loginCreate: vi.fn(),
  guestCreate: vi.fn(),
  loginLatest: vi.fn(),
  guestLatest: vi.fn(),
  getChannels: vi.fn(),
  walletAccount: vi.fn(),
  orderChannels: [] as any[],
  appConfig: {
    locale: 'zh-CN',
    server_time: Date.parse('2026-12-28T10:00:00.000Z'),
    default_payment_channel_id: 11,
    payment_channels: [] as any[],
  },
}))

vi.mock('../src/api', () => ({
  userOrderAPI: {
    detail: hoisted.userDetail,
    getPaymentChannels: hoisted.getChannels,
    create: hoisted.loginCreate,
    createAndPay: vi.fn(),
    list: vi.fn(),
    stats: vi.fn(),
    cancel: vi.fn(),
    downloadFulfillment: vi.fn(),
  },
  paymentAPI: {
    latest: hoisted.loginLatest,
    create: hoisted.loginCreate,
    capture: vi.fn(),
  },
  guestOrderAPI: {
    detail: hoisted.guestDetail,
    latestPayment: hoisted.guestLatest,
    createPayment: hoisted.guestCreate,
    capturePayment: vi.fn(),
  },
  walletAPI: {
    account: hoisted.walletAccount,
  },
}))

vi.mock('../src/stores/app', () => ({
  useAppStore: () => ({
    locale: 'zh-CN',
    loading: false,
    config: hoisted.appConfig,
    getServerTime: () => Date.now(),
    loadConfig: vi.fn(),
  }),
}))

vi.mock('../src/stores/telegramMiniApp', () => ({
  useTelegramMiniAppStore: () => ({
    isMiniApp: false,
    isReady: false,
    openLink: vi.fn(),
  }),
}))

vi.mock('qrcode', () => ({
  default: {
    toDataURL: vi.fn(async (content: string) =>
      `data:image/png;base64,${btoa(String(content || 'qr'))}`,
    ),
  },
}))

const qrChannel = (over: Record<string, unknown> = {}) => ({
  id: 11,
  name: '支付宝扫码',
  channel_type: 'alipay',
  provider_type: 'epay',
  interaction_mode: 'qr',
  ...over,
})

const redirectChannel = (over: Record<string, unknown> = {}) => ({
  id: 22,
  name: '支付宝跳转',
  channel_type: 'alipay',
  provider_type: 'epay',
  interaction_mode: 'redirect',
  ...over,
})

const makeOrder = (over: Record<string, unknown> = {}) => ({
  order_no: ORDER_NO,
  status: 'pending_payment',
  total_amount: '128.00',
  currency: 'CNY',
  expires_at: new Date(T0 + 5 * 60_000).toISOString(),
  items: [
    {
      quantity: 1,
      slug: 'test-product',
      title: { 'zh-CN': '测试商品' },
    },
  ],
  ...over,
})

const makePayment = (over: Record<string, unknown> = {}) => ({
  payment_id: 1001,
  channel_id: 11,
  order_no: ORDER_NO,
  created_at: new Date(T0).toISOString(),
  expires_at: new Date(T0 + 5 * 60_000).toISOString(),
  qr_code: 'initial-qr-payload',
  pay_url: 'https://pay.example.com/initial',
  interaction_mode: 'qr',
  provider_type: 'epay',
  channel_type: 'alipay',
  ...over,
})

const setChannels = (channels: any[]) => {
  hoisted.orderChannels = channels
  hoisted.appConfig.payment_channels = channels
}

const mountedWrappers: VueWrapper<any>[] = []

const findButtonByText = (wrapper: VueWrapper<any>, text: string) =>
  wrapper.findAll('button').find((button) => button.text().includes(text))

async function mountPayment(options: { guest?: boolean } = {}) {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/pay', name: 'payment', component: Payment },
      { path: '/me/orders', name: 'orders', component: { template: '<div />' } },
      { path: '/guest/orders', name: 'guest-orders', component: { template: '<div />' } },
      {
        path: '/products/:slug',
        name: 'product-detail',
        component: { template: '<div />' },
      },
      { path: '/products', name: 'products', component: { template: '<div />' } },
    ],
  })
  const query = `/pay?order_no=${ORDER_NO}${options.guest ? '&guest=1' : ''}`
  await router.push(query)
  await router.isReady()

  const i18n = createI18n({
    legacy: false,
    locale: 'zh-CN',
    messages: { 'zh-CN': zhCN },
  })

  const wrapper = mount(Payment, {
    global: {
      plugins: [router, i18n, createPinia()],
    },
    attachTo: document.body,
  })

  await flushPromises()
  await vi.advanceTimersByTimeAsync(300)
  await flushPromises()

  mountedWrappers.push(wrapper)
  return { wrapper, router }
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(T0)
  vi.spyOn(window, 'open').mockReturnValue(null)
  vi.spyOn(navigator, 'userAgent', 'get').mockReturnValue(
    'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36',
  )
  vi.spyOn(navigator, 'maxTouchPoints', 'get').mockReturnValue(0)
  vi.spyOn(window, 'matchMedia').mockImplementation(((query: string) => ({
    matches: query.includes('coarse') ? false : query.includes('fine'),
    media: query,
    onchange: null,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    addListener: vi.fn(),
    removeListener: vi.fn(),
    dispatchEvent: vi.fn(() => false),
  })) as any)

  setChannels([qrChannel()])
  hoisted.userDetail.mockReset().mockImplementation(async () => ({
    data: { data: makeOrder() },
  }))
  hoisted.guestDetail.mockReset().mockImplementation(async () => ({
    data: { data: makeOrder() },
  }))
  hoisted.loginLatest.mockReset().mockResolvedValue({ data: { data: makePayment() } })
  hoisted.guestLatest.mockReset().mockResolvedValue({ data: { data: makePayment() } })
  hoisted.loginCreate.mockReset().mockResolvedValue({ data: { data: makePayment() } })
  hoisted.guestCreate.mockReset().mockResolvedValue({ data: { data: makePayment() } })
  hoisted.getChannels.mockReset().mockImplementation(async () => ({
    data: { data: hoisted.orderChannels },
  }))
  hoisted.walletAccount.mockReset().mockResolvedValue({
    data: { data: { balance: '0' } },
  })
})

afterEach(async () => {
  for (const wrapper of mountedWrappers.splice(0)) {
    await wrapper.unmount()
  }
  clearGuestOrderAuth()
  sessionStorage.clear()
  document.body.innerHTML = ''
  vi.clearAllTimers()
  vi.useRealTimers()
  vi.restoreAllMocks()
})

describe('支付二维码窗口与订单过期', () => {
  it.each([
    ['login', false],
    ['guest', true],
  ] as const)('$name 场景：3 分钟后展示刷新遮罩且轮询继续', async (_name, guest) => {
    if (guest) {
      sessionStorage.setItem(
        'guest_order_auth',
        JSON.stringify({ email: 'buyer@example.com', order_password: 'secret' }),
      )
    }

    const { wrapper } = await mountPayment({ guest })

    expect(wrapper.find('img[alt="QR Code"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('二维码仅展示 3 分钟')
    expect(wrapper.text()).toContain('03:00')

    const detailBeforeExpiry = guest ? hoisted.guestDetail : hoisted.userDetail
    const initialDetailCalls = detailBeforeExpiry.mock.calls.length
    expect(initialDetailCalls).toBeGreaterThan(0)
    expect(hoisted.loginLatest).toHaveBeenCalledTimes(guest ? 0 : 1)
    expect(hoisted.guestLatest).toHaveBeenCalledTimes(guest ? 1 : 0)

    await vi.advanceTimersByTimeAsync(3 * 60_000)
    await flushPromises()

    expect(wrapper.find('img[alt="QR Code"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('二维码已过期')
    expect(wrapper.text()).toContain('订单尚未关闭，请刷新二维码继续支付。')
    expect(findButtonByText(wrapper, '刷新二维码')?.exists()).toBe(true)
    expect(wrapper.text()).not.toContain('订单已过期，请勿继续扫码支付')

    const detailAfterQrExpiry = detailBeforeExpiry.mock.calls.length
    expect(detailAfterQrExpiry).toBeGreaterThan(initialDetailCalls)
  })

  it.each([
    ['login', false],
    ['guest', true],
  ] as const)('$name 场景：刷新强制新建支付并按订单到期时间封顶倒计时', async (_name, guest) => {
    if (guest) {
      sessionStorage.setItem(
        'guest_order_auth',
        JSON.stringify({ email: 'buyer@example.com', order_password: 'secret' }),
      )
    }

    const { wrapper } = await mountPayment({ guest })
    await vi.advanceTimersByTimeAsync(3 * 60_000)
    await flushPromises()

    const refreshedPayment = makePayment({
      payment_id: 1002,
      created_at: new Date(T0 + 3 * 60_000).toISOString(),
      qr_code: 'refreshed-qr-payload',
      pay_url: 'https://pay.example.com/refreshed',
    })
    const createMock = guest ? hoisted.guestCreate : hoisted.loginCreate
    createMock.mockResolvedValueOnce({ data: { data: refreshedPayment } })

    const refreshButton = findButtonByText(wrapper, '刷新二维码')
    expect(refreshButton?.exists()).toBe(true)
    await refreshButton!.trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    await flushPromises()

    expect(createMock).toHaveBeenCalledTimes(1)
    const payload = createMock.mock.calls[0][0]
    expect(payload).toMatchObject({
      order_no: ORDER_NO,
      channel_id: 11,
      force_new: true,
    })
    if (guest) {
      expect(payload).toMatchObject({
        email: 'buyer@example.com',
        order_password: 'secret',
      })
    }

    const qrImages = wrapper.findAll('img[alt="QR Code"]')
    expect(qrImages.length).toBeGreaterThan(0)
    const lastQrSrc = qrImages[qrImages.length - 1].attributes('src')
    expect(lastQrSrc).toContain(btoa('refreshed-qr-payload'))
    expect(wrapper.text()).toContain('02:00')
  })

  it.each([
    ['login', false],
    ['guest', true],
  ] as const)('$name 场景：二维码渠道被关闭后，刷新自动回落到可用跳转渠道', async (_name, guest) => {
    if (guest) {
      sessionStorage.setItem(
        'guest_order_auth',
        JSON.stringify({ email: 'buyer@example.com', order_password: 'secret' }),
      )
    }

    setChannels([redirectChannel()])
    const { wrapper } = await mountPayment({ guest })

    expect(wrapper.text()).toContain('二维码仅展示 3 分钟')
    await vi.advanceTimersByTimeAsync(3 * 60_000)
    await flushPromises()

    const createMock = guest ? hoisted.guestCreate : hoisted.loginCreate
    createMock.mockResolvedValueOnce({
      data: {
        data: makePayment({
          channel_id: 22,
          interaction_mode: 'redirect',
          qr_code: '',
          pay_url: 'https://pay.example.com/redirect',
        }),
      },
    })

    await findButtonByText(wrapper, '刷新二维码')!.trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    await flushPromises()

    expect(createMock).toHaveBeenCalledTimes(1)
    expect(createMock.mock.calls[0][0]).toMatchObject({
      order_no: ORDER_NO,
      channel_id: 22,
      force_new: true,
      ...(guest
        ? {
            email: 'buyer@example.com',
            order_password: 'secret',
          }
        : {}),
    })
    expect(wrapper.text()).not.toContain('请选择支付方式')
    expect(findButtonByText(wrapper, '打开支付链接')?.exists()).toBe(true)
  })

  it('用户手动选择的渠道失效时保留选择异常，不静默替换', async () => {
    setChannels([
      qrChannel({ id: 11, name: '支付宝A' }),
      qrChannel({ id: 12, name: '支付宝B' }),
    ])
    hoisted.loginLatest.mockRejectedValue(new Error('no existing payment'))
    vi.spyOn(console, 'error').mockImplementation(() => {})

    const { wrapper } = await mountPayment()
    const firstChannel = findButtonByText(wrapper, '支付宝A')
    expect(firstChannel?.exists()).toBe(true)
    await firstChannel!.trigger('click')
    await flushPromises()

    hoisted.userDetail.mockResolvedValue({
      data: {
        data: makeOrder({ allowed_payment_channel_ids: [12] }),
      },
    })
    setChannels([qrChannel({ id: 12, name: '支付宝B' })])

    await findButtonByText(wrapper, '刷新订单状态')!.trigger('click')
    await vi.advanceTimersByTimeAsync(400)
    await flushPromises()

    expect(wrapper.text()).toContain('请选择支付方式')
    expect(hoisted.loginCreate).not.toHaveBeenCalled()
  })

  it('订单到期时间缺失但支付创建时间有效时，二维码倒计时到期且轮询继续', async () => {
    hoisted.userDetail.mockImplementation(async () => ({
      data: { data: makeOrder({ expires_at: null }) },
    }))
    hoisted.loginLatest.mockResolvedValue({
      data: { data: makePayment({ expires_at: null }) },
    })

    const setIntervalSpy = vi.spyOn(window, 'setInterval')
    const clearIntervalSpy = vi.spyOn(window, 'clearInterval')
    const { wrapper } = await mountPayment()

    const countdownIntervalId = setIntervalSpy.mock.calls
      .map((call, index) => ({
        delay: call[1],
        id: setIntervalSpy.mock.results[index]?.value,
      }))
      .find((item) => item.delay === 1000)?.id

    expect(wrapper.vm.showCountdown).toBe(false)
    expect(wrapper.text()).toContain('03:00')
    expect(countdownIntervalId).toBeDefined()

    await vi.advanceTimersByTimeAsync(3 * 60_000)
    await flushPromises()

    expect(wrapper.find('img[alt="QR Code"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('二维码已过期')
    expect(wrapper.text()).not.toContain('订单已过期，请勿继续扫码支付')
    expect(clearIntervalSpy).toHaveBeenCalledWith(countdownIntervalId)

    const detailCallsAtQrExpiry = hoisted.userDetail.mock.calls.length
    await vi.advanceTimersByTimeAsync(5_000)
    await flushPromises()

    expect(hoisted.userDetail.mock.calls.length).toBeGreaterThan(detailCallsAtQrExpiry)
    expect(wrapper.text()).not.toContain('订单已过期，请勿继续扫码支付')
  })

  it('二维码过期后订单在非轮询网格时间到期时立即响应并停止详情轮询', async () => {
    const orderExpiresAt = T0 + 4 * 60_000 + 58_000
    hoisted.userDetail.mockResolvedValue({
      data: { data: makeOrder({ expires_at: new Date(orderExpiresAt).toISOString() }) },
    })

    const { wrapper } = await mountPayment()
    expect(wrapper.find('img[alt="QR Code"]').exists()).toBe(true)

    await vi.advanceTimersByTimeAsync(4 * 60_000 + 57_000)
    await flushPromises()
    expect(wrapper.text()).not.toContain('订单已过期，请勿继续扫码支付')

    const detailCallsBeforeExpiry = hoisted.userDetail.mock.calls.length

    await vi.advanceTimersByTimeAsync(2_000)
    await flushPromises()

    expect(wrapper.text()).toContain('订单已过期，请勿继续扫码支付')
    expect(wrapper.find('img[alt="QR Code"]').exists()).toBe(false)
    expect(hoisted.userDetail.mock.calls.length).toBe(detailCallsBeforeExpiry)

    await vi.advanceTimersByTimeAsync(6_000)
    await flushPromises()
    expect(hoisted.userDetail.mock.calls.length).toBe(detailCallsBeforeExpiry)
  })

  it('卸载支付页时清理轮询和倒计时定时器', async () => {
    const { wrapper } = await mountPayment()
    expect(vi.getTimerCount()).toBeGreaterThan(0)

    const trackedIndex = mountedWrappers.indexOf(wrapper)
    if (trackedIndex >= 0) {
      mountedWrappers.splice(trackedIndex, 1)
    }
    await wrapper.unmount()

    expect(vi.getTimerCount()).toBe(0)
  })

  it('订单到期后停止轮询并展示重新下单入口', async () => {
    const { wrapper, router } = await mountPayment()
    const detailCallsAfterInitial = hoisted.userDetail.mock.calls.length

    await vi.advanceTimersByTimeAsync(5 * 60_000 + 6_000)
    await flushPromises()

    expect(wrapper.text()).toContain('订单已过期，请勿继续扫码支付')
    expect(wrapper.text()).toContain('请重新下单。如您已完成付款，请联系客服并提供订单号。')
    const reorderButton = wrapper.findAll('a').find((link) => link.text().includes('重新下单'))
    expect(reorderButton?.exists()).toBe(true)
    expect(wrapper.find('img[alt="QR Code"]').exists()).toBe(false)

    const reorderLink = wrapper.find('a[href="/products/test-product"]')
    expect(reorderLink.exists()).toBe(true)
    expect(reorderLink.attributes('href')).toBe('/products/test-product')
    expect(wrapper.find('a[href="/me/orders"]').exists()).toBe(true)

    const callsAtExpiry = hoisted.userDetail.mock.calls.length
    expect(callsAtExpiry).toBeGreaterThan(detailCallsAfterInitial)

    await vi.advanceTimersByTimeAsync(6_000)
    await flushPromises()
    expect(hoisted.userDetail.mock.calls.length).toBe(callsAtExpiry)
    expect(router.currentRoute.value.name).toBe('payment')
  })

  it('三套模板都保留刷新、倒计时、兜底链接、重下单和订单取消分支', () => {
    const files = [
      '../src/views/Payment.vue',
      '../src/templates/atelier/Payment.vue',
      '../src/templates/vault/Payment.vue',
    ]

    for (const file of files) {
      const source = readFileSync(new URL(file, import.meta.url), 'utf8')
      expect(source).toContain('v-if="showQRCode || showQRExpired"')
      expect(source).toContain('v-else-if="showPayLink"')
      expect(source).toContain('qrRefreshTitle')
      expect(source).toContain('refreshQRCode')
      expect(source).toContain('qrWindowHint')
      expect(source).toContain('qrFallbackLink')
      expect(source).toContain('reorderLink')
      expect(source).toContain('qrExpiredTitle')
      expect(source).toContain('qrExpiredDesc')
      expect(source).toContain('orderCanceled')
      expect(source).toContain('@update:model-value="selectChannel($event)"')
      expect(source).not.toContain('@update:model-value="selectedChannelId = $event"')
    }
  })
})
