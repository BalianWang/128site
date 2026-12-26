import { computed, ref } from 'vue'
import type {
  GptRechargeAPI,
  RechargeChallenge,
  RechargeGrantPreview,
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

export type RechargeViewState = 'loading' | 'recover' | 'detail' | 'empty' | 'error'

/**
 * 会产生"买家动作失败提示"的动作（缺陷 N21）。
 * 授权预览 / 确认已有独立 `grantError` 展示位，找回已有 `recoverError`，故不重复纳入。
 */
export type RechargeActionKey = 'pay' | 'recheck' | 'issue_recovery_code' | 'change_account'

/**
 * 后端授权动作词表（与后端 allowed_actions 逐字对齐）。
 * can() 只判定「后端是否授权该动作」，不在这里复制订单状态白名单；
 * 状态→阶段聚合仍由 rechargeStage 纯函数负责。
 */
export const RECHARGE_ACTIONS = [
  'pay',
  'recheck',
  'issue_recovery_code',
  'preview_grant',
  'confirm_grant',
  'change_account',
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
  /**
   * 找回成功、公开单号拿到后把地址换成正式详情地址。
   * 不换地址的话，买家刷新页面会退回找回表单，而一次性找回码此时已被消费，
   * 再也进不去自己的单（缺陷 N17）。返回地址由视图注入，composable 不认识路由。
   */
  replaceUrl?: (orderNo: string) => void
}

/**
 * 充值订单页状态机：回跳落地、找回、支付/查单/授权/换号与轮询。
 * API 与路由入参经依赖注入，便于在 node 下用伪传输断言调用与落地状态。
 *
 * 授权链：进入待授权态 → challenge 签发一次性 challenge_id → 填写上游授权引用
 * ref → previewGrant({ ref }) 预览脱敏账号 → confirmGrant({ challenge_id }) 入队。
 * 授权是否成功只以后端返回为准，前端不自报成功。
 */
export function useRechargeOrder(deps: RechargeOrderDeps) {
  const { api, t, query, params } = deps
  const locale = deps.locale ?? 'zh-CN'
  const timers = deps.timers ?? { setInterval, clearInterval }
  const openUrl = deps.openUrl ?? ((url: string) => window.open(url, '_blank', 'noopener'))
  const replaceUrl = deps.replaceUrl

  const viewState = ref<RechargeViewState>('loading')
  const order = ref<RechargeOrderSummary | null>(null)
  const error = ref('')
  /**
   * 动作级失败提示（缺陷 N21）：详情已渲染时 `error` 只用于整页错误态，
   * 买家点"去支付 / 重新查询 / 发找回码 / 更换账号"失败若只写 `error`，
   * 详情态下没有任何可见反馈。这里单独记一条并在页面详情区展示 + 提供重试。
   */
  const actionError = ref('')
  const lastFailedAction = ref<RechargeActionKey | ''>('')
  const acting = ref(false)
  const recovering = ref(false)
  const recoverError = ref('')
  const recoverForm = ref({ contact: '', code: '' })
  const recoveryCode = ref('')
  /** 预览到的授权目标脱敏串（account_masked / email_masked）。 */
  const grantTarget = ref('')
  /** 买家从上游授权流程拿到的授权引用（必填，trim 后非空）。 */
  const grantRef = ref('')
  /** 最近一次 challenge 签发的挑战 ID；空串表示尚无有效挑战。 */
  const challengeId = ref('')
  /** 授权区块内的可见错误（不顶掉订单级 error）。 */
  const grantError = ref('')
  const copied = ref(false)
  /** 网关只给二维码时展示的支付码内容；空串表示当前没有二维码入口。 */
  const payQRCode = ref('')
  /** 发起支付后的中性提示（如"处理中"）。与订单级 error 分离：刷新订单会清 error。 */
  const payNotice = ref('')
  /** 二维码 / 支付提示只在同一张待支付订单上有效，换单或不再待支付时立即失效。 */
  const resetPayEntry = () => {
    payQRCode.value = ''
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

  const resetGrantState = () => {
    grantTarget.value = ''
    grantRef.value = ''
    challengeId.value = ''
    grantError.value = ''
  }

  const loadOrder = async (orderNo: string, opts?: { silent?: boolean }) => {
    // 已有订单数据时静默刷新，不重置到骨架屏；仅首屏加载进入 loading
    const firstLoad = order.value === null
    if (!opts?.silent && firstLoad) viewState.value = 'loading'
    error.value = ''
    try {
      const response = await api.getOrder(orderNo)
      const data = (response.data?.data ?? null) as RechargeOrderSummary | null
      // 换单或摘要缺失时清空旧的授权/找回码状态，避免串单残留
      if (!data || data.order_no !== order.value?.order_no) {
        resetGrantState()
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
      // 进入待授权态即预签一次性挑战；失败不阻断渲染，后续预览/确认可重试
      if (can('preview_grant') || can('confirm_grant')) {
        void ensureChallenge()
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

  const handlePay = async () => {
    if (!order.value) return
    acting.value = true
    beginAction()
    resetPayEntry()
    try {
      const response = await api.pay(order.value.order_no)
      const data = response.data.data || {}
      const payUrl: string = String(data.pay_url || data.pay_link || '')
      const qrCode: string = String(data.qr_code || '').trim()
      const processing = Boolean(data.processing)
      // 支付入口只作跳转 / 扫码入口；付款事实以服务端订单状态为准，不从跳转参数解锁。
      if (payUrl) {
        openUrl(payUrl)
      } else if (qrCode) {
        // 网关只返回二维码：留在本页展示，由用户扫码支付。
        payQRCode.value = qrCode
      } else if (processing) {
        // 网关尚未返回可用入口：明确提示处理中，不生成第二条链接。
        payNotice.value = t('gptRecharge.payProcessingTip')
      }
      await reloadCurrent()
    } catch (err: any) {
      failAction('pay', err)
    } finally {
      acting.value = false
    }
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

  /** 预签（或重签）一次性授权挑战；已有有效挑战时直接复用。 */
  const ensureChallenge = async (): Promise<boolean> => {
    if (!order.value) return false
    if (challengeId.value) return true
    grantError.value = ''
    try {
      const response = await api.challenge(order.value.order_no)
      const data = (response.data?.data ?? {}) as RechargeChallenge
      challengeId.value = data.challenge_id || ''
      return Boolean(challengeId.value)
    } catch (err: any) {
      grantError.value = resolveErrorMessage(err)
      return false
    }
  }

  const handlePreviewGrant = async () => {
    if (!order.value || acting.value) return
    const ref = grantRef.value.trim()
    if (!ref) {
      grantError.value = t('gptRecharge.refRequired')
      return
    }
    acting.value = true
    try {
      if (!(await ensureChallenge())) return
      const response = await api.previewGrant(order.value.order_no, {
        ref,
        challenge_id: challengeId.value,
      })
      const data = (response.data?.data ?? {}) as RechargeGrantPreview
      grantTarget.value = data.account_masked || data.email_masked || ''
    } catch (err: any) {
      // 挑战可能已过期 / 被重签：丢弃本地挑战，下一次预览重新签发，
      // 否则会一直复用失效 ID 反复失败（缺陷 20）。
      challengeId.value = ''
      grantError.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handleConfirmGrant = async () => {
    if (!order.value || acting.value) return
    acting.value = true
    try {
      if (!challengeId.value && !(await ensureChallenge())) return
      const response = await api.confirmGrant(order.value.order_no, {
        challenge_id: challengeId.value,
      })
      const data = response.data.data || {}
      if (data.confirmed !== true) {
        grantError.value = t('gptRecharge.errors.generic')
        return
      }
      resetGrantState()
      recoveryCode.value = ''
      await reloadCurrent()
    } catch (err: any) {
      grantError.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handleChangeAccount = async () => {
    if (!order.value || acting.value) return
    acting.value = true
    beginAction()
    try {
      await api.changeAccount(order.value.order_no)
      resetGrantState()
      recoveryCode.value = ''
      await reloadCurrent()
    } catch (err: any) {
      failAction('change_account', err)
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
    if (key === 'issue_recovery_code') return handleIssueRecoveryCode()
    return handleChangeAccount()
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
    grantTarget,
    grantRef,
    challengeId,
    grantError,
    copied,
    payQRCode,
    payNotice,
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
    handleRecheck,
    handleIssueRecoveryCode,
    handlePreviewGrant,
    handleConfirmGrant,
    handleChangeAccount,
    retryLastAction,
    ensureChallenge,
    stopPolling,
  }
}
