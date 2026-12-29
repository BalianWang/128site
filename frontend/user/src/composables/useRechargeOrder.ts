import { computed, ref } from 'vue'
import type {
  GptRechargeAPI,
  RechargeOrderSummary,
} from '../api'
import {
  buyerPayment,
  buyerStage,
  isTerminalRechargeStatus,
  normalizeRechargePayment,
  normalizeRechargeStage,
  resolveRechargeLookup,
  type RechargeStageKey,
} from '../utils/rechargeStage.ts'
import { formatMoneyOrDash } from '../utils/money.ts'
import { resolvePaymentDeviceKind, type PaymentDeviceKind } from '../utils/paymentDevice.ts'

export type RechargeViewState = 'loading' | 'recover' | 'detail' | 'empty' | 'error'

/**
 * 会产生"买家动作失败提示"的动作（缺陷 N21）。
 * 找回已有 `recoverError`，故不重复纳入。
 */
export type RechargeActionKey =
  | 'pay'
  | 'recheck'
  | 'issue_recovery_code'
  | 'attach_session'
  | 'destroy_session'

/**
 * 后端动作词表（与后端 allowed_actions 逐字对齐）。
 * can() 只判定「后端是否授权该动作」，不在这里复制订单状态白名单；
 * 状态→阶段聚合仍由 rechargeStage 纯函数负责。
 */
export const RECHARGE_ACTIONS = [
  'pay',
  'recheck',
  'issue_recovery_code',
  'attach_session',
  'destroy_session',
] as const

export type RechargeAction = (typeof RECHARGE_ACTIONS)[number]

export interface RechargeOrderDeps {
  api: GptRechargeAPI
  t: (key: string, params?: Record<string, any>) => string
  query: Record<string, unknown>
  params: Record<string, unknown>
  /** 金额格式化语言；由调用方传入当前 UI 语言，node 侧默认 zh-CN。 */
  locale?: string
  timers?: {
    setInterval: typeof setInterval
    clearInterval: typeof clearInterval
  }
  openUrl?: (url: string) => void
  /** 设备类型；默认按浏览器信号判定。桌面请求扫码模式，移动端保持跳转模式。 */
  deviceKind?: () => PaymentDeviceKind
  /**
   * 找回成功、公开单号拿到后把地址换成正式详情地址。
   * 不换地址的话，买家刷新页面会退回找回表单，而一次性找回码此时已被消费，
   * 再也进不去自己的单（缺陷 N17）。返回地址由视图注入，composable 不认识路由。
   */
  replaceUrl?: (orderNo: string) => void
}

/**
 * 充值订单页状态机：回跳落地、找回、支付/查单与轮询。
 * API 与路由入参经依赖注入，便于在 node 下用伪传输断言调用与落地状态。
 * 订单状态以后端返回为准，前端不自报成功。
 */
export function useRechargeOrder(deps: RechargeOrderDeps) {
  const { api, t, query, params } = deps
  const locale = deps.locale ?? 'zh-CN'
  // 浏览器里 setInterval/clearInterval 是 window 的方法：存进普通对象再以「对象.方法()」
  // 调用，this 就是那个对象而不是 window，浏览器会抛 TypeError: Illegal invocation。
  // 所以默认实现必须先把它们绑到 globalThis（测试可注入 deps.timers 覆盖）。
  const timers = deps.timers ?? {
    setInterval: globalThis.setInterval.bind(globalThis),
    clearInterval: globalThis.clearInterval.bind(globalThis),
  }
  const openUrl = deps.openUrl ?? ((url: string) => window.open(url, '_blank', 'noopener'))
  const resolveDeviceKind = deps.deviceKind ?? resolvePaymentDeviceKind
  const replaceUrl = deps.replaceUrl

  const viewState = ref<RechargeViewState>('loading')
  const order = ref<RechargeOrderSummary | null>(null)
  const error = ref('')
  /**
   * 动作级失败提示（缺陷 N21）：详情已渲染时 `error` 只用于整页错误态，
   * 买家点"去支付 / 重新查询 / 发找回码"失败若只写 `error`，
   * 详情态下没有任何可见反馈。这里单独记一条并在页面详情区展示 + 提供重试。
   */
  const actionError = ref('')
  const lastFailedAction = ref<RechargeActionKey | ''>('')
  const acting = ref(false)
  const recovering = ref(false)
  const recoverError = ref('')
  const recoverForm = ref({ contact: '', code: '' })
  const recoveryCode = ref('')
  const copied = ref(false)
  /** 本页提交过的会话引用：只存组件内存，不进 storage / URL / console；凭据原文不落库到本地。 */
  const sessionText = ref('')
  const sessionRef = ref('')
  /** 网关只给二维码时展示的支付码内容；空串表示当前没有二维码入口。 */
  const payQRCode = ref('')
  const payInteractionMode = ref('')
  const payCreatedAt = ref('')
  const payPayUrl = ref('')
  const payRefreshing = ref(false)
  /** 发起支付后的中性提示（如"处理中"）。与订单级 error 分离：刷新订单会清 error。 */
  const payNotice = ref('')
  /**
   * 主链路支付发起失败回落标记：带 ?pay_failed=1 落地时展示一条可重试提示，
   * 只展示不自动重发支付；「去支付」按钮仍由后端动作词表放行。
   */
  const payFailedNotice = computed(() =>
    String(query.pay_failed ?? '') === '1' ? t('gptRecharge.payFailedNotice') : '',
  )
  /** 二维码 / 支付提示只在同一张待支付订单上有效，换单或不再待支付时立即失效。 */
  const resetPayEntry = () => {
    payQRCode.value = ''
    payInteractionMode.value = ''
    payCreatedAt.value = ''
    payPayUrl.value = ''
    payRefreshing.value = false
    payNotice.value = ''
  }
  let pollTimer: ReturnType<typeof setInterval> | null = null

  /**
   * 买家阶段由服务端聚合后下发（stage），支付态独立（payment_status）——前端不再用
   * "是不是 pending_payment"去猜付款，也不再自行翻译父单状态（缺陷 25）。
   */
  const stage = computed(() => normalizeRechargeStage(order.value?.stage ?? ''))
  const isPaid = computed(() => normalizeRechargePayment(order.value?.payment_status ?? '') === 'paid')
  const isClosed = computed(() => stage.value === 'closed' || stage.value === 'refunded')

  const stageKey = computed(() => buyerStage(stage.value))
  /** 支付态文案键（unpaid / paid / refunded / canceled / unknown），与阶段正交。 */
  const paymentKey = computed(() => buyerPayment(order.value?.payment_status ?? ''))
  const stageVariant = computed(() => {
    const map: Record<RechargeStageKey, 'warning' | 'accent' | 'info' | 'success' | 'neutral'> = {
      pending_payment: 'warning',
      awaiting_auth: 'warning',
      queued: 'accent',
      submitting: 'accent',
      processing: 'info',
      manual_review: 'warning',
      refund_pending: 'warning',
      success: 'success',
      closed: 'neutral',
      refunded: 'neutral',
      unknown: 'neutral',
    }
    return map[stage.value] || 'neutral'
  })

  /** 动作是否被后端允许；判定依据仅为 allowed_actions 词表，不复制状态白名单。 */
  const can = (action: string): boolean => {
    const allowed = order.value?.allowed_actions ?? []
    return allowed.includes(action)
  }

  /** 销毁入口仅在本页持有会话引用时可点；后端动作词表再按订单状态把关。 */
  const canDestroy = computed(() => can('destroy_session') && Boolean(sessionRef.value))

  // 展示口径唯一：币种符号与千分位都交给 utils/money，wrapper 不自己拼接
  const formatMoney = (amount?: string, currency?: string) => formatMoneyOrDash(amount, currency, locale)

  const formatDate = (raw?: string) => {
    if (!raw) return ''
    const date = new Date(raw)
    if (Number.isNaN(date.getTime())) return raw
    return date.toLocaleString()
  }

  const resolveErrorMessage = (err: any): string => {
    const status = err?.status ?? err?.statusCode
    if (status === 403) return t('gptRecharge.accessDenied')
    if (status === 404) return t('gptRecharge.notFound')
    if (status === 429) return t('gptRecharge.errors.rateLimited')
    if (err?.name === 'AbortError') return t('gptRecharge.errors.network')
    // 没有 status/statusCode 的是纯 JS 异常（代码缺陷、浏览器拒绝调用等），
    // 它们的 message 是英文原文（例如 "Illegal invocation"），不能直接甩给买家。
    if (status === undefined || status === null) {
      console.error('[recharge] unexpected error', err)
      return t('gptRecharge.errors.generic')
    }
    return err?.message || t('gptRecharge.errors.generic')
  }

  /** 动作开始：清掉上一条动作级失败，避免旧提示跟着新动作走。 */
  const beginAction = () => {
    actionError.value = ''
    lastFailedAction.value = ''
  }

  const failAction = (key: RechargeActionKey, err: any) => {
    actionError.value = resolveErrorMessage(err)
    lastFailedAction.value = key
  }

  const stopPolling = () => {
    if (pollTimer) {
      timers.clearInterval(pollTimer)
      pollTimer = null
    }
  }

  const reloadCurrent = async () => {
    if (order.value) await loadOrder(order.value.order_no, { silent: true })
  }

  const startPolling = () => {
    stopPolling()
    pollTimer = timers.setInterval(() => void reloadCurrent(), 15000)
  }

  const loadOrder = async (orderNo: string, opts?: { silent?: boolean }) => {
    // 已有订单数据时静默刷新，不重置到骨架屏；仅首屏加载进入 loading
    const firstLoad = order.value === null
    if (!opts?.silent && firstLoad) viewState.value = 'loading'
    error.value = ''
    try {
      const response = await api.getOrder(orderNo)
      const data = (response.data?.data ?? null) as RechargeOrderSummary | null
      // 换单或摘要缺失时清空旧的找回码状态，避免串单残留
      if (!data || data.order_no !== order.value?.order_no) {
        resetPayEntry()
      }
      order.value = data ?? null
      if (stage.value !== 'pending_payment') resetPayEntry()
      viewState.value = order.value ? 'detail' : 'empty'
      if (order.value && !isTerminalRechargeStatus(stage.value)) {
        startPolling()
      } else {
        stopPolling()
      }
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
      viewState.value = 'error'
      stopPolling()
    }
  }

  /** 落地分流：直达充值单 / 找回入口；不发起普通游客或钱包订单查询。 */
  const init = () => {
    const lookup = resolveRechargeLookup(query, params)
    if (lookup.kind === 'direct' && lookup.orderNo) {
      void loadOrder(lookup.orderNo)
    } else {
      viewState.value = 'recover'
    }
  }

  const handleRecover = async () => {
    recoverError.value = ''
    const contact = recoverForm.value.contact.trim()
    const code = recoverForm.value.code.trim()
    if (!contact || !code) {
      recoverError.value = t('gptRecharge.contactRequired')
      return
    }
    recovering.value = true
    try {
      const response = await api.recover({ contact, code })
      const data = response.data.data || {}
      // 只认公开订单号：内部 order_id 不是可查单的标识，拿它去查只会 404，
      // 而一次性找回码已经被消费（缺陷 24）。缺失即按失败提示，绝不兜底。
      const orderNo = typeof data.order_no === 'string' ? data.order_no.trim() : ''
      if (!orderNo) {
        recoverError.value = t('gptRecharge.errors.generic')
        return
      }
      await loadOrder(orderNo)
      if (!order.value) {
        // 详情没拉到（视网络 / 服务端错误）：留住找回页，别把地址换成一个打不开的详情页。
        return
      }
      // 单号已到手且详情已就绪：换到正式详情地址，刷新 / 分享都还能落在这一单上。
      replaceUrl?.(orderNo)
    } catch (err: any) {
      const status = err?.status ?? err?.statusCode
      recoverError.value =
        status === 403 ? t('gptRecharge.recoverInvalid') : resolveErrorMessage(err)
    } finally {
      recovering.value = false
    }
  }

  type ParsedRechargePayStart = {
    interactionMode: string
    payUrl: string
    qrCode: string
    isQr: boolean
    qrContent: string
    createdAt: string
    processing: boolean
  }

  const parsePayStart = (data: any): ParsedRechargePayStart => {
    const interactionMode = String(data?.interaction_mode || '').trim().toLowerCase()
    const payUrl = String(data?.pay_url || data?.pay_link || '')
    const qrCode = String(data?.qr_code || '').trim()
    const createdAt = String(data?.created_at || '')
    const isQrMode = interactionMode === 'qr'
      || (interactionMode === '' && Boolean(qrCode) && !payUrl)
    const qrContent = qrCode || (isQrMode ? payUrl : '')
    return {
      interactionMode,
      payUrl,
      qrCode,
      isQr: isQrMode && Boolean(qrContent),
      qrContent,
      createdAt,
      processing: Boolean(data?.processing),
    }
  }

  const applyPayStart = (parsed: ParsedRechargePayStart) => {
    if (parsed.isQr) {
      payInteractionMode.value = parsed.interactionMode || 'qr'
      payCreatedAt.value = parsed.createdAt
      payQRCode.value = parsed.qrContent
      payPayUrl.value = parsed.payUrl
      return true
    }
    return false
  }

  const requestPayment = async (forceNew: boolean) => {
    if (!order.value) return
    const orderNo = order.value.order_no
    const wantsQR = resolveDeviceKind() === 'desktop'
    const body = wantsQR || forceNew
      ? {
          ...(wantsQR ? { interaction_mode: 'qr' } : {}),
          ...(forceNew ? { force_new: true } : {}),
        }
      : {}
    const response = await api.pay(orderNo, body)
    const data = response.data.data || {}
    const parsed = parsePayStart(data)
    if (applyPayStart(parsed)) {
      // 扫码模式：留在本页展示二维码与倒计时，不自动跳转收银台。
      return
    }
    // 支付入口只作跳转 / 扫码入口；付款事实以服务端订单状态为准，不从跳转参数解锁。
    if (parsed.payUrl) {
      openUrl(parsed.payUrl)
    } else if (parsed.qrCode) {
      // 旧后端未返回 interaction_mode 时仍按二维码展示。
      payInteractionMode.value = 'qr'
      payQRCode.value = parsed.qrCode
    } else if (parsed.processing) {
      // 网关尚未返回可用入口：明确提示处理中，不生成第二条链接。
      payNotice.value = t('gptRecharge.payProcessingTip')
    }
  }

  const handlePay = async () => {
    if (!order.value) return
    acting.value = true
    beginAction()
    resetPayEntry()
    try {
      await requestPayment(false)
      await reloadCurrent()
    } catch (err: any) {
      failAction('pay', err)
    } finally {
      acting.value = false
    }
  }

  /** 二维码展示窗口到期后强制新建支付尝试（旧尝试由服务端作废），重新计 3 分钟。 */
  const handleRefreshQR = async () => {
    if (!order.value || payRefreshing.value) return
    beginAction()
    payRefreshing.value = true
    try {
      await requestPayment(true)
      await reloadCurrent()
    } catch (err: any) {
      failAction('pay', err)
    } finally {
      payRefreshing.value = false
    }
  }

  const openPayLink = () => {
    if (!payPayUrl.value) return
    openUrl(payPayUrl.value)
  }

  const handleRecheck = async () => {
    if (!order.value) return
    acting.value = true
    beginAction()
    try {
      await api.recheck(order.value.order_no)
      await reloadCurrent()
    } catch (err: any) {
      failAction('recheck', err)
    } finally {
      acting.value = false
    }
  }

  const handleIssueRecoveryCode = async () => {
    if (!order.value) return
    acting.value = true
    beginAction()
    try {
      const response = await api.issueRecoveryCode(order.value.order_no)
      const data = response.data.data || {}
      recoveryCode.value = data.recovery_code || ''
    } catch (err: any) {
      failAction('issue_recovery_code', err)
    } finally {
      acting.value = false
    }
  }

  /**
   * 补交会话：先提交新会话（回执只回引用），再绑定到当前订单。
   * 服务端复核订单状态与冻结原因；不合法的目标由后端拒绝，前端不复制状态白名单。
   * 成功后清空本地粘贴内容与引用，凭据副本不留组件内存；补交失败主动销毁本次新提交的会话。
   */
  const handleAttach = async () => {
    if (!order.value) return
    const raw = sessionText.value.trim()
    if (!raw) {
      actionError.value = t('gptRecharge.sessionRequired')
      lastFailedAction.value = 'attach_session'
      return
    }
    acting.value = true
    beginAction()
    let submittedRef = ''
    try {
      const sessionResponse = await api.submitSession(raw)
      const sessionData = sessionResponse.data?.data ?? {}
      submittedRef = typeof sessionData.session_ref === 'string' ? sessionData.session_ref.trim() : ''
      if (!submittedRef) {
        failAction('attach_session', new Error(t('gptRecharge.errors.generic')))
        return
      }
      sessionRef.value = submittedRef
      sessionText.value = ''
      await api.attachOrderSession(order.value.order_no, submittedRef)
      // 补交成功：本地不再保留引用，避免买家在本页误点销毁刚绑定的凭据。
      sessionRef.value = ''
      await reloadCurrent()
    } catch (err: any) {
      // 补交未推进：本次新提交的会话主动销毁（失败被吞，会话按 TTL 回收），不留可复用凭据。
      if (submittedRef) {
        try {
          await api.destroySession(submittedRef)
        } catch {
          // 销毁失败不覆盖补交错误
        }
      }
      sessionRef.value = ''
      failAction('attach_session', err)
    } finally {
      acting.value = false
    }
  }

  /** 销毁本页提交过的会话凭据；后端按订单归属复核，不接受跨浏览器引用。 */
  const handleDestroy = async () => {
    if (!order.value || !sessionRef.value) return
    acting.value = true
    beginAction()
    try {
      await api.destroySession(sessionRef.value)
      sessionRef.value = ''
      sessionText.value = ''
      await reloadCurrent()
    } catch (err: any) {
      failAction('destroy_session', err)
    } finally {
      acting.value = false
    }
  }

  /** 重试出口：按失败时记下的动作原样再发一次，买家不必自己找按钮。 */
  const retryLastAction = async (): Promise<void> => {
    const key = lastFailedAction.value
    if (!key || acting.value) return
    // 重试前重查后端是否仍授权该动作（复审 O6）：若两次尝试之间动作被撤销，
    // 重发只会换来一次无效写请求，这里直接改口说清"已不可用"。
    if (!can(key)) {
      actionError.value = t('gptRecharge.actionUnavailable')
      lastFailedAction.value = ''
      return
    }
    if (key === 'pay') return handlePay()
    if (key === 'recheck') return handleRecheck()
    if (key === 'attach_session') return handleAttach()
    if (key === 'destroy_session') return handleDestroy()
    return handleIssueRecoveryCode()
  }

  return {
    viewState,
    order,
    error,
    actionError,
    lastFailedAction,
    acting,
    recovering,
    recoverError,
    recoverForm,
    recoveryCode,
    copied,
    sessionText,
    sessionRef,
    canDestroy,
    payQRCode,
    payInteractionMode,
    payCreatedAt,
    payPayUrl,
    payRefreshing,
    payNotice,
    payFailedNotice,
    isPaid,
    isClosed,
    stageKey,
    stageVariant,
    paymentKey,
    can,
    formatMoney,
    formatDate,
    init,
    loadOrder,
    handleRecover,
    handlePay,
    handleRefreshQR,
    openPayLink,
    handleRecheck,
    handleIssueRecoveryCode,
    handleAttach,
    handleDestroy,
    retryLastAction,
    stopPolling,
  }
}
