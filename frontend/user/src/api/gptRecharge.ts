/**
 * 订阅充值（gpt_recharge）前台接口工厂。
 * 端点表以执行计划 T13「路由与权限约定」为准：沿用 /api/v1 前缀，前台路径加 /gpt-recharge。
 * 所有匿名访问走同站凭据 Cookie（浏览器凭证摘要 + 访问版本），不携带登录态。
 *
 * http 传输由组合根（api/index.ts）注入真实 client；本模块不静态绑定 client，
 * 以便纯函数/参数级测试在 node 下用伪传输直接断言。
 */

export interface RechargePlanItem {
    sku_id: string | number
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
    amount: string
    currency: string
    status: string
    expires_at: string | null
    allowed_actions: string[]
    contact_masked?: string
    target_masked?: string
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

export function createGptRechargeAPI(http: RechargeHttp) {
    return {
        /** 启用套餐与可售标记；同时建立安全 Cookie。 */
        plans: () => http.get('/gpt-recharge/plans', SAME_ORIGIN),

        /** 显式建立/刷新浏览器安全凭证 Cookie。 */
        establishBrowser: () => http.post('/gpt-recharge/browser', {}, SAME_ORIGIN),

        /** 下单：body 为 sku_id + contact，Idempotency-Key 透传购买意图请求键。 */
        createOrder: (body: { sku_id: string | number; contact: string }, requestKey: string) =>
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

        /** 持单人签发一次性找回码（仅显示一次）。 */
        issueRecoveryCode: (orderNo: string) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/recovery-code`, {}, SAME_ORIGIN),

        /** 跨设备凭联系方式 + 找回码恢复单笔订单访问权。 */
        recover: (body: RechargeRecoverInput) =>
            http.post('/gpt-recharge/recover', body, SAME_ORIGIN),

        /** 发起一次性授权挑战。 */
        challenge: (orderNo: string, body: Record<string, unknown>) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/challenge`, body, SAME_ORIGIN),

        /** 授权目标账号脱敏预览。 */
        previewGrant: (orderNo: string, body: Record<string, unknown>) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/preview-grant`, body, SAME_ORIGIN),

        /** 确认授权并入队。 */
        confirmGrant: (orderNo: string, body: Record<string, unknown>) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/confirm-grant`, body, SAME_ORIGIN),

        /** 安全撤销/换号。 */
        changeAccount: (orderNo: string, body: Record<string, unknown>) =>
            http.post(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/change-account`, body, SAME_ORIGIN),
    }
}

export type GptRechargeAPI = ReturnType<typeof createGptRechargeAPI>
