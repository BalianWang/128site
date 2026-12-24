import { computed, ref } from 'vue'
import type { GptRechargeAPI, RechargeOrderSummary } from '../api'
import {
  buyerStage,
  isTerminalRechargeStatus,
  resolveRechargeLookup,
  resolveRechargeStage,
  type RechargeStageKey,
} from '../utils/rechargeStage.ts'

export type RechargeViewState = 'loading' | 'recover' | 'detail' | 'empty' | 'error'

export interface RechargeOrderDeps {
  api: GptRechargeAPI
  t: (key: string, params?: Record<string, any>) => string
  query: Record<string, unknown>
  params: Record<string, unknown>
  timers?: {
    setInterval: typeof setInterval
    clearInterval: typeof clearInterval
  }
  openUrl?: (url: string) => void
}

/**
 * 充值订单页状态机：回跳落地、找回、支付/查单/授权/换号与轮询。
 * API 与路由入参经依赖注入，便于在 node 下用伪传输断言调用与落地状态。
 */
export function useRechargeOrder(deps: RechargeOrderDeps) {
  const { api, t, query, params } = deps
  const timers = deps.timers ?? { setInterval, clearInterval }
  const openUrl = deps.openUrl ?? ((url: string) => window.open(url, '_blank', 'noopener'))

  const viewState = ref<RechargeViewState>('loading')
  const order = ref<RechargeOrderSummary | null>(null)
  const error = ref('')
  const acting = ref(false)
  const recovering = ref(false)
  const recoverError = ref('')
  const recoverForm = ref({ contact: '', code: '' })
  const recoveryCode = ref('')
  const grantTarget = ref('')
  const copied = ref(false)
  let pollTimer: ReturnType<typeof setInterval> | null = null

  const isPaid = computed(() => (order.value?.status ?? '') !== 'pending_payment')
  const isClosed = computed(() => ['closed', 'refunded'].includes(order.value?.status ?? ''))

  const stageKey = computed(() => buyerStage(order.value?.status ?? '', isPaid.value))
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
    return map[resolveRechargeStage(order.value?.status ?? '', isPaid.value)] || 'neutral'
  })

  const can = (action: string): boolean => {
    const allowed = order.value?.allowed_actions ?? []
    if (allowed.length === 0) return false
    return allowed.includes(action)
  }

  const formatMoney = (amount?: string, currency?: string) => {
    if (amount === null || amount === undefined || amount === '') return '-'
    if (!currency) return String(amount)
    return `${amount} ${currency}`
  }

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
      order.value = (response.data.data as RechargeOrderSummary) ?? null
      viewState.value = order.value ? 'detail' : 'empty'
      if (order.value && !isTerminalRechargeStatus(order.value.status, isPaid.value)) {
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
      const orderNo: string = data.order_no || data.order_id
      if (!orderNo) {
        recoverError.value = t('gptRecharge.errors.generic')
        return
      }
      await loadOrder(String(orderNo))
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
    try {
      const response = await api.pay(order.value.order_no)
      const data = response.data.data || {}
      const payUrl: string = data.pay_url || data.pay_link || ''
      // 支付入口只作跳转入口；付款事实以服务端订单状态为准，不从跳转参数解锁
      if (payUrl) openUrl(payUrl)
      await reloadCurrent()
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handleRecheck = async () => {
    if (!order.value) return
    acting.value = true
    try {
      await api.recheck(order.value.order_no)
      await reloadCurrent()
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handleIssueRecoveryCode = async () => {
    if (!order.value) return
    acting.value = true
    try {
      const response = await api.issueRecoveryCode(order.value.order_no)
      const data = response.data.data || {}
      recoveryCode.value = data.recovery_code || ''
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handlePreviewGrant = async () => {
    if (!order.value) return
    acting.value = true
    try {
      const response = await api.previewGrant(order.value.order_no, {})
      const data = response.data.data || {}
      grantTarget.value = data.target_masked || data.target || ''
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handleConfirmGrant = async () => {
    if (!order.value) return
    acting.value = true
    try {
      await api.confirmGrant(order.value.order_no, {})
      grantTarget.value = ''
      recoveryCode.value = ''
      await reloadCurrent()
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  const handleChangeAccount = async () => {
    if (!order.value) return
    acting.value = true
    try {
      await api.changeAccount(order.value.order_no, {})
      grantTarget.value = ''
      recoveryCode.value = ''
      await reloadCurrent()
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
    } finally {
      acting.value = false
    }
  }

  return {
    viewState,
    order,
    error,
    acting,
    recovering,
    recoverError,
    recoverForm,
    recoveryCode,
    grantTarget,
    copied,
    isPaid,
    isClosed,
    stageKey,
    stageVariant,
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
    stopPolling,
  }
}
