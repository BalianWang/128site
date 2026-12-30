import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h, type Component } from 'vue'
import i18n from '@/i18n'
import { Select } from '@/components/ui/select'
import { RECHARGE_FULFILLMENT_TYPE } from '@/utils/fulfillment'
import type { AdminProduct, AdminProductSKU } from '@/api/types'
import ProductEditModal from './ProductEditModal.vue'

const mocks = vi.hoisted(() => ({
  getProduct: vi.fn(),
  getPaymentChannels: vi.fn(),
  updateProduct: vi.fn(),
  createProduct: vi.fn(),
  confirmAction: vi.fn(),
  notifyError: vi.fn(),
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    getProduct: mocks.getProduct,
    getPaymentChannels: mocks.getPaymentChannels,
    updateProduct: mocks.updateProduct,
    createProduct: mocks.createProduct,
  },
}))

vi.mock('@/utils/confirm', () => ({
  confirmAction: mocks.confirmAction,
}))

vi.mock('@/utils/notify', () => ({
  notifyError: mocks.notifyError,
}))

const category = {
  id: 1,
  parent_id: 0,
  slug: 'recharge',
  name: { 'zh-CN': '充值商品', 'zh-TW': '儲值商品', 'en-US': 'Recharge' },
  icon: '',
  sort_order: 0,
  is_active: true,
  created_at: '2026-12-29T00:00:00Z',
}

const makeSku = (overrides: Partial<AdminProductSKU> = {}): AdminProductSKU => ({
  id: 11,
  product_id: 100,
  sku_code: 'PLUS',
  spec_values: { 'zh-CN': 'Plus' },
  price_amount: 128,
  cost_price_amount: 80,
  manual_stock_total: 0,
  manual_stock_locked: 0,
  manual_stock_sold: 0,
  auto_stock_available: 0,
  auto_stock_total: 0,
  affiliate_rate_percent: null,
  is_active: true,
  sort_order: 0,
  created_at: '2026-12-29T00:00:00Z',
  updated_at: '2026-12-29T00:00:00Z',
  ...overrides,
})

const makeProduct = (overrides: Partial<AdminProduct> = {}): AdminProduct => ({
  id: 100,
  category_id: 1,
  slug: 'gpt-recharge',
  seo_meta: {},
  title: { 'zh-CN': 'GPT 充值', 'zh-TW': 'GPT 儲值', 'en-US': 'GPT Recharge' },
  description: { 'zh-CN': '', 'zh-TW': '', 'en-US': '' },
  content: { 'zh-CN': '', 'zh-TW': '', 'en-US': '' },
  price_amount: 128,
  cost_price_amount: 80,
  images: [],
  tags: [],
  purchase_type: 'member',
  min_purchase_quantity: 1,
  max_purchase_quantity: 10,
  stock_display_mode: 'exact',
  fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
  manual_form_schema: null,
  manual_stock_total: 0,
  manual_stock_locked: 0,
  manual_stock_sold: 0,
  payment_channel_ids: '',
  affiliate_rate_percent: null,
  auto_stock_available: 0,
  auto_stock_total: 0,
  auto_stock_locked: 0,
  auto_stock_sold: 0,
  is_mapped: false,
  is_active: true,
  sort_order: 7,
  created_at: '2026-12-29T00:00:00Z',
  updated_at: '2026-12-29T00:00:00Z',
  skus: [makeSku()],
  ...overrides,
})

const dialogStub = defineComponent({
  name: 'Dialog',
  setup(_, { slots }) {
    return () => h('div', { class: 'dialog-stub' }, slots.default?.())
  },
})

const headerStub = defineComponent({
  name: 'DialogHeader',
  setup(_, { slots }) {
    return () => h('div', { class: 'dialog-header-stub' }, slots.default?.())
  },
})

const titleStub = defineComponent({
  name: 'DialogTitle',
  setup(_, { slots }) {
    return () => h('h2', { class: 'dialog-title-stub' }, slots.default?.())
  },
})

const contentStub = defineComponent({
  name: 'DialogScrollContent',
  setup(_, { slots }) {
    return () => h('div', { class: 'dialog-content-stub' }, slots.default?.())
  },
})

let wrapper: VueWrapper | undefined

const t = (key: string, params?: Record<string, unknown>) =>
  params ? i18n.global.t(key, params) : i18n.global.t(key)

const inputByPlaceholder = (text: string) =>
  wrapper!.find(`input[placeholder="${text}"]`)

const skuInput = (index: number, placeholder: string) =>
  wrapper!.findAll(`input[placeholder="${placeholder}"]`)[index]!

const setInput = async (input: ReturnType<VueWrapper['find']>, value: string | number) => {
  await input.setValue(value)
}

const addSku = async () => {
  const button = wrapper!
    .findAll('button')
    .find((node) => node.text().includes(t('admin.products.form.skuAdd')))
  expect(button, 'add SKU button').toBeDefined()
  await button!.trigger('click')
  await flushPromises()
}

const selectFulfillmentType = async (value: string) => {
  const fulfillmentSelect = wrapper!
    .findAllComponents(Select)
    .find((component) => component.props('modelValue') === 'manual')
  expect(fulfillmentSelect, 'fulfillment select').toBeDefined()
  await fulfillmentSelect!.vm.$emit('update:modelValue', value)
  await flushPromises()
}

const submitForm = async () => {
  await wrapper!.find('form').trigger('submit')
  await flushPromises()
}

const mountModal = async (productId: number | null = 100, product?: AdminProduct) => {
  mocks.getProduct.mockResolvedValue({ data: { data: product ?? makeProduct() } })
  mocks.getPaymentChannels.mockResolvedValue({ data: { data: [] } })
  mocks.updateProduct.mockResolvedValue({ data: { data: makeProduct() } })
  mocks.createProduct.mockResolvedValue({ data: { data: makeProduct({ id: 101 }) } })

  wrapper = mount(ProductEditModal as Component, {
    props: {
      modelValue: false,
      productId,
      categories: [category],
      siteCurrency: 'CNY',
      supportedLocales: ['zh-CN', 'zh-TW', 'en-US'],
    },
    global: {
      plugins: [i18n],
      stubs: {
        Dialog: dialogStub,
        DialogScrollContent: contentStub,
        DialogHeader: headerStub,
        DialogTitle: titleStub,
        MediaPicker: true,
        RichEditor: true,
      },
    },
  })

  await wrapper.setProps({ modelValue: true })
  await vi.waitFor(() => {
    if (productId !== null) {
      expect(mocks.getProduct).toHaveBeenCalledWith(productId)
    }
  })
  await flushPromises()
  return wrapper
}

describe('ProductEditModal 内部测试 SKU 保存编排', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    sessionStorage.clear()
    i18n.global.locale.value = 'zh-CN'
  })

  afterEach(() => {
    wrapper?.unmount()
    wrapper = undefined
  })

  it('新增 MOCK001 时先确认；确认后保留真实 SKU、排序和既有字段并提交', async () => {
    await mountModal(100, makeProduct())

    await setInput(
      skuInput(0, t('admin.products.form.skuPricePlaceholder')),
      299,
    )
    await addSku()

    await setInput(
      skuInput(1, t('admin.products.form.skuCodePlaceholder')),
      'MOCK001',
    )
    await setInput(
      skuInput(1, t('admin.products.form.skuPricePlaceholder')),
      0.01,
    )
    await setInput(
      skuInput(1, t('admin.products.form.skuCostPricePlaceholder')),
      0.01,
    )
    await setInput(
      skuInput(1, t('admin.products.form.skuSortPlaceholder')),
      1,
    )

    mocks.confirmAction.mockResolvedValue(true)
    await submitForm()

    expect(mocks.confirmAction).toHaveBeenCalledTimes(1)
    expect(mocks.confirmAction).toHaveBeenCalledWith(
      expect.objectContaining({
        title: t('admin.products.confirmInternalTestSKUTitle'),
        description: t('admin.products.confirmInternalTestSKUDescription'),
        confirmText: t('admin.products.confirmInternalTestSKUConfirm'),
      }),
    )

    expect(mocks.updateProduct).toHaveBeenCalledTimes(1)
    const [productId, payload] = mocks.updateProduct.mock.calls[0]!
    expect(productId).toBe(100)
    expect(payload).toMatchObject({
      category_id: 1,
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      price_amount: 299,
      cost_price_amount: 80,
      sort_order: 7,
      manual_stock_total: 0,
    })
    expect(payload.skus).toEqual([
      {
        id: 11,
        sku_code: 'PLUS',
        spec_values: { 'zh-CN': 'Plus' },
        price_amount: 299,
        cost_price_amount: 80,
        manual_stock_total: 0,
        affiliate_rate_percent: null,
        is_active: true,
        sort_order: 0,
      },
      {
        id: undefined,
        sku_code: 'MOCK001',
        spec_values: {},
        price_amount: 0.01,
        cost_price_amount: 0.01,
        manual_stock_total: 0,
        affiliate_rate_percent: null,
        is_active: true,
        sort_order: 1,
      },
    ])

    expect(wrapper!.emitted('success')).toHaveLength(1)
    const modelUpdates = wrapper!.emitted('update:modelValue') ?? []
    expect(modelUpdates[modelUpdates.length - 1]).toEqual([false])
  })

  it('取消 MOCK001 二次确认时不更新、不关闭，也不发送 success', async () => {
    await mountModal(
      100,
      makeProduct({
        skus: [
          makeSku(),
          makeSku({
            id: 12,
            sku_code: 'MOCK001',
            spec_values: { 'zh-CN': '内部测试档' },
            price_amount: 0.01,
            cost_price_amount: 0.01,
            sort_order: 1,
          }),
        ],
      }),
    )

    await setInput(
      skuInput(0, t('admin.products.form.skuPricePlaceholder')),
      299,
    )
    mocks.confirmAction.mockResolvedValue(false)
    await submitForm()

    expect(mocks.confirmAction).toHaveBeenCalledTimes(1)
    expect(mocks.updateProduct).not.toHaveBeenCalled()
    expect(mocks.createProduct).not.toHaveBeenCalled()
    expect(wrapper!.emitted('success')).toBeUndefined()
    expect(wrapper!.emitted('update:modelValue')).toBeUndefined()
    expect(wrapper!.find('form').exists()).toBe(true)
  })

  it('保留的既有 MOCK001 也会二次确认；保存时完整回传其规格、成本、状态和排序', async () => {
    await mountModal(
      100,
      makeProduct({
        sort_order: 9,
        skus: [
          makeSku({ price_amount: 128, sort_order: 0 }),
          makeSku({
            id: 12,
            sku_code: 'MOCK001',
            spec_values: { 'zh-CN': '内部测试档', 'en-US': 'Internal test' },
            price_amount: 0.01,
            cost_price_amount: 0.01,
            affiliate_rate_percent: 0,
            is_active: false,
            sort_order: 3,
          }),
        ],
      }),
    )

    await setInput(
      skuInput(0, t('admin.products.form.skuPricePlaceholder')),
      300,
    )
    mocks.confirmAction.mockResolvedValue(true)
    await submitForm()

    expect(mocks.updateProduct).toHaveBeenCalledTimes(1)
    const [, payload] = mocks.updateProduct.mock.calls[0]!
    expect(payload.sort_order).toBe(9)
    expect(payload.skus).toEqual([
      expect.objectContaining({
        id: 11,
        sku_code: 'PLUS',
        price_amount: 300,
        cost_price_amount: 80,
        sort_order: 0,
      }),
      {
        id: 12,
        sku_code: 'MOCK001',
        spec_values: {
          'zh-CN': '内部测试档',
          'en-US': 'Internal test',
        },
        price_amount: 0.01,
        cost_price_amount: 0.01,
        manual_stock_total: 0,
        affiliate_rate_percent: 0,
        is_active: false,
        sort_order: 3,
      },
    ])
  })

  it('真实档改码为 MOCK001 时不确认、不提交，并显示字段校验错误', async () => {
    await mountModal(100, makeProduct())

    await setInput(
      skuInput(0, t('admin.products.form.skuCodePlaceholder')),
      'MOCK001',
    )
    await submitForm()

    expect(mocks.confirmAction).not.toHaveBeenCalled()
    expect(mocks.updateProduct).not.toHaveBeenCalled()
    expect(mocks.notifyError).toHaveBeenCalledWith(
      t('admin.products.errors.skuInternalTestRecodeRejected', { code: 'PLUS' }),
    )
    expect(wrapper!.emitted('success')).toBeUndefined()
  })

  it('SKU 价格非法时不确认、不提交，并显示带行号的校验错误', async () => {
    await mountModal(100, makeProduct())

    await setInput(
      skuInput(0, t('admin.products.form.skuPricePlaceholder')),
      0,
    )
    await submitForm()

    expect(mocks.confirmAction).not.toHaveBeenCalled()
    expect(mocks.updateProduct).not.toHaveBeenCalled()
    expect(mocks.notifyError).toHaveBeenCalledWith(
      t('admin.products.errors.skuPriceInvalid', { index: 1 }),
    )
  })

  it('新建充值商品携带 MOCK001 时在确认前被拒绝，且不调用创建接口', async () => {
    await mountModal(null)

    await setInput(inputByPlaceholder(t('admin.products.form.titlePlaceholder')), '新充值商品')
    await setInput(inputByPlaceholder(t('admin.products.form.slugPlaceholder')), 'new-recharge')

    const categorySelect = wrapper!.findAllComponents(Select)[0]
    expect(categorySelect).toBeDefined()
    await categorySelect!.vm.$emit('update:modelValue', 1)
    await selectFulfillmentType(RECHARGE_FULFILLMENT_TYPE)

    await addSku()
    await setInput(
      skuInput(0, t('admin.products.form.skuCodePlaceholder')),
      'MOCK001',
    )
    await setInput(
      skuInput(0, t('admin.products.form.skuPricePlaceholder')),
      0.01,
    )

    await submitForm()

    expect(mocks.confirmAction).not.toHaveBeenCalled()
    expect(mocks.createProduct).not.toHaveBeenCalled()
    expect(mocks.updateProduct).not.toHaveBeenCalled()
    expect(mocks.notifyError).toHaveBeenCalledWith(
      t('admin.products.errors.skuInternalTestNotAllowed'),
    )
  })
})
