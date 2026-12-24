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
  orderQuery: 'POST:/admin/gpt-recharge/orders/:id/query',
  orderReview: 'POST:/admin/gpt-recharge/orders/:id/review',
  receiptsRead: 'GET:/admin/gpt-recharge/receipts',
  refundBegin: 'POST:/admin/gpt-recharge/receipts/:id/begin-refund',
  refundConfirm: 'POST:/admin/gpt-recharge/receipts/:id/confirm-refund',
  reversal: 'POST:/admin/gpt-recharge/receipts/:id/reversal',
  resolveUnpaid: 'POST:/admin/gpt-recharge/receipts/:id/resolve-unpaid-refund',
} as const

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

export interface GptReceiptLike {
  disposition?: string | null
  refund_request_no?: string | null
  channel_refund_no?: string | null
}

/** 可发起退款认领：attributed/exception 且尚无在途认领、未进入退款终态。 */
export function canBeginRefund(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (!RECEIPT_DISPOSITIONS.includes(receipt.disposition as any)) return false
  if (REFUND_DISPOSITIONS.includes(receipt.disposition as any)) return false
  return !receipt.refund_request_no
}

/** 可凭渠道证据确认退款到账：本地认领仍在途（attributed/exception + 请求号）。 */
export function canConfirmRefund(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (!RECEIPT_DISPOSITIONS.includes(receipt.disposition as any)) return false
  return Boolean(receipt.refund_request_no)
}

/**
 * 冲正入口仅对异常款（未归属收款行）显示；已归属款不展示。
 * 已退款 / 已冲正 / 已解冻的收款行不再提供冲正入口。
 */
export function canReverseReceipt(receipt: GptReceiptLike | null | undefined): boolean {
  if (!receipt) return false
  if (receipt.disposition !== 'exception') return false
  return !REFUND_DISPOSITIONS.includes(receipt.disposition as any)
}

/** 未决退款解冻仅允许在 refund_pending 状态提交。 */
export function canResolveUnpaid(task: { status?: string | null } | null | undefined): boolean {
  return task?.status === 'refund_pending'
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
