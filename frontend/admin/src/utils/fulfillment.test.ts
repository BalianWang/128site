import { describe, expect, it } from 'vitest'
import {
  CARD_SECRET_FULFILLMENT_TYPES,
  FULFILLMENT_TYPE_VALUES,
  RECHARGE_FULFILLMENT_TYPE,
  RECHARGE_SKU_CODES,
  fulfillmentTypeLabel,
  normalizeRechargeSKUCode,
  usesCardSecretStock,
  usesRechargeCardSecrets,
} from './fulfillment'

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
})
