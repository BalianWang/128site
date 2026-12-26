import { describe, expect, it } from 'vitest'
import {
  canReverseReceipt,
  hasReceiptEvidenceConflict,
  requeryOutcomeLabelKey,
  isRechargeAdminTabVisible,
  permissionKeys,
  rechargeEntryPermissions,
  resolveRechargeAdminTab,
  validateReversalAmount,
} from './gptRecharge'

describe('gptRecharge 权限键（缺陷 29：内部卡只读库存汇总）', () => {
  it('库存汇总权限键必须与后端 Casbin object 完全一致', () => {
    // 后端 internal/authz/bootstrap.go 运营角色种子：/admin/gpt-recharge/inventory + GET。
    expect(permissionKeys.inventoryRead).toBe('GET:/admin/gpt-recharge/inventory')
  })

  it('全部权限键都是 METHOD:/admin/gpt-recharge/... 形式，避免拼错路径导致入口恒隐藏', () => {
    Object.values(permissionKeys).forEach((key) => {
      expect(key).toMatch(/^(GET|POST|PUT|PATCH|DELETE):\/admin\/gpt-recharge\//)
    })
  })
})
describe('gptRecharge 冲正登记（缺陷 N07：扣回金额与重放核对）', () => {
  it('已归属款也给冲正入口，本地退款在途与已冲正不再给', () => {
    expect(canReverseReceipt({ disposition: 'attributed' })).toBe(true)
    expect(canReverseReceipt({ disposition: 'exception' })).toBe(true)
    expect(canReverseReceipt({ disposition: 'attributed', refund_request_no: 'RGP-REF-1' })).toBe(false)
    expect(canReverseReceipt({ disposition: 'reversed' })).toBe(false)
    expect(canReverseReceipt({ disposition: 'partial_reversed' })).toBe(false)
    expect(canReverseReceipt({ disposition: 'refunded' })).toBe(false)
    expect(canReverseReceipt(null)).toBe(false)
  })

  it('扣回金额必须为正的定点两位小数且不超过原实收', () => {
    expect(validateReversalAmount({ amount: '20', original: '100' })).toEqual({
      ok: true,
      invalid: [],
      full: false,
    })
    expect(validateReversalAmount({ amount: '100', original: '100' }).full).toBe(true)
    expect(validateReversalAmount({ amount: '20.5', original: '100' }).ok).toBe(true)
    expect(validateReversalAmount({ amount: '0', original: '100' }).ok).toBe(false)
    expect(validateReversalAmount({ amount: '-1', original: '100' }).ok).toBe(false)
    expect(validateReversalAmount({ amount: '100.01', original: '100' }).ok).toBe(false)
    expect(validateReversalAmount({ amount: '1.234', original: '100' }).ok).toBe(false)
    expect(validateReversalAmount({ amount: '', original: '100' }).ok).toBe(false)
  })
})

describe('充值后台入口与视图裁剪（缺陷 N21：运营库存入口）', () => {
  // 后端 internal/authz/bootstrap.go 运营角色种子：只有 /admin/gpt-recharge/inventory GET。
  const operationsOnly = (key: string) => key === permissionKeys.inventoryRead
  const superAdmin = () => true

  it('入口按"订单查询或库存只读任一"放行，且不额外要求订单权限', () => {
    expect([...rechargeEntryPermissions]).toEqual([permissionKeys.ordersRead, permissionKeys.inventoryRead])
    expect(rechargeEntryPermissions.some((key) => operationsOnly(key))).toBe(true)
  })

  it('只有库存只读权限的运营直接落在库存视图，且订单/收款行 tab 不展示', () => {
    expect(resolveRechargeAdminTab(operationsOnly)).toBe('inventory')
    expect(isRechargeAdminTabVisible('orders', operationsOnly)).toBe(false)
    expect(isRechargeAdminTabVisible('receipts', operationsOnly)).toBe(false)
    expect(isRechargeAdminTabVisible('inventory', operationsOnly)).toBe(true)
  })

  it('三个视图权限全无时返回 null，交由页面兜底而不是落空 tab', () => {
    expect(resolveRechargeAdminTab(() => false)).toBeNull()
  })

  it('有订单查询权限的岗位仍按订单 → 收款行 → 库存的顺序落位', () => {
    expect(resolveRechargeAdminTab(superAdmin)).toBe('orders')
    const receiptsOnly = (key: string) => key === permissionKeys.receiptsRead || key === permissionKeys.inventoryRead
    expect(resolveRechargeAdminTab(receiptsOnly)).toBe('receipts')
  })
})

describe('gptRecharge 证据冲突标记（缺陷 1A）', () => {
  it('审计原因带 evidence_conflict 的待核行必须被识别为冲突待核', () => {
    // 标记是持久裁决状态（后端落在 audit_reason 因果链里），不是一次调用的错误。
    expect(hasReceiptEvidenceConflict({ disposition: 'pending_evidence', audit_reason: 'unexpected_trade_status -> evidence_conflict' })).toBe(true)
    expect(hasReceiptEvidenceConflict({ disposition: 'pending_evidence', audit_reason: 'evidence_conflict' })).toBe(true)
  })

  it('普通待核 / 已归属 / 异常款不得被误标为冲突', () => {
    expect(hasReceiptEvidenceConflict({ disposition: 'pending_evidence', audit_reason: 'unmatched' })).toBe(false)
    expect(hasReceiptEvidenceConflict({ disposition: 'attributed', audit_reason: '' })).toBe(false)
    expect(hasReceiptEvidenceConflict({ disposition: 'exception', audit_reason: 'ip_evidence_absent' })).toBe(false)
    expect(hasReceiptEvidenceConflict(null)).toBe(false)
  })

  it('冲突行不给任何自动核销入口（仍按 attributed/exception 白名单判定）', () => {
    const conflicted = { disposition: 'pending_evidence', audit_reason: 'evidence_conflict' }
    expect(canReverseReceipt(conflicted)).toBe(false)
  })
})

describe('gptRecharge 补查结论标签（缺陷 5 / S04）', () => {
  it('三种结论各有独立文案键，不能糊成一个"查过了"', () => {
    const keys = new Set([
      requeryOutcomeLabelKey('not_found'),
      requeryOutcomeLabelKey('conflict'),
      requeryOutcomeLabelKey('upstream_succeeded'),
    ])
    expect(keys.size).toBe(3)
    expect(requeryOutcomeLabelKey('upstream_succeeded')).toBe('admin.gptRecharge.requery.upstreamSucceeded')
  })

  it('其它上游状态与非补查值回落到中性文案', () => {
    expect(requeryOutcomeLabelKey('upstream_status')).toBe('admin.gptRecharge.requery.upstreamStatus')
    expect(requeryOutcomeLabelKey(undefined)).toBe('admin.gptRecharge.requery.upstreamStatus')
  })
})
