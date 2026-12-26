/**
 * 充值单买家侧阶段归一与回跳解析。
 *
 * 阶段由服务端聚合后以 `stage` 下发（任务态 + 冻结 + 支付态的唯一聚合点是
 * `application.buyerStage`），前端只做白名单归一，不再自行把父单状态翻译成阶段
 * ——那正是缺陷 25 的成因（父单 `paid` 落进任务态词表 → 买家看到"状态未知"）。
 * 文案落在 i18n 的 `gptRecharge.stage.*`，支付态另用 `gptRecharge.payment.*`。
 */

export const GPT_RECHARGE_BIZ_TYPE = 'gpt_recharge'
export const WALLET_RECHARGE_BIZ_TYPE = 'recharge'

export type RechargeStageKey =
  | 'pending_payment'
  | 'awaiting_auth'
  | 'queued'
  | 'submitting'
  | 'processing'
  | 'manual_review'
  | 'refund_pending'
  | 'success'
  | 'closed'
  | 'refunded'
  | 'unknown'

const STAGE_I18N_PREFIX = 'gptRecharge.stage.'

const normalize = (value: unknown): string => String(value ?? '').trim()

/** 判断回跳参数是否属于充值单（钱包 `recharge` 单号不得分流到此链路）。 */
export const isGptRechargeBizType = (value: unknown): boolean =>
  normalize(value) === GPT_RECHARGE_BIZ_TYPE

const STAGE_KEYS: ReadonlySet<string> = new Set<RechargeStageKey>([
  'pending_payment',
  'awaiting_auth',
  'queued',
  'submitting',
  'processing',
  'manual_review',
  'refund_pending',
  'success',
  'closed',
  'refunded',
  'unknown',
])

/** 服务端阶段键 → 买家阶段键：只认白名单，未知/缺失一律 unknown，绝不落到 success。 */
export function normalizeRechargeStage(stage: string): RechargeStageKey {
  const value = normalize(stage)
  return (STAGE_KEYS.has(value) ? value : 'unknown') as RechargeStageKey
}

/** 返回阶段对应的 i18n 消息键，视图经 `t(buyerStage(order.stage))` 取文案。 */
export function buyerStage(stage: string): string {
  return STAGE_I18N_PREFIX + normalizeRechargeStage(stage)
}

const PAYMENT_I18N_PREFIX = 'gptRecharge.payment.'

export type RechargePaymentKey = 'unpaid' | 'paid' | 'refunded' | 'canceled' | 'unknown'

const PAYMENT_KEYS: ReadonlySet<string> = new Set<RechargePaymentKey>([
  'unpaid',
  'paid',
  'refunded',
  'canceled',
  'unknown',
])

/** 服务端支付态 → 买家支付文案键；未知取值一律 unknown。 */
export function normalizeRechargePayment(payment: string): RechargePaymentKey {
  const value = normalize(payment)
  return (PAYMENT_KEYS.has(value) ? value : 'unknown') as RechargePaymentKey
}

/** 支付态文案键；与阶段正交，退款/取消独立可见。 */
export function buyerPayment(payment: string): string {
  return PAYMENT_I18N_PREFIX + normalizeRechargePayment(payment)
}

export interface RechargeLookup {
  /** direct：直达指定充值单；recover：联系方式 + 找回码找回 */
  kind: 'direct' | 'recover'
  orderNo: string
}

/**
 * 解析回跳落点。三种情形：
 * ① 无参数 → 找回路径；
 * ② 带 `biz_type=gpt_recharge` + `order_no`（或路径参数）→ 直达该单；
 * ③ 跨设备无参数 → 找回路径，不依赖 return_url 携带单号。
 * 钱包 `recharge` biz_type 一律不走充值直达。
 */
export function resolveRechargeLookup(
  query: Record<string, unknown>,
  params: Record<string, unknown>,
): RechargeLookup {
  const bizType = normalize(query.biz_type)
  const queryOrderNo = normalize(query.order_no)
  if (isGptRechargeBizType(bizType) && queryOrderNo) {
    return { kind: 'direct', orderNo: queryOrderNo }
  }
  const paramOrderNo = normalize(params.order_no)
  if (paramOrderNo) {
    return { kind: 'direct', orderNo: paramOrderNo }
  }
  return { kind: 'recover', orderNo: '' }
}

/** 购买意图指纹：套餐 + 联系方式（去空白、忽略大小写）。任一项变化即视为新意图。 */
export function rechargeIntentFingerprint(
  skuId: string | number | null | undefined,
  contact: string,
): string {
  const plan = skuId === null || skuId === undefined ? '' : String(skuId).trim()
  return `${plan}|${normalize(contact).toLowerCase()}`
}

/** 一次下单持有的幂等键及其对应意图。 */
export interface RechargeCheckoutKey {
  requestKey: string
  intent: string
}

/**
 * 解析本次下单应使用的幂等键：意图未变（双击 / 网络重试）沿用已持有键，保证只占一次卡；
 * 套餐或联系方式变了就换新键——服务端按"请求键 + 持有人 + 套餐"判同一意图，复用旧键
 * 只会被回放拒绝（缺陷 23）。
 */
export function resolveCheckoutRequestKey(
  current: RechargeCheckoutKey | null,
  intent: string,
  generate: () => string,
): RechargeCheckoutKey {
  if (current && current.intent === intent && normalize(current.requestKey)) return current
  return { requestKey: generate(), intent }
}

/** 终态阶段：进入后停止轮询，不再向后端发起在途查询。 */
const TERMINAL_STAGES: ReadonlySet<RechargeStageKey> = new Set([
  'success',
  'closed',
  'refunded',
])

/** 判断订单是否已进入终态（成功 / 关闭 / 已退款）；未知阶段按在途处理，继续轮询。 */
export function isTerminalRechargeStatus(stage: string): boolean {
  return TERMINAL_STAGES.has(normalizeRechargeStage(stage))
}
