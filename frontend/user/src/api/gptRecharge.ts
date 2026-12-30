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
    /** 剩余库存张数（后端整数字段；0 即售罄，缺失时由调用方退回 saleable 判定） */
    available: number
}

export interface RechargeOrderSummary {
    order_no: string
    sku_code: string
    /** 套餐展示名（后端补齐后返回；缺失时回退 sku_code） */
    sku?: string
    amount: string
    currency: string
    /** 服务端聚合的买家阶段键（pending_payment / awaiting_auth / … / refunded / unknown） */
    stage: string
    /** 支付态，与阶段正交：unpaid / paid / refunded / canceled / unknown */
    payment_status: string
    expires_at: string | null
    allowed_actions: string[]
    contact_masked?: string
    target_masked?: string
}

/** 账号快照：后端核验后回传的受控视图；旧后端 / 回滚时整个对象可能缺省，前端不渲染卡片。 */
export interface RechargeAccountSnapshot {
    email?: string
    name?: string
    plan_type?: string
    plan_label?: string
    active_until?: string
    subscription_status: 'active' | 'expired' | 'none' | 'unknown'
    check_status: 'ok' | 'unavailable'
    checked_at?: string
}

/** 提交会话回执：只回掩码与引用；凭据原文、原始 JSON 与 token 一律不回显。 */
export interface RechargeSessionResult {
    session_ref: string
    expires_at: string
    email?: string
    /** 旧契约里的掩码账号串改名后继续回传；前端与外部均不消费。 */
    account_id?: string
    account?: RechargeAccountSnapshot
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
    delete: (path: string, options?: RechargeHttpOptions) => Promise<{ data: any }>
}

const SAME_ORIGIN = { credentials: 'same-origin' } as const

/** 服务端 CSRF 令牌请求头（与 internal/shared/csrf.TokenHeader 一致）。 */
export const RECHARGE_CSRF_HEADER = 'X-CSRF-Token'
/** 令牌仅绑定当前浏览器访问凭据；同源多标签共享，刷新后仍可用。 */
const CSRF_STORAGE_KEY = 'gpt_recharge_csrf_token'
const BROWSER_PATH = '/gpt-recharge/browser'

/** 读取已缓存令牌；无 storage（node 测试）或无值时返回空串。 */
function readStoredCsrfToken(): string {
    try {
        if (typeof localStorage === 'undefined') return ''
        return localStorage.getItem(CSRF_STORAGE_KEY) || ''
    } catch {
        return ''
    }
}

function writeStoredCsrfToken(token: string): void {
    try {
        if (typeof localStorage === 'undefined') return
        if (token) localStorage.setItem(CSRF_STORAGE_KEY, token)
        else localStorage.removeItem(CSRF_STORAGE_KEY)
    } catch {
        /* 隐私模式下不可写：令牌仅存内存 */
    }
}

/** 403 表示浏览器身份缺失/已失效或令牌不匹配：重建身份后允许重试一次。 */
function isForbidden(err: any): boolean {
    const status = err?.status ?? err?.statusCode ?? err?.response?.status
    return status === 403
}

const encodeOrderNo = (orderNo: string) => encodeURIComponent(orderNo)

/** 解包套餐目录：data.data.plans 非数组（缺失 / 空 / 结构不符）时归为空数组，不抛错。 */
export function parsePlanCatalog(raw: unknown): RechargePlanItem[] {
  const plans = (raw as { plans?: unknown } | null | undefined)?.plans
  return Array.isArray(plans) ? (plans as RechargePlanItem[]) : []
}

export function createGptRechargeAPI(http: RechargeHttp) {
    // 令牌按浏览器会话缓存；服务端在已有合法访问凭据时复用同一摘要重签令牌，
    // 因此刷新、多标签、回跳都不会让已下单的订单失去访问权（缺陷 10）。
    let csrfToken = readStoredCsrfToken()

    const rememberToken = (issued: string): string => {
        csrfToken = issued
        writeStoredCsrfToken(issued)
        return issued
    }

    const establishSession = async (): Promise<string> => {
        const response = await http.post(BROWSER_PATH, {}, SAME_ORIGIN)
        const issued = (response?.data?.data as { csrf_token?: string } | undefined)?.csrf_token
        if (!issued) {
            throw new Error('gpt recharge: browser session response missing csrf_token')
        }
        return rememberToken(issued)
    }

    const ensureToken = async (): Promise<string> => csrfToken || establishSession()

    /** 所有受保护的 POST 写请求统一走这里：缺令牌先安全补发，403 时重建身份并重试一次。 */
    const write = async (
        path: string,
        body: any = {},
        headers: Record<string, string> = {},
    ): Promise<{ data: any }> => {
        const send = (token: string) =>
            http.post(path, body, {
                ...SAME_ORIGIN,
                headers: { ...headers, [RECHARGE_CSRF_HEADER]: token },
            })
        try {
            return await send(await ensureToken())
        } catch (err) {
            if (!isForbidden(err)) throw err
            // 令牌可能绑定在已失效的浏览器身份上：丢弃缓存、重新建立后只重试一次。
            csrfToken = ''
            writeStoredCsrfToken('')
            return send(await establishSession())
        }
    }

    /** 受保护的 DELETE 写请求：与 POST 同一套令牌补发 / 403 重试口径。 */
    const writeDelete = async (path: string): Promise<{ data: any }> => {
        const send = (token: string) =>
            http.delete(path, {
                ...SAME_ORIGIN,
                headers: { [RECHARGE_CSRF_HEADER]: token },
            })
        try {
            return await send(await ensureToken())
        } catch (err) {
            if (!isForbidden(err)) throw err
            csrfToken = ''
            writeStoredCsrfToken('')
            return send(await establishSession())
        }
    }

    return {
        /**
         * 启用套餐与可售标记；同时建立安全 Cookie。响应 data = { plans: RechargePlanItem[] }。
         * `plan` 是目录过滤参数（如内部测试档 `mock001`）：非空时编码进 query string，
         * 并且不会作为 http options 透传给传输层（避免被当成未知请求字段）。
         */
        plans: (options?: RechargeHttpOptions & { plan?: string }) => {
            const { plan, ...httpOptions } = options ?? {}
            const trimmedPlan = typeof plan === 'string' ? plan.trim() : ''
            const query = trimmedPlan ? `?plan=${encodeURIComponent(trimmedPlan)}` : ''
            return http.get(
                `/gpt-recharge/plans${query}`,
                options === undefined ? SAME_ORIGIN : httpOptions,
            )
        },

        /**
         * 建立或复用浏览器安全凭证 Cookie，并缓存绑定的 CSRF 令牌。
         * 服务端在已有合法凭据时复用同一身份，因此重复调用不会让旧单失去访问权。
         */
        establishBrowser: () => establishSession(),

        /** 下单：body 为 sku_id + contact + session_ref，Idempotency-Key 透传购买意图请求键。 */
        createOrder: (body: { sku_id: string; contact: string; session_ref: string }, requestKey: string) =>
            write('/gpt-recharge/orders', body, { 'Idempotency-Key': requestKey }),

        /** 读取充值单安全摘要；未验访问权由服务端拒绝。 */
        getOrder: (orderNo: string) =>
            http.get(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}`, SAME_ORIGIN),

        /** 发起指定易支付支付宝收款；不接收客户端金额、商户或支付成功状态。
         *  可选 interaction_mode 指定交互模式（qr / redirect），force_new 用于刷新二维码时新建尝试。 */
        pay: (
            orderNo: string,
            body: { interaction_mode?: string; force_new?: boolean } = {},
        ) =>
            write(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/pay`, body),

        /** 限流查原支付尝试，不新建第二条支付链接。 */
        recheck: (orderNo: string) =>
            write(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/recheck`),

        /** 持单人签发一次性找回码（仅显示一次）。空体；响应 data = { recovery_code }。 */
        issueRecoveryCode: (orderNo: string) =>
            write(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/recovery-code`),

        /** 跨设备凭联系方式 + 找回码恢复单笔订单访问权。 */
        recover: (body: RechargeRecoverInput) => write('/gpt-recharge/recover', body),

        /** 提交会话：解析、本地预校验、加密落库；回执只回掩码与引用，不回显凭据。 */
        submitSession: (session: string) =>
            write('/gpt-recharge/sessions', { session }),

        /** 补交会话：把既有未绑单会话绑定到订单；服务端校验状态后推进排队。 */
        attachOrderSession: (orderNo: string, sessionRef: string) =>
            write(`/gpt-recharge/orders/${encodeOrderNo(orderNo)}/session`, { session_ref: sessionRef }),

        /** 买家主动销毁当前浏览器持有的会话；成功返回 204，不回显任何凭据。 */
        destroySession: (sessionRef: string) =>
            writeDelete(`/gpt-recharge/sessions/${encodeURIComponent(sessionRef)}`),
    }
}

export type GptRechargeAPI = ReturnType<typeof createGptRechargeAPI>
