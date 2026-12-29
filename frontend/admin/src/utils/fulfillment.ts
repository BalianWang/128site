import type { TranslateFn } from './status'

export type FulfillmentLabelScope = 'orderDetail' | 'admin.orders'

/** 后台商品可选的交付类型，顺序即下拉框展示顺序。 */
export const FULFILLMENT_TYPE_VALUES = ['manual', 'auto', 'gpt_recharge'] as const

export type FulfillmentTypeValue = (typeof FULFILLMENT_TYPE_VALUES)[number]

/**
 * 会从卡密库存取货的交付类型：自动发货与充值内部卡。
 * 普通人工交付、上游对接商品不参与卡密导入与库存查看（缺陷 29）。
 */
export const CARD_SECRET_FULFILLMENT_TYPES = ['auto', 'gpt_recharge'] as const

/** 充值内部卡的商品用途值，与后端 constants.FulfillmentTypeGPTRecharge 一致。 */
export const RECHARGE_FULFILLMENT_TYPE = 'gpt_recharge'

/**
 * 充值商品面向真实在售套餐的四档编码，与卡密前缀一一绑定；顺序即后台建品时建议的填写顺序。
 *
 * 内部测试码 MOCK001 不属于真实套餐，刻意不放进本列表（不进入建品建议/下拉候选）；
 * 它的提交准入（仅编辑已有充值商品时新增/保留、禁止真实档改码）由
 * normalizeSKUsForSubmit 与 hasAddedInternalTestSKU 单独控制。
 * 与后端 gptcontract 的真实档白名单对应；后端 TestSKUCode 为 MOCK001。
 */
export const RECHARGE_SKU_CODES = ['PLUS', 'PRO5', 'PRO20', 'PRO50'] as const

export type RechargeSKUCode = (typeof RECHARGE_SKU_CODES)[number]

/** 内部测试套餐编码（与后端 gptcontract.TestSKUCode 一致），固定大写。 */
export const INTERNAL_TEST_SKU_CODE = 'MOCK001'

const normalizeType = (type?: string) => String(type ?? '').trim().toLowerCase()

/** 该交付类型的商品是否使用卡密库存（自动发货 / 充值内部卡）。 */
export const usesCardSecretStock = (type?: string): boolean =>
  (CARD_SECRET_FULFILLMENT_TYPES as readonly string[]).includes(normalizeType(type))

/** 该交付类型的商品是否使用充值内部卡（保留前缀、加密落库、不进普通导出）。 */
export const usesRechargeCardSecrets = (type?: string): boolean =>
  normalizeType(type) === RECHARGE_FULFILLMENT_TYPE

/**
 * 归一化套餐编码：去空白、转大写。命中四档真实套餐或内部测试码 MOCK001 时返回编码，
 * 否则返回空串。
 *
 * 注意：接受 MOCK001 只代表编码格式合法；新建充值商品、把真实档改码为 MOCK001 等
 * 业务限制仍在 {@link normalizeSKUsForSubmit} 中按 allowNewInternalTestSKU 拦截，
 * 且 MOCK001 不会出现在 RECHARGE_SKU_CODES 的建品建议中。
 */
export const normalizeRechargeSKUCode = (raw?: string): string => {
  const code = String(raw ?? '').trim().toUpperCase()
  if ((RECHARGE_SKU_CODES as readonly string[]).includes(code)) {
    return code
  }
  return code === INTERNAL_TEST_SKU_CODE ? code : ''
}

/* -------------------------------------------------------------------------- */
/* 后台商品 SKU 表单序列化（Task 13）                                          */
/* -------------------------------------------------------------------------- */

/** 表单中的单个 SKU 行；字段与 ProductEditModal 的 SKUFormItem 结构兼容。 */
export interface NormalizedSKUFormItem {
  id?: number
  sku_code: string
  /** 加载时持久化的原始编码（不做 trim/大写归一）；用于区分新增、保留与真实档改码。 */
  original_sku_code?: string
  spec_values?: Record<string, string>
  price_amount?: number
  cost_price_amount?: number
  manual_stock_total?: number
  original_manual_stock_total?: number | null
  affiliate_rate_percent?: number | '' | null
  is_active?: boolean
  sort_order?: number
}

export interface NormalizedSKUForm {
  fulfillment_type?: string
  skus?: NormalizedSKUFormItem[]
}

export interface NormalizeSKUsOptions {
  /**
   * 是否允许“新增”内部测试码 MOCK001。仅当编辑已存在的 gpt_recharge 商品时为 true
   * （组件传入 isEdit && fulfillment_type === 'gpt_recharge'）；新建商品为 false。
   * 已经存在的 MOCK001 行属于“保留”，不受该开关限制。
   */
  allowNewInternalTestSKU?: boolean
}

/** 提交给后台的 SKU payload；字段顺序与历史实现保持一致。 */
export interface NormalizedSKUPayload {
  id?: number
  sku_code: string
  spec_values: Record<string, string>
  price_amount: number
  cost_price_amount: number
  manual_stock_total?: number
  affiliate_rate_percent: number | null
  is_active: boolean
  sort_order: number
}

export type SKUValidationErrorCode =
  | 'skuCodeRequired'
  | 'skuCodeUnsupported'
  | 'skuCodeDuplicate'
  | 'skuPriceInvalid'
  | 'skuAffiliateRateInvalid'
  | 'skuNeedActive'
  | 'skuInternalTestNotAllowed'
  | 'skuInternalTestRecodeRejected'

/** 序列化校验失败：code 对应 admin.products.errors 下的 i18n key，params 为插值参数。 */
export class SKUValidationError extends Error {
  readonly code: SKUValidationErrorCode
  readonly params?: Record<string, unknown>

  constructor(code: SKUValidationErrorCode, message: string, params?: Record<string, unknown>) {
    super(message)
    this.name = 'SKUValidationError'
    this.code = code
    this.params = params
  }
}

export const toSafeStockTotal = (value: unknown): number => {
  const num = Number(value)
  if (!Number.isFinite(num)) return 0
  const integer = Math.floor(num)
  if (integer === -1) return -1
  return Math.max(integer, 0)
}

const normalizeSpecValues = (value: unknown): Record<string, string> => {
  const result: Record<string, string> = {}
  if (!value || typeof value !== 'object') {
    return result
  }
  for (const [key, raw] of Object.entries(value as Record<string, unknown>)) {
    const text = String(raw ?? '').trim()
    if (text) {
      result[key] = text
    }
  }
  return result
}

/** 返利比例：null/undefined/空串视为继承（''），其余转有限数字。 */
export const parseOptionalRate = (raw: unknown): number | '' => {
  if (raw === null || raw === undefined || raw === '') return ''
  const value = Number(raw)
  return Number.isFinite(value) ? value : ''
}

export const isValidAffiliateRate = (value: number): boolean =>
  Number.isFinite(value) && value >= 0 && value <= 100

/**
 * 编辑充值商品时，是否存在本次“新填写”的 MOCK001 行，需要在保存前二次确认。
 *
 * - 既有 MOCK001（加载时 original_sku_code 也是 MOCK001）属于保留，不重复弹确认；
 * - 真实档（PLUS/PRO5/PRO20/PRO50）改码为 MOCK001 属于硬拒绝，也不进入新增确认；
 * - 仅全新行（original 为空或非已知编码）的 MOCK001 才需要确认。
 *
 * 非充值商品不套用充值白名单，因此不返回 true；allowNewInternalTestSKU 为 false
 * （新建商品）时同样不弹“可新增”确认。
 */
export const hasAddedInternalTestSKU = (
  form: NormalizedSKUForm,
  options: NormalizeSKUsOptions = {},
): boolean => {
  if (!options.allowNewInternalTestSKU) return false
  if (form.fulfillment_type !== RECHARGE_FULFILLMENT_TYPE) return false

  return (Array.isArray(form.skus) ? form.skus : []).some((item) => {
    if (normalizeRechargeSKUCode(item.sku_code) !== INTERNAL_TEST_SKU_CODE) {
      return false
    }
    const originalCode = normalizeRechargeSKUCode(item.original_sku_code)
    return (
      originalCode !== INTERNAL_TEST_SKU_CODE &&
      !(RECHARGE_SKU_CODES as readonly string[]).includes(originalCode)
    )
  })
}

/**
 * 把表单 SKU 行重建为更新/创建接口的 payload。
 *
 * 完整保留所有未修改既有行（含其 id、规格、成本、返利、排序、启用状态等），
 * 手工库存未变化时提交 undefined（JSON 序列化后缺省），由后端保留在途预占后的实时库存；
 * 充值商品不使用手工库存，固定提交 0（与历史行为一致）。
 *
 * MOCK001 准入：
 * - 新建充值商品（allowNewInternalTestSKU=false 且非既有 MOCK 行）拒绝；
 * - 真实四档改码为 MOCK001 始终拒绝（即使允许新增）；
 * - 编辑已有充值商品时，全新 MOCK001 行由调用方在保存前完成二次确认，
 *   本函数只负责最终序列化与上述硬校验。
 */
export const normalizeSKUsForSubmit = (
  form: NormalizedSKUForm,
  options: NormalizeSKUsOptions = {},
): NormalizedSKUPayload[] => {
  const rows = Array.isArray(form.skus) ? form.skus : []
  if (!rows.length) {
    return []
  }

  const seenCode = new Set<string>()
  const normalized = rows.map((item, index) => {
    const rawSkuCode = String(item.sku_code ?? '').trim()
    if (!rawSkuCode) {
      throw new SKUValidationError(
        'skuCodeRequired',
        `第 ${index + 1} 个 SKU 编码不能为空`,
        { index: index + 1 },
      )
    }

    const isRecharge = form.fulfillment_type === RECHARGE_FULFILLMENT_TYPE
    const skuCode = isRecharge ? normalizeRechargeSKUCode(rawSkuCode) : rawSkuCode
    if (!skuCode) {
      throw new SKUValidationError(
        'skuCodeUnsupported',
        `充值内部卡的套餐编码只支持 PLUS/PRO5/PRO20/PRO50，当前为 ${rawSkuCode}`,
        { code: rawSkuCode },
      )
    }

    if (isRecharge && skuCode === INTERNAL_TEST_SKU_CODE) {
      const originalCode = normalizeRechargeSKUCode(item.original_sku_code)
      const isRealTierRecode = (RECHARGE_SKU_CODES as readonly string[]).includes(originalCode)
      if (isRealTierRecode) {
        throw new SKUValidationError(
          'skuInternalTestRecodeRejected',
          `不能把已有真实套餐编码 ${originalCode} 改为内部测试编码 ${INTERNAL_TEST_SKU_CODE}`,
          { code: originalCode },
        )
      }

      const isExistingInternalTestSKU = originalCode === INTERNAL_TEST_SKU_CODE
      if (!isExistingInternalTestSKU && !options.allowNewInternalTestSKU) {
        throw new SKUValidationError(
          'skuInternalTestNotAllowed',
          `新建充值商品不能包含内部测试编码 ${INTERNAL_TEST_SKU_CODE}；仅在编辑已有充值商品时可保留或新增`,
        )
      }
    }

    const codeKey = skuCode.toLowerCase()
    if (seenCode.has(codeKey)) {
      throw new SKUValidationError(
        'skuCodeDuplicate',
        `SKU 编码重复：${skuCode}`,
        { code: skuCode },
      )
    }
    seenCode.add(codeKey)

    const priceAmount = Number(item.price_amount)
    if (!Number.isFinite(priceAmount) || priceAmount <= 0) {
      throw new SKUValidationError(
        'skuPriceInvalid',
        `第 ${index + 1} 个 SKU 价格必须大于 0`,
        { index: index + 1 },
      )
    }

    const isActive = Boolean(item.is_active)
    const manualStockTotal =
      form.fulfillment_type === 'manual' ? toSafeStockTotal(item.manual_stock_total) : 0
    const stockUnchanged =
      Number(item.id) > 0 &&
      form.fulfillment_type === 'manual' &&
      manualStockTotal === item.original_manual_stock_total
    const specValues = normalizeSpecValues(item.spec_values)
    const skuAffiliateRate = parseOptionalRate(item.affiliate_rate_percent)
    if (skuAffiliateRate !== '' && !isValidAffiliateRate(skuAffiliateRate)) {
      throw new SKUValidationError(
        'skuAffiliateRateInvalid',
        `第 ${index + 1} 个 SKU 的返利比例必须在 0-100 之间`,
        { index: index + 1 },
      )
    }

    return {
      id: Number(item.id) > 0 ? Number(item.id) : undefined,
      sku_code: skuCode,
      spec_values: specValues,
      price_amount: priceAmount,
      cost_price_amount: Number(item.cost_price_amount) || 0,
      manual_stock_total: stockUnchanged ? undefined : manualStockTotal,
      affiliate_rate_percent: skuAffiliateRate === '' ? null : skuAffiliateRate,
      is_active: isActive,
      sort_order: Number(item.sort_order) || 0,
    }
  })

  if (!normalized.some((item) => item.is_active)) {
    throw new SKUValidationError('skuNeedActive', '至少需要启用一个 SKU')
  }
  return normalized
}

export const fulfillmentTypeLabel = (t: TranslateFn, type?: string, scope: FulfillmentLabelScope = 'orderDetail') => {
  if (!type) return '-'
  const baseKey = `${scope}.fulfillmentTypes`
  const map: Record<string, string> = {
    manual: t(`${baseKey}.manual`),
    auto: t(`${baseKey}.auto`),
    [RECHARGE_FULFILLMENT_TYPE]: t(`${baseKey}.gptRecharge`),
  }
  return map[normalizeType(type)] || type
}

export const fulfillmentStatusLabel = (
  t: TranslateFn,
  status?: string,
  scope: FulfillmentLabelScope = 'orderDetail'
) => {
  if (!status) return '-'
  const baseKey = `${scope}.fulfillmentStatuses`
  const map: Record<string, string> = {
    pending: t(`${baseKey}.pending`),
    delivered: t(`${baseKey}.delivered`),
  }
  return map[status] || status
}
