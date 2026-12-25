/**
 * 订阅充值（gpt_recharge）前台接口工厂。
 * 端点表以执行计划 T13「路由与权限约定」为准：沿用 /api/v1 前缀，前台路径加 /gpt-recharge。
 * 所有匿名访问走同站凭据 Cookie（浏览器凭证摘要 + 访问版本），不携带登录态。
 *
 * 线协议字段名以后端 DTO 为准（snake_case）；缺失字段读取为 undefined，不抛错。
 * http 传输由组合根（api/index.ts）注入真实 client；本模块不静态绑定 client，
 * 以便纯函数/参数级测试在 node 下用伪传输直接断言。
 */

export interface RechargePlanItem {
    /** 线上契约固定为 JSON 字符串：目录给什么就原样回传下单。 */
    sku_id: string
    sku_code: string
    name: string
    price: string
    currency: string
    /** 服务端是否可售（闸门关闭 / 无库存时为 false） */
    saleable: boolean
}

export interface RechargeOrderSummary {
    order_no: string
    sku_code: string
    /** 套餐展示名（后端补齐后返回；缺失时回退 sku_code） */
    sku?: string
    amount: string
    currency: string
    status: string
    expires_at: string | null
    allowed_actions: string[]
    contact_masked?: string
    target_masked?: string
}

/** 一次性授权挑战响应（POST .../challenge）。 */
export interface RechargeChallenge {
    challenge_id: string
    order_id?: string | number
    access_version?: number
    attempt_no?: number
    expires_at?: string
}

/** 授权目标脱敏预览响应（POST .../preview-grant）。 */
export interface RechargeGrantPreview {
    email_masked?: string
    account_masked?: string
}

export interface RechargeRecoverInput {
    contact: string
    code: string
}

export interface RechargeHttpOptions {
    credentials?: RequestCredentials
    headers?: Record<string, string>
    [key: string]: any
}

export interface RechargeHttp {
    get: (path: string, options?: RechargeHttpOptions) => Promise<{ data: any }>
    post: (path: string, body?: any, options?: RechargeHttpOptions) => Promise<{ data: any }>
}

const SAME_ORIGIN = { credentials: 'same-origin' } as const

const encodeOrderNo = (orderNo: string) => encodeURIComponent(orderNo)

/** 解包套餐目录：data.data.plans 非数组（缺失 / 空 / 结构不符）时归为空数组，不抛错。 */
export function parsePlanCatalog(raw: unknown): RechargePlanItem[] {
  const plans = (raw as { plans?: unknown } | null | undefined)?.plans
  return Array.isArray(plans) ? (plans as RechargePlanItem[]) : []
}

export function createGptRechargeAPI(http: RechargeHttp) {
    return {
        /** 启用套餐与可售标记；同时建立安全 Cookie。响应 data = { plans: RechargePlanItem[] }。 */
        plans: () => http.get('/gpt-recharge/plans', SAME_ORIGIN),

        /** 显式建立/刷新浏览器安全凭证 Cookie。 */
        establishBrowser: () => http.post('/gpt-recharge/browser', {}, SAME_ORIGIN),

        /** 下单：body 为 sku_id + contact，Idempotency-Key 透传购买意图请求键。 */
        createOrder: (body: { sku_id: string; contact: string }, requestKey: string) =>
            http.post('/gpt-recharge/orders', body, {
                ...SAME_ORIGIN,
                headers: { 'Idempotency-Key': requestKey },
            }),

        /** 读取充值单安全摘要；未验访问权由服务端拒绝。 */
        getOrder: (orderNo: string) =>
            http.get(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}`, SAME_ORIGIN),

        /** 发起指定易支付支付宝收款；不接收客户端金额、商户或支付成功状态。 */
        pay: (orderNo: string) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/pay`, {}, SAME_ORIGIN),

        /** 限流查原支付尝试，不新建第二条支付链接。 */
        recheck: (orderNo: string) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/recheck`, {}, SAME_ORIGIN),

        /** 持单人签发一次性找回码（仅显示一次）。空体；响应 data = { recovery_code }。 */
        issueRecoveryCode: (orderNo: string) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/recovery-code`, {}, SAME_ORIGIN),

        /** 跨设备凭联系方式 + 找回码恢复单笔订单访问权。 */
        recover: (body: RechargeRecoverInput) =>
            http.post('/gpt-recharge/recover', body, SAME_ORIGIN),

        /** 发起一次性授权挑战。空体；响应 data = { challenge_id, order_id, access_version, attempt_no, expires_at }。 */
        challenge: (orderNo: string) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/challenge`, {}, SAME_ORIGIN),

        /** 授权目标账号脱敏预览。body = { ref }（上游授权引用，必填非空）。 */
        previewGrant: (orderNo: string, body: { ref: string }) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/preview-grant`, body, SAME_ORIGIN),

        /** 确认授权并入队。body = { challenge_id }（必须为最近一次 challenge 签发的挑战 ID）。 */
        confirmGrant: (orderNo: string, body: { challenge_id: string }) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/confirm-grant`, body, SAME_ORIGIN),

        /** 安全撤销/换号。空体；响应 data = { submitted: true }。 */
        changeAccount: (orderNo: string) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/change-account`, {}, SAME_ORIGIN),
    }
}

export type GptRechargeAPI = ReturnType<typeof createGptRechargeAPI>
