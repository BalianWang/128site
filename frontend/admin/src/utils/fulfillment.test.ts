import { describe, expect, it } from 'vitest'
import {
  CARD_SECRET_FULFILLMENT_TYPES,
  FULFILLMENT_TYPE_VALUES,
  INTERNAL_TEST_SKU_CODE,
  RECHARGE_FULFILLMENT_TYPE,
  RECHARGE_SKU_CODES,
  SKUValidationError,
  backfillOriginalSkuCodes,
  fulfillmentTypeLabel,
  hasInternalTestSKU,
  normalizeRechargeSKUCode,
  normalizeSKUsForSubmit,
  fulfillmentStatusLabel,
  isValidAffiliateRate,
  parseOptionalRate,
  toSafeStockTotal,
  usesCardSecretStock,
  usesRechargeCardSecrets,
  type NormalizedSKUForm,
  type NormalizedSKUFormItem,
  type NormalizedSKUPayload,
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

  it('二次确认只看最终 payload：新增行与保留的既有 MOCK001 都算，真实档改码已在序列化阶段拒绝', () => {
    const payloadWithNew: NormalizedSKUPayload[] = [
      {
        id: 11,
        sku_code: 'PLUS',
        spec_values: {},
        price_amount: 199,
        cost_price_amount: 100,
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
    ]
    // 新增 MOCK001：需要二次确认。
    expect(hasInternalTestSKU(payloadWithNew)).toBe(true)

    const payloadWithRetained: NormalizedSKUPayload[] = [
      {
        id: 12,
        sku_code: 'MOCK001',
        spec_values: {},
        price_amount: 0.01,
        cost_price_amount: 0.01,
        manual_stock_total: 0,
        affiliate_rate_percent: null,
        is_active: true,
        sort_order: 0,
      },
    ]
    // 保留的既有 MOCK001（即使本次只改了其它档价格）同样需要二次确认。
    expect(hasInternalTestSKU(payloadWithRetained)).toBe(true)

    expect(hasInternalTestSKU([])).toBe(false)
    expect(hasInternalTestSKU(undefined)).toBe(false)
    expect(
      hasInternalTestSKU([
        {
          id: 11,
          sku_code: 'PLUS',
          spec_values: {},
          price_amount: 199,
          cost_price_amount: 100,
          manual_stock_total: 0,
          affiliate_rate_percent: null,
          is_active: true,
          sort_order: 0,
        },
      ])
    ).toBe(false)
  })
})

describe('fulfillment 表单归一的其余校验与序列化分支', () => {
  const rechargeForm = (skus: NormalizedSKUFormItem[]): NormalizedSKUForm => ({
    fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
    skus,
  })

  it('空 SKU 列表直接返回，不触发“至少一个启用 SKU”错误', () => {
    expect(normalizeSKUsForSubmit({ fulfillment_type: RECHARGE_FULFILLMENT_TYPE, skus: [] })).toEqual([])
  })

  it('空编码、不支持编码和重复编码都带行号或编码参数', () => {
    expectSkuErrorCode(
      () => normalizeSKUsForSubmit(rechargeForm([mockSkuRow({ sku_code: '   ' })])),
      'skuCodeRequired',
    )
    expectSkuErrorCode(
      () => normalizeSKUsForSubmit(rechargeForm([mockSkuRow({ sku_code: 'PRO9' })])),
      'skuCodeUnsupported',
    )
    expectSkuErrorCode(
      () =>
        normalizeSKUsForSubmit(
          rechargeForm([
            mockSkuRow({ id: 11, sku_code: 'PLUS' }),
            mockSkuRow({ id: 12, sku_code: ' plus' }),
          ]),
        ),
      'skuCodeDuplicate',
    )
  })

  it('价格为 0、负数、非有限数字时均拒绝', () => {
    for (const invalidPrice of [0, -1, Number.NaN, Number.POSITIVE_INFINITY]) {
      expectSkuErrorCode(
        () =>
          normalizeSKUsForSubmit(
            rechargeForm([mockSkuRow({ price_amount: invalidPrice })],
          )),
        'skuPriceInvalid',
      )
    }
  })

  it('返利越界拒绝；无法解析为数字的返利按继承空值处理', () => {
    expectSkuErrorCode(
      () =>
        normalizeSKUsForSubmit(
          rechargeForm([mockSkuRow({ affiliate_rate_percent: 101 })]),
        ),
      'skuAffiliateRateInvalid',
    )
    expectSkuErrorCode(
      () =>
        normalizeSKUsForSubmit(
          rechargeForm([mockSkuRow({ affiliate_rate_percent: -0.01 })]),
        ),
      'skuAffiliateRateInvalid',
    )

    const result = normalizeSKUsForSubmit(
      rechargeForm([
        mockSkuRow({
          affiliate_rate_percent: 'not-a-number' as unknown as number,
        }),
      ]),
    )
    expect(result[0]?.affiliate_rate_percent).toBeNull()
  })

  it('所有 SKU 停用时报错', () => {
    expectSkuErrorCode(
      () =>
        normalizeSKUsForSubmit(
          rechargeForm([mockSkuRow({ is_active: false })]),
        ),
      'skuNeedActive',
    )
  })

  it('手工库存未变化时省略库存字段，变化或新增时提交归一化后的库存', () => {
    const unchanged = normalizeSKUsForSubmit({
      fulfillment_type: 'manual',
      skus: [
        mockSkuRow({
          id: 11,
          manual_stock_total: 5,
          original_manual_stock_total: 5,
        }),
      ],
    })
    expect(unchanged[0]?.manual_stock_total).toBeUndefined()

    const changed = normalizeSKUsForSubmit({
      fulfillment_type: 'manual',
      skus: [
        mockSkuRow({
          id: 11,
          manual_stock_total: 6,
          original_manual_stock_total: 5,
        }),
      ],
    })
    expect(changed[0]?.manual_stock_total).toBe(6)

    const newManualRow = normalizeSKUsForSubmit({
      fulfillment_type: 'manual',
      skus: [mockSkuRow({ id: 0, manual_stock_total: -2, original_manual_stock_total: 0 })],
    })
    expect(newManualRow[0]?.manual_stock_total).toBe(0)

    const rechargeRow = normalizeSKUsForSubmit(
      rechargeForm([
        mockSkuRow({
          manual_stock_total: -1,
          original_manual_stock_total: -1,
        }),
      ]),
    )
    expect(rechargeRow[0]?.manual_stock_total).toBe(0)
  })

  it('规格值忽略空值和非对象，并把数字等原始值转成字符串', () => {
    const result = normalizeSKUsForSubmit(
      rechargeForm([
        mockSkuRow({
          spec_values: {
            'zh-CN': '  标准版  ',
            'zh-TW': '   ',
            en: 12 as unknown as string,
          },
        }),
      ]),
    )
    expect(result[0]?.spec_values).toEqual({ 'zh-CN': '标准版', en: '12' })

    const nonObject = normalizeSKUsForSubmit(
      rechargeForm([mockSkuRow({ spec_values: '标准版' as unknown as Record<string, string> })]),
    )
    expect(nonObject[0]?.spec_values).toEqual({})
  })

  it('成本、排序等非有限数值回退为 0；有效排序和成本保留', () => {
    const result = normalizeSKUsForSubmit(
      rechargeForm([
        mockSkuRow({
          cost_price_amount: Number.NaN,
          sort_order: 'bad' as unknown as number,
        }),
      ]),
    )
    expect(result[0]?.cost_price_amount).toBe(0)
    expect(result[0]?.sort_order).toBe(0)

    const valid = normalizeSKUsForSubmit(
      rechargeForm([mockSkuRow({ cost_price_amount: 12.5, sort_order: 4 })]),
    )
    expect(valid[0]).toMatchObject({ cost_price_amount: 12.5, sort_order: 4 })
  })

  it('库存安全整数归一覆盖无限库存、小数、负数和非数字', () => {
    expect(toSafeStockTotal(-1)).toBe(-1)
    expect(toSafeStockTotal(-1.9)).toBe(0)
    expect(toSafeStockTotal(2.9)).toBe(2)
    expect(toSafeStockTotal('bad')).toBe(0)
    expect(toSafeStockTotal(Number.POSITIVE_INFINITY)).toBe(0)
  })

  it('返利比例解析与合法区间判定覆盖空值、数字和越界值', () => {
    expect(parseOptionalRate(null)).toBe('')
    expect(parseOptionalRate(undefined)).toBe('')
    expect(parseOptionalRate('')).toBe('')
    expect(parseOptionalRate(' 12 ')).toBe(12)
    expect(parseOptionalRate('bad')).toBe('')
    expect(isValidAffiliateRate(0)).toBe(true)
    expect(isValidAffiliateRate(100)).toBe(true)
    expect(isValidAffiliateRate(-0.01)).toBe(false)
    expect(isValidAffiliateRate(100.01)).toBe(false)
    expect(isValidAffiliateRate(Number.NaN)).toBe(false)
  })

  it('交付状态文案按 scope 取 key；缺失状态回退为短横线，未知状态原样返回', () => {
    expect(fulfillmentStatusLabel(t, '')).toBe('-')
    expect(fulfillmentStatusLabel(t, 'pending')).toBe('T:orderDetail.fulfillmentStatuses.pending')
    expect(fulfillmentStatusLabel(t, 'delivered')).toBe('T:orderDetail.fulfillmentStatuses.delivered')
    expect(fulfillmentStatusLabel(t, 'pending', 'admin.orders')).toBe(
      'T:admin.orders.fulfillmentStatuses.pending',
    )
    expect(fulfillmentStatusLabel(t, 'custom-status')).toBe('custom-status')
  })
})

describe('backfillOriginalSkuCodes 恢复旧草稿（Task 13 fix round 1）', () => {
  it('旧格式草稿中 id 行被改成 MOCK001 且缺 original_sku_code 时，按已加载 SKU id 回填真实原码，随后按真实档改码拒绝', () => {
    const loadedSkus = [
      { id: 11, sku_code: 'PLUS' },
      { id: 12, sku_code: 'MOCK001' },
    ]
    // 模拟 feature 上线前持久化的草稿：有 id、当前编码已被改成 MOCK001、没有原始码字段。
    const legacyDraftRow = mockSkuRow({
      id: 11,
      sku_code: 'MOCK001',
      price_amount: 199,
    })
    delete (legacyDraftRow as { original_sku_code?: string }).original_sku_code

    const backfilled = backfillOriginalSkuCodes([legacyDraftRow], loadedSkus)
    expect(backfilled[0]?.original_sku_code).toBe('PLUS')

    const form: NormalizedSKUForm = {
      fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      skus: backfilled,
    }
    expectSkuErrorCode(
      () => normalizeSKUsForSubmit(form, { allowNewInternalTestSKU: true }),
      'skuInternalTestRecodeRejected'
    )
  })

  it('草稿已带 original_sku_code 时不被服务端快照覆盖（保留编辑期间的原始判定）', () => {
    const draft = [
      mockSkuRow({
        id: 11,
        sku_code: 'PRO5',
        original_sku_code: 'PLUS',
      }),
    ]
    const loaded = [{ id: 11, sku_code: 'PLUS' }]

    const [row] = backfillOriginalSkuCodes(draft, loaded)
    expect(row?.original_sku_code).toBe('PLUS')

    // 若草稿记录的是另一真实档（例如服务端快照滞后），也以草稿自身为准。
    const draftOther = [
      mockSkuRow({ id: 11, sku_code: 'MOCK001', original_sku_code: 'PRO5' }),
    ]
    expect(backfillOriginalSkuCodes(draftOther, loaded)[0]?.original_sku_code).toBe('PRO5')
  })

  it('新增行（id<=0）始终为空串；服务端已不存在的 id 无法映射时清空原始码', () => {
    const draft = [
      mockSkuRow({ id: 0, sku_code: 'MOCK001', original_sku_code: 'PLUS' }),
      mockSkuRow({ id: 999, sku_code: 'MOCK001', original_sku_code: '' }),
    ]
    const loaded = [{ id: 11, sku_code: 'PLUS' }]

    const [newRow, orphanRow] = backfillOriginalSkuCodes(draft, loaded)
    expect(newRow?.original_sku_code).toBe('')
    expect(orphanRow?.original_sku_code).toBe('')
  })
})
