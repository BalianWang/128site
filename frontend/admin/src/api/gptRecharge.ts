import { api } from './client'

// 充值后台管理端接口契约。
// 路径以设计文档 §6 / T13 路由表为唯一事实来源；T13 后端并行实现，
// 线协议字段名以后端最终 DTO 为准，前端先按 snake_case 既有约定下发。

export interface RechargeEventItem {
  id: number
  attempt_no: number
  event: string
  from_status?: string
  to_status?: string
  operator?: string
  evidence_ref?: string
  at?: string
}

export interface RechargeTaskItem {
  id: number
  parent_order_id?: number | null
  child_order_id: number
  order_no?: string
  sku?: string
  contact?: string
  status: string
  reason?: string
  attempt_no: number
  upstream_uuid?: string | null
  frozen_reason?: string
  next_action_at?: string | null
  amount?: string
  currency?: string
  created_at?: string
  updated_at?: string
  /** 会话脱敏事实：状态 / 掩码邮箱 / 擦除时点；不含完整邮箱与凭据原文。 */
  session_state?: string | null
  session_email_masked?: string | null
  session_erased_at?: string | null
  events?: RechargeEventItem[]
  last_requery?: RechargeRequeryConclusion | null
}

/** 二次确认审计后回读的会话事实：仅邮箱为受控明文 PII，账号回掩码；不含令牌 / 密文原文。 */
export interface RechargeSessionReveal {
  session_state: string
  email: string
  account: string
  erased_at: string | null
  evidence_fingerprint: string
  revealable: boolean
}

/** 只读补查的脱敏结论（后端 contract.RequeryConclusion）：只描述查到什么，不含上游自由文本。 */
export interface RechargeRequeryConclusion {
  outcome: string
  status?: string
  attempt_no: number
  at: string
}

export interface RechargeReceiptItem {
  id: number
  provider?: string
  merchant_account?: string
  channel_trade_no: string
  gateway_order_no?: string
  payment_id?: number | null
  order_id?: number | null
  fulfillment_order_id?: number | null
  amount: string
  currency: string
  evidence_source?: string
  proof_kind?: string
  disposition: string
  audit_reason?: string
  refund_request_no?: string | null
  channel_refund_no?: string | null
  created_at?: string
  updated_at?: string
  task?: RechargeTaskItem | null
}

export interface RechargeOrderListParams {
  page?: number
  page_size?: number
  status?: string
  contact?: string
  created_from?: string
  created_to?: string
}

export interface RechargeReceiptListParams {
  page?: number
  page_size?: number
  disposition?: string
  trade_no?: string
  created_from?: string
  created_to?: string
}

/** 财务核实凭证（confirm-refund / reversal / resolve-unpaid-refund 共用）。 */
export interface RechargeRefundProofPayload {
  refund_request_no?: string
  original_trade_no: string
  /** 全额退款：金额取收款行实收额，前端不提供金额覆盖输入。 */
  amount: string
  currency: string
  /** 渠道核验时间，可选；填写时必须为合法 RFC3339（ISO 8601）。 */
  verified_at?: string
  evidence_ref: string
  channel_refund_no?: string
  channel_terminated?: boolean
  termination_ref?: string
}

export interface RechargeReviewPayload {
  /** 人工复核结论（后端必填，空串即 400）。 */
  reason: string
  evidence_ref?: string
}

/** 退款裁决登记：绑定目标收款行 + 财务独立核实证据引用；认领（退款）仍是独立动作。 */
export interface RechargeRefundDecisionPayload {
  receipt_id: number
  evidence_ref: string
}

/** 内部卡库存只读汇总行：只有 SKU 与计数，后端不返回任何码体字段。 */
export interface RechargeInventoryRow {
  sku_id: number
  sku_code: string
  available: number
  reserved: number
  used: number
  quarantined: number
}

/** 内部卡库存只读汇总响应（缺陷 29：运营在专用标签页确认四档可发量）。 */
export interface RechargeInventoryResponse {
  product_id: number
  rows: RechargeInventoryRow[]
  totals: {
    available: number
    reserved: number
    used: number
    quarantined: number
  }
}

export const gptRechargeAPI = {
  listOrders: (params?: RechargeOrderListParams) => api.get('/admin/gpt-recharge/orders', { params }),
  getOrder: (id: number) => api.get(`/admin/gpt-recharge/orders/${id}`),
  listReceipts: (params?: RechargeReceiptListParams) => api.get('/admin/gpt-recharge/receipts', { params }),
  inventory: (productId: number) =>
    api.get('/admin/gpt-recharge/inventory', { params: { product_id: productId } }),
  // 联系方式揭示：与 revealSession 同款二次确认头，缺头后端回 428 且不解密。
  revealContact: (id: number) =>
    api.post(`/admin/gpt-recharge/orders/${id}/contact`, {}, { headers: { 'X-Confirm-Reveal': '1' } }),
  // 会话脱敏查看：必须带 X-Confirm-Reveal: 1 二次确认头；后端只回受控 PII 与掩码事实，
  // 令牌 / 密文原文不下发。
  revealSession: (id: number) =>
    api.post(`/admin/gpt-recharge/orders/${id}/reveal-session`, {}, { headers: { 'X-Confirm-Reveal': '1' } }),
  // 补查响应带回本次脱敏结论（未查到 / 结果冲突 / 上游称成功），供后台直接展示。
  queryOrder: (id: number) => api.post(`/admin/gpt-recharge/orders/${id}/query`, {}),
  reviewOrder: (id: number, body: RechargeReviewPayload) =>
    api.post(`/admin/gpt-recharge/orders/${id}/review`, body),
  // 财务登记退款裁决：绑定目标收款行与独立核实证据；后端复核资格，冲突 / 过期返回 400。
  refundDecision: (id: number, body: RechargeRefundDecisionPayload) =>
    api.post(`/admin/gpt-recharge/orders/${id}/refund-decision`, body),
  beginRefund: (id: number) => api.post(`/admin/gpt-recharge/receipts/${id}/begin-refund`, {}),
  confirmRefund: (id: number, body: RechargeRefundProofPayload) =>
    api.post(`/admin/gpt-recharge/receipts/${id}/confirm-refund`, body),
  reverseReceipt: (id: number, body: RechargeRefundProofPayload) =>
    api.post(`/admin/gpt-recharge/receipts/${id}/reversal`, body),
  resolveUnpaidRefund: (id: number, body: RechargeRefundProofPayload) =>
    api.post(`/admin/gpt-recharge/receipts/${id}/resolve-unpaid-refund`, body),
}
