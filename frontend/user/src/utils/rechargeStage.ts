/**
 * 充值单买家侧阶段聚合与回跳解析。
 *
 * 后端任务状态见设计 §5（pending_payment / awaiting_auth / queued / submitting /
 * processing / verification / manual_review / refund_pending / succeeded / closed），
 * 前端不直出后端枚举，统一经这里聚合为买家可读阶段键，文案落在 i18n 的
 * `gptRecharge.stage.*`。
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

/** 后端枚举 → 买家阶段键；未知状态归 unknown，绝不落到 success。 */
export function resolveRechargeStage(status: string, paid: boolean): RechargeStageKey {
  switch (normalize(status)) {
    case 'pending_payment':
      // 已付款但尚未进入授权/排队，仍按待授权展示
      return paid ? 'awaiting_auth' : 'pending_payment'
    case 'awaiting_auth':
      return 'awaiting_auth'
    case 'queued':
      return 'queued'
    case 'submitting':
      return 'submitting'
    case 'processing':
    case 'verification':
      return 'processing'
    case 'manual_review':
      return 'manual_review'
    case 'refund_pending':
      return 'refund_pending'
    case 'succeeded':
      return 'success'
    case 'closed':
      return 'closed'
    case 'refunded':
      return 'refunded'
    default:
      return 'unknown'
  }
}

/**
 * 返回阶段对应的 i18n 消息键，视图经 `t(buyerStage(status, paid))` 取文案。
 */
export function buyerStage(status: string, paid: boolean): string {
  return STAGE_I18N_PREFIX + resolveRechargeStage(status, paid)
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

/** 判断订单是否已进入终态（成功 / 关闭 / 已退款 / 失败）。 */
export function isTerminalRechargeStatus(status: string, paid: boolean): boolean {
  const stage = resolveRechargeStage(status, paid)
  if (TERMINAL_STAGES.has(stage)) return true
  return normalize(status) === 'failed'
}
