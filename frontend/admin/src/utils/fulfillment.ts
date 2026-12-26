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
 * 充值商品允许的套餐编码，与后端 gptcontract.SupportedSKUCodes 一一对应。
 * 顺序即后台建品时建议的填写顺序；前缀 PLUS-/PRO5-/PRO20-/PRO50- 与之一一绑定。
 */
export const RECHARGE_SKU_CODES = ['PLUS', 'PRO5', 'PRO20', 'PRO50'] as const

export type RechargeSKUCode = (typeof RECHARGE_SKU_CODES)[number]

const normalizeType = (type?: string) => String(type ?? '').trim().toLowerCase()

/** 该交付类型的商品是否使用卡密库存（自动发货 / 充值内部卡）。 */
export const usesCardSecretStock = (type?: string): boolean =>
  (CARD_SECRET_FULFILLMENT_TYPES as readonly string[]).includes(normalizeType(type))

/** 该交付类型的商品是否使用充值内部卡（保留前缀、加密落库、不进普通导出）。 */
export const usesRechargeCardSecrets = (type?: string): boolean =>
  normalizeType(type) === RECHARGE_FULFILLMENT_TYPE

/**
 * 归一化套餐编码：去空白、转大写后必须命中四个套餐编码之一，否则返回空串。
 * 与后端 NormalizeSKUCode 同语义，供后台建品表单先行拦截，避免提交后才 400。
 */
export const normalizeRechargeSKUCode = (raw?: string): string => {
  const code = String(raw ?? '').trim().toUpperCase()
  return (RECHARGE_SKU_CODES as readonly string[]).includes(code) ? code : ''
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
