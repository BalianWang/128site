// 充值后台（gpt_recharge）权限、状态与资格判定纯函数。
//
// 状态值与收款行处置口径以设计文档 §5/§6 及 gptrecharge 领域模型为准；
// 后端 T13 并行实现，前端只做调用前的本地门禁，最终资格以后端复核为准。

/** 任务状态（对应 gptrecharge/domain/state.go）。 */
export const TASK_STATUSES = [
  'pending_payment',
  'awaiting_auth',
  'queued',
  'submitting',
  'processing',
  'verification',
  'manual_review',
  'refund_pending',
  'succeeded',
  'closed',
] as const

/** 收款行归属处置：attributed 已归属有效实收；exception 可信但未履约 / 异常款。 */
export const RECEIPT_DISPOSITIONS = ['attributed', 'exception'] as const

/** 收款行退款处置终态。 */
export const REFUND_DISPOSITIONS = ['refunded', 'reversed', 'refund_cancelled'] as const

/** 后台动作对应的 Casbin 权限键（METHOD:/admin/gpt-recharge/...）。 */
export const permissionKeys = {
  ordersRead: 'GET:/admin/gpt-recharge/orders',
  orderRead: 'GET:/admin/gpt-recharge/orders/:id',
  contactReveal: 'POST:/admin/gpt-recharge/orders/:id/contact',
  sessionReveal: 'POST:/admin/gpt-recharge/orders/:id/reveal-session',
  orderQuery: 'POST:/admin/gpt-recharge/orders/:id/query',
  orderReview: 'POST:/admin/gpt-recharge/orders/:id/review',
  refundDecision: 'POST:/admin/gpt-recharge/orders/:id/refund-decision',
  receiptsRead: 'GET:/admin/gpt-recharge/receipts',
  /** 内部卡只读库存汇总（只有计数，无码体与导出）。 */
  inventoryRead: 'GET:/admin/gpt-recharge/inventory',
  refundBegin: 'POST:/admin/gpt-recharge/receipts/:id/begin-refund',
  refundConfirm: 'POST:/admin/gpt-recharge/receipts/:id/confirm-refund',
  reversal: 'POST:/admin/gpt-recharge/receipts/:id/reversal',
  resolveUnpaid: 'POST:/admin/gpt-recharge/receipts/:id/resolve-unpaid-refund',
} as const

/**
 * 充值后台入口权限：订单查询或库存只读任一即可进入。
 * 运营角色只持库存只读权限（后端 authz 种子），入口不能只认订单查询，
 * 否则运营看不到菜单、进不了库存视图（缺陷 N21）。
 */
export const rechargeEntryPermissions = [permissionKeys.ordersRead, permissionKeys.inventoryRead] as const

export type RechargeAdminTab = 'orders' | 'receipts' | 'inventory'

/**
 * 进页落在哪个 tab：优先订单列表，其次收款行，最后库存只读。
 * 三个视图权限全无时返回 `null`——该账号本应被路由守卫拦在门外，
 * 返回 null 让页面能明确处置（跳 /forbidden），而不是落在一个空 tab 上。
 */
export function resolveRechargeAdminTab(has: (key: string) => boolean): RechargeAdminTab | null {
  if (has(permissionKeys.ordersRead)) return 'orders'
  if (has(permissionKeys.receiptsRead)) return 'receipts'
  if (has(permissionKeys.inventoryRead)) return 'inventory'
  return null
}

/** tab 是否对该岗位可见：与后端权限键一一对应，隐藏只为减少无意义的 403。 */
export function isRechargeAdminTabVisible(tab: RechargeAdminTab, has: (key: string) => boolean): boolean {
  if (tab === 'orders') return has(permissionKeys.ordersRead)
  if (tab === 'receipts') return has(permissionKeys.receiptsRead)
  return has(permissionKeys.inventoryRead)
}

/**
 * 资金 / 审核动作的本地门禁：任务冻结时一律不放行；权限键需精确命中。
 * 后端会对同一动作二次复核，前端隐藏仅用于减少误操作。
 */
export function canReview(action: string, permissions: string[], frozen: boolean): boolean {
  if (frozen) return false
  return permissions.includes(action)
}

/** 退款可受理的任务状态白名单（awaiting_auth / queued / manual_review）。 */
const REFUNDABLE_TASK_STATUSES = ['awaiting_auth', 'queued', 'manual_review']

export function isRefundableTaskStatus(status: string | undefined | null): boolean {
  return REFUNDABLE_TASK_STATUSES.includes(String(status || ''))
}

/** 可落账 / 复核登记证据的在途或人工复核状态。 */
const SETTLE_ELIGIBLE_STATUSES = ['processing', 'verification', 'manual_review']

export function isSettleEligible(status: string | undefined | null): boolean {
  return SETTLE_ELIGIBLE_STATUSES.includes(String(status || ''))
}

/** 审计原因里"证据冲突"标记（与后端 domain.ReceiptAuditReasonEvidenceConflict 同值）。 */
export const RECEIPT_EVIDENCE_CONFLICT = 'evidence_conflict'

/**
 * 该收款行是否被持久标记为"同一交易号证据互相矛盾"（缺陷 1A）。
 * 这类行仍是待核行（未归属、不形成实收），只能人工核实后裁决；后台只做展示，不给任何
 * 自动核销入口——把标记摆出来是为了让人看得见，而不是让 UI 替人做判断。
 */
export function hasReceiptEvidenceConflict(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  return String(receipt.audit_reason || '').includes(RECEIPT_EVIDENCE_CONFLICT)
}

/** 只读补查结论的 i18n 键：未查到 / 结果冲突 / 上游称成功 / 上游其它状态。 */
export function requeryOutcomeLabelKey(outcome: string | null | undefined): string {
  switch (String(outcome || '')) {
    case 'not_found':
      return 'admin.gptRecharge.requery.notFound'
    case 'conflict':
      return 'admin.gptRecharge.requery.conflict'
    case 'upstream_succeeded':
      return 'admin.gptRecharge.requery.upstreamSucceeded'
    default:
      return 'admin.gptRecharge.requery.upstreamStatus'
  }
}

export interface GptReceiptLike {
  disposition?: string | null
  audit_reason?: string | null
  refund_request_no?: string | null
  channel_refund_no?: string | null
  task?: { frozen_reason?: string | null; status?: string | null } | null
}

/** 可发起退款认领：attributed/exception 且尚无在途认领。 */
export function canBeginRefund(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (!RECEIPT_DISPOSITIONS.includes(receipt.disposition as any)) return false
  return !receipt.refund_request_no
}

/** 可凭渠道证据确认退款到账：本地认领仍在途（attributed/exception + 请求号）。 */
export function canConfirmRefund(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (!RECEIPT_DISPOSITIONS.includes(receipt.disposition as any)) return false
  return Boolean(receipt.refund_request_no)
}

/**
 * 真实外部冲正登记入口：已归属款（attributed）同样是"渠道真实扣回"的事实来源，一并给
 * 入口；已退款 / 已冲正的收款行只读，本地退款在途时退款与冲正互斥不给入口。
 * 金额是否可核对、能不能登记最终仍由后端按冲正号与扣回金额复核（缺陷 N07）。
 */
export function canReverseReceipt(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (receipt.refund_request_no) return false
  return RECEIPT_DISPOSITIONS.includes(receipt.disposition as (typeof RECEIPT_DISPOSITIONS)[number])
}

/**
 * 冲正扣回金额本地校验：必须为正的定点两位小数且不超过原实收；等于原实收即全额冲正，
 * 小于原实收即部分冲正（登记后冻结待核，不作本地全退）。后端仍按渠道凭证复核。
 */
export function validateReversalAmount(input: {
  amount: string
  original: string | number | undefined | null
}): { ok: boolean; invalid: string[]; full: boolean } {
  const invalid: string[] = []
  const raw = String(input.amount ?? '').trim()
  const value = Number(raw)
  const original = Number(input.original ?? 0)
  if (!raw || !/^\d+(\.\d{1,2})?$/.test(raw) || !Number.isFinite(value) || value <= 0) {
    invalid.push('amount')
  } else if (Number.isFinite(original) && original > 0 && value > original) {
    invalid.push('amount')
  }
  const full = invalid.length === 0 && Math.abs(value - original) < 1e-9
  return { ok: invalid.length === 0, invalid, full }
}

/**
 * 未决退款解冻入口按**收款行**判断，而不是看任务状态：异常款由独立认领，任务可以
 * 还在 processing/manual_review，甚至因别的收款行问题被冻结。只要这条收款行本身处于
 * 可认领处置且已经有在途请求号，就必须能在这里解冻（缺陷 N15）。
 */
export function canResolveUnpaid(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (!RECEIPT_DISPOSITIONS.includes(receipt.disposition as (typeof RECEIPT_DISPOSITIONS)[number])) {
    return false
  }
  return Boolean(receipt.refund_request_no)
}

/**
 * 可登记退款裁决：已归属收款行且父单任务处于失败冻结（冻结原因非空）。裁决资格最终由
 * 后端按"冻结原因 + 同尝试受控证据"复核；前端门禁只决定是否展示入口，无证 / 其它代次
 * 证据由后端拒绝。
 */
export function canRefundDecision(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (receipt.disposition !== 'attributed') return false
  return Boolean(receipt.task?.frozen_reason)
}

/** 退款裁决登记输入校验：财务必须附独立核实证据引用（操作人由后端从会话身份取）。 */
export interface RefundDecisionInput {
  evidence_ref: string
}

export function validateRefundDecision(input: RefundDecisionInput): { ok: boolean; missing: string[] } {
  const missing: string[] = []
  if (!String(input.evidence_ref || '').trim()) missing.push('evidence_ref')
  return { ok: missing.length === 0, missing }
}

export interface UnpaidResolutionInput {
  channel_terminated: boolean
  termination_ref: string
}

/**
 * 解冻结构化终止证据校验：必须勾选“渠道已终止”且填写非空终止引用。
 * 缺失项返回 missing 列表，前端据此拦截提交，不向后端发出请求。
 */
export function validateUnpaidResolution(input: UnpaidResolutionInput): { ok: boolean; missing: string[] } {
  const missing: string[] = []
  if (!input.channel_terminated) missing.push('channel_terminated')
  if (!String(input.termination_ref || '').trim()) missing.push('termination_ref')
  return { ok: missing.length === 0, missing }
}

/**
 * 将 datetime-local 文本 / 时间字符串解析为 RFC3339（UTC ISO 8601）；
 * 非法或空值返回 null。后端只做格式校验，前端提交前保证合法。
 */
export function toRfc3339(raw: string | undefined | null): string | null {
  const text = String(raw ?? '').trim()
  if (!text) return null
  const date = new Date(text)
  if (Number.isNaN(date.getTime())) return null
  return date.toISOString()
}

export interface RechargeProofInput {
  original_trade_no: string
  amount: string
  currency: string
  verified_at?: string
  evidence_ref: string
}

/** 退款凭证本地校验：必填缺失进 missing；verified_at 填写时必须为合法时间。 */
export function validateRechargeProof(
  input: RechargeProofInput,
): { ok: boolean; missing: string[]; invalid: string[] } {
  const missing: string[] = []
  const invalid: string[] = []
  if (!input.original_trade_no.trim()) missing.push('original_trade_no')
  if (!input.amount.trim()) missing.push('amount')
  if (!input.currency.trim()) missing.push('currency')
  if (!input.evidence_ref.trim()) missing.push('evidence_ref')
  if (input.verified_at && toRfc3339(input.verified_at) === null) invalid.push('verified_at')
  return { ok: missing.length === 0 && invalid.length === 0, missing, invalid }
}

/** 订单列表筛选参数：空值不下发，保证后端不收到空字符串。 */
export function buildOrderListParams(
  filters: { status?: string; contact?: string; created_from?: string; created_to?: string },
  page: number,
  pageSize: number,
): Record<string, unknown> {
  return {
    status: filters.status || undefined,
    contact: filters.contact || undefined,
    created_from: filters.created_from || undefined,
    created_to: filters.created_to || undefined,
    page,
    page_size: pageSize,
  }
}

/** 收款行列表筛选参数。 */
export function buildReceiptListParams(
  filters: { disposition?: string; trade_no?: string; created_from?: string; created_to?: string },
  page: number,
  pageSize: number,
): Record<string, unknown> {
  return {
    disposition: filters.disposition || undefined,
    trade_no: filters.trade_no || undefined,
    created_from: filters.created_from || undefined,
    created_to: filters.created_to || undefined,
    page,
    page_size: pageSize,
  }
}
