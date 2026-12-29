import { describe, expect, it } from 'vitest'
import {
  CARD_SECRET_FULFILLMENT_TYPES,
  FULFILLMENT_TYPE_VALUES,
  INTERNAL_TEST_SKU_CODE,
  RECHARGE_FULFILLMENT_TYPE,
  RECHARGE_SKU_CODES,
  SKUValidationError,
  fulfillmentTypeLabel,
  hasAddedInternalTestSKU,
  normalizeRechargeSKUCode,
  normalizeSKUsForSubmit,
  usesCardSecretStock,
  usesRechargeCardSecrets,
  type NormalizedSKUForm,
  type NormalizedSKUFormItem,
} from './fulfillment'

const mockSkuRow = (overrides: Partial<NormalizedSKUFormItem> = {}): NormalizedSKUFormItem => ({
  id: 0,
  sku_code: 'PLUS',
  original_sku_code: '',
  spec_values: {},
  price_amount: 199,
  cost_price_amount: 100,
  manual_stock_total: 0,
  original_manual_stock_total: 0,
  affiliate_rate_percent: '',
  is_active: true,
  sort_order: 0,
  ...overrides,
})

const expectSkuErrorCode = (fn: () => unknown, code: string) => {
  try {
    fn()
    throw new Error('expected normalizeSKUsForSubmit to throw')
  } catch (error) {
    expect(error).toBeInstanceOf(SKUValidationError)
    expect((error as SKUValidationError).code).toBe(code)
  }
}

const t = ((key: string) => `T:${key}`) as unknown as Parameters<typeof fulfillmentTypeLabel>[0]

describe('fulfillment 交付类型（缺陷 29：后台建品与选卡接入充值内部卡）', () => {
  it('后台建品下拉必须包含充值内部卡', () => {
    expect(FULFILLMENT_TYPE_VALUES).toContain(RECHARGE_FULFILLMENT_TYPE)
    expect(FULFILLMENT_TYPE_VALUES).toEqual(['manual', 'auto', 'gpt_recharge'])
  })

  it('卡密来源只收自动发货与充值内部卡', () => {
    expect(CARD_SECRET_FULFILLMENT_TYPES).toEqual(['auto', 'gpt_recharge'])
    expect(usesCardSecretStock('auto')).toBe(true)
    expect(usesCardSecretStock('gpt_recharge')).toBe(true)
    expect(usesCardSecretStock(' GPT_RECHARGE ')).toBe(true)
    expect(usesCardSecretStock('manual')).toBe(false)
    expect(usesCardSecretStock('upstream')).toBe(false)
    expect(usesCardSecretStock(undefined)).toBe(false)
  })

  it('充值内部卡判定不能把普通卡密商品算进去', () => {
    expect(usesRechargeCardSecrets('gpt_recharge')).toBe(true)
    expect(usesRechargeCardSecrets('auto')).toBe(false)
    expect(usesRechargeCardSecrets('manual')).toBe(false)
  })

  it('交付类型文案按作用域取 key，充值内部卡不落回人工交付', () => {
    expect(fulfillmentTypeLabel(t, 'gpt_recharge')).toBe('T:orderDetail.fulfillmentTypes.gptRecharge')
    expect(fulfillmentTypeLabel(t, 'gpt_recharge', 'admin.orders')).toBe('T:admin.orders.fulfillmentTypes.gptRecharge')
    expect(fulfillmentTypeLabel(t, 'auto')).toBe('T:orderDetail.fulfillmentTypes.auto')
    expect(fulfillmentTypeLabel(t, 'unknown-type')).toBe('unknown-type')
    expect(fulfillmentTypeLabel(t, '')).toBe('-')
  })

  it('套餐编码归一与后端白名单一致', () => {
    expect([...RECHARGE_SKU_CODES]).toEqual(['PLUS', 'PRO5', 'PRO20', 'PRO50'])
    // MOCK001 是内部测试编码，不进入四档建议列表/下拉候选。
    expect(RECHARGE_SKU_CODES).not.toContain(INTERNAL_TEST_SKU_CODE)
    expect(normalizeRechargeSKUCode(' plus ')).toBe('PLUS')
    expect(normalizeRechargeSKUCode('pro5')).toBe('PRO5')
    expect(normalizeRechargeSKUCode('Pro20')).toBe('PRO20')
    expect(normalizeRechargeSKUCode('PRO50')).toBe('PRO50')
    expect(normalizeRechargeSKUCode('PRO')).toBe('')
    expect(normalizeRechargeSKUCode('PLUS-1')).toBe('')
    expect(normalizeRechargeSKUCode('DEFAULT')).toBe('')
    expect(normalizeRechargeSKUCode('')).toBe('')
    expect(normalizeRechargeSKUCode(undefined)).toBe('')
  })

  it('内部测试码 MOCK001 按 trim/大写口径归一，但不等于真实档位', () => {
    expect(normalizeRechargeSKUCode('mock001')).toBe('MOCK001')
    expect(normalizeRechargeSKUCode('  Mock001 ')).toBe('MOCK001')
    expect(normalizeRechargeSKUCode('MOCK002')).toBe('')
    expect(normalizeRechargeSKUCode('MOCK')).toBe('')
  })
})

describe('normalizeSKUsForSubmit 保留内部测试 SKU 与既有字段（Task 13）', () => {
  it('仅改真实档价格时，MOCK001 行的全部字段与顺序原样回传，且不提交 original_sku_code', () => {
    const form: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: [
        mockSkuRow({
          id: 11,
          sku_code: 'PLUS',
          original_sku_code: 'PLUS',
          price_amount: 299,
          cost_price_amount: 120,
          sort_order: 0,
        }),
        mockSkuRow({
          id: 12,
          sku_code: 'MOCK001',
          original_sku_code: 'MOCK001',
          spec_values: { 'zh-CN': '内部测试档' },
          price_amount: 0.01,
          cost_price_amount: 0.01,
          affiliate_rate_percent: null,
          sort_order: 1,
        }),
      ],
    }

    const result = normalizeSKUsForSubmit(form, { allowNewInternalTestSKU: true })

    expect(result).toHaveLength(2)
    expect(result.map((sku) => sku.sku_code)).toEqual(['PLUS', 'MOCK001'])

    // 既有 SKU 的序列化字段顺序与历史实现保持一致。
    expect(Object.keys(result[0]!)).toEqual([
      'id',
      'sku_code',
      'spec_values',
      'price_amount',
      'cost_price_amount',
      'manual_stock_total',
      'affiliate_rate_percent',
      'is_active',
      'sort_order',
    ])
    expect(Object.keys(result[1]!)).toEqual([
      'id',
      'sku_code',
      'spec_values',
      'price_amount',
      'cost_price_amount',
      'manual_stock_total',
      'affiliate_rate_percent',
      'is_active',
      'sort_order',
    ])

    expect(result[0]).toEqual({
      id: 11,
      sku_code: 'PLUS',
      spec_values: {},
      price_amount: 299,
      cost_price_amount: 120,
      // 充值商品不使用手工库存，既有行也固定提交 0（后端按充值语义处理）。
      manual_stock_total: 0,
      affiliate_rate_percent: null,
      is_active: true,
      sort_order: 0,
    })
    expect(result[1]).toEqual({
      id: 12,
      sku_code: 'MOCK001',
      spec_values: { 'zh-CN': '内部测试档' },
      price_amount: 0.01,
      cost_price_amount: 0.01,
      manual_stock_total: 0,
      affiliate_rate_percent: null,
      is_active: true,
      sort_order: 1,
    })

    // original_sku_code 仅为前端加载/改码判定元数据，不进入提交 payload。
    expect(JSON.stringify(result)).not.toContain('original_sku_code')
  })

  it('编辑已有充值商品时允许新增 MOCK001 行（组件确认后提交）', () => {
    const form: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: [
        mockSkuRow({ id: 11, sku_code: 'PLUS', original_sku_code: 'PLUS', price_amount: 199 }),
        mockSkuRow({
          id: 0,
          sku_code: 'MOCK001',
          original_sku_code: '',
          price_amount: 0.01,
          cost_price_amount: 0.01,
          sort_order: 1,
        }),
      ],
    }

    const result = normalizeSKUsForSubmit(form, { allowNewInternalTestSKU: true })

    expect(result.map((sku) => sku.sku_code)).toEqual(['PLUS', 'MOCK001'])
    expect(result[1]).toMatchObject({ id: undefined, sku_code: 'MOCK001', sort_order: 1 })
  })

  it('新建充值商品携带 MOCK001 时拒绝（allowNewInternalTestSKU 缺省/false）', () => {
    const form: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: [mockSkuRow({ sku_code: 'MOCK001', original_sku_code: '' })],
    }

    expectSkuErrorCode(
      () => normalizeSKUsForSubmit(form, { allowNewInternalTestSKU: false }),
      'skuInternalTestNotAllowed'
    )
    expectSkuErrorCode(() => normalizeSKUsForSubmit(form), 'skuInternalTestNotAllowed')
  })

  it('把真实套餐档改码为 MOCK001 时即使在编辑模式也硬拒绝', () => {
    const form: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: [
        mockSkuRow({
          id: 11,
          sku_code: 'MOCK001',
          original_sku_code: 'PLUS',
          price_amount: 199,
        }),
      ],
    }

    expectSkuErrorCode(
      () => normalizeSKUsForSubmit(form, { allowNewInternalTestSKU: true }),
      'skuInternalTestRecodeRejected'
    )
  })

  it('非充值商品不套用充值白名单，MOCK001 仍按普通自定义编码处理', () => {
    const form: NormalizedSKUForm = {
      fulfillment_type: 'manual',
      skus: [mockSkuRow({ sku_code: 'MOCK001', original_sku_code: '' })],
    }

    const result = normalizeSKUsForSubmit(form, { allowNewInternalTestSKU: false })
    expect(result[0]?.sku_code).toBe('MOCK001')
  })

  it('仅“全新新增的 MOCK001 行”需要二次确认；保留既有 MOCK 与真实档改码不重复弹确认', () => {
    const form: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: [
        // 既有 MOCK001：保留，无需确认。
        mockSkuRow({ id: 12, sku_code: 'MOCK001', original_sku_code: 'MOCK001', sort_order: 0 }),
        // 本次新填的 MOCK001：需要确认。
        mockSkuRow({ id: 0, sku_code: 'mock001', original_sku_code: '', sort_order: 1 }),
        // 真实档改码为 MOCK001：由序列化硬拒绝，不进入新增确认流程。
        mockSkuRow({ id: 11, sku_code: 'MOCK001', original_sku_code: 'PLUS', sort_order: 2 }),
      ],
    }

    expect(hasAddedInternalTestSKU(form, { allowNewInternalTestSKU: true })).toBe(true)
    // 非编辑/非充值场景不弹确认。
    expect(hasAddedInternalTestSKU(form, { allowNewInternalTestSKU: false })).toBe(false)
    expect(
      hasAddedInternalTestSKU(
        { ...form, fulfillment_type: 'manual' },
        { allowNewInternalTestSKU: true }
      )
    ).toBe(false)

    const keepOnly: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: [mockSkuRow({ id: 12, sku_code: 'MOCK001', original_sku_code: 'MOCK001' })],
    }
    expect(hasAddedInternalTestSKU(keepOnly, { allowNewInternalTestSKU: true })).toBe(false)
  })
})
