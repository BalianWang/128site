<template>
  <div class="min-h-screen bg-background text-foreground pt-24 pb-16">
    <div class="container mx-auto px-4">
      <div class="mb-8 flex items-center justify-between">
        <div>
          <h1 class="text-[28px] font-bold tracking-tight">{{ t('gptRecharge.title') }}</h1>
          <p class="mt-1 text-sm text-muted-foreground">{{ t('gptRecharge.subtitle') }}</p>
        </div>
        <Button as-child variant="link" class="h-auto p-0 text-sm font-normal text-muted-foreground hover:text-foreground">
          <router-link to="/recharge">{{ t('gptRecharge.continueRecharge') }}</router-link>
        </Button>
      </div>

      <!-- 跨设备 / 无参数：联系方式 + 找回码找回 -->
      <section v-if="viewState === 'recover'" class="theme-float rounded-[22px] bg-card p-5 md:p-6 max-w-xl">
        <h2 class="mb-2 text-lg font-bold">{{ t('gptRecharge.recoverTitle') }}</h2>
        <p class="mb-4 text-xs text-muted-foreground">{{ t('gptRecharge.recoverHint') }}</p>
        <div class="grid grid-cols-1 gap-4">
          <Input
            v-model="recoverForm.contact"
            type="text"
            class="h-11"
            :placeholder="t('gptRecharge.recoverContactPlaceholder')"
            :disabled="recovering"
          />
          <Input
            v-model="recoverForm.code"
            type="text"
            class="h-11"
            :placeholder="t('gptRecharge.codePlaceholder')"
            :disabled="recovering"
          />
        </div>
        <Alert v-if="recoverError" variant="destructive" class="mt-4">
          <AlertDescription>{{ recoverError }}</AlertDescription>
        </Alert>
        <div class="mt-5">
          <Button class="font-bold" :disabled="recovering" @click="handleRecover">
            {{ recovering ? t('gptRecharge.recovering') : t('gptRecharge.recoverButton') }}
          </Button>
        </div>
      </section>

      <div v-else-if="viewState === 'loading'" class="theme-skeleton h-40 rounded-[22px]"></div>

      <div v-else-if="viewState === 'empty'" class="theme-float rounded-[22px] bg-card p-12 text-center">
        <p class="text-muted-foreground">{{ t('gptRecharge.notFound') }}</p>
      </div>

      <section v-else-if="viewState === 'error'" class="theme-float rounded-[22px] bg-card p-12 text-center">
        <Alert variant="destructive">
          <AlertDescription>{{ error }}</AlertDescription>
        </Alert>
      </section>

      <!-- 订单详情 -->
      <template v-else-if="order">
        <div class="theme-float rounded-[22px] bg-card p-5 md:p-6">
          <div class="flex flex-col gap-4 md:flex-row md:items-start md:justify-between">
            <div>
              <div class="text-xs text-muted-foreground">{{ t('gptRecharge.orderNo') }}</div>
              <div class="mt-1 text-sm font-semibold">{{ order.order_no }}</div>
              <div class="mt-2 text-xs text-muted-foreground">
                {{ t('gptRecharge.plan') }}：{{ order.sku_code }}
              </div>
              <div v-if="order.expires_at" class="mt-1 text-xs text-muted-foreground">
                {{ t('gptRecharge.expiresAt') }}：{{ formatDate(order.expires_at) }}
              </div>
            </div>
            <div class="flex flex-col items-start gap-2 md:items-end">
              <div class="text-xs text-muted-foreground">{{ t('gptRecharge.amount') }}</div>
              <div class="text-lg font-bold">{{ formatMoney(order.amount, order.currency) }}</div>
              <Badge :variant="stageVariant" size="sm">{{ t(stageKey) }}</Badge>
            </div>
          </div>
        </div>

        <Alert v-if="isClosed" class="mt-6">
          <AlertDescription>{{ t('gptRecharge.orderClosed') }}</AlertDescription>
        </Alert>

        <!-- 一次性找回码（仅显示一次） -->
        <section v-if="recoveryCode" class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <h2 class="mb-2 text-base font-bold">{{ t('gptRecharge.recoveryCodeTitle') }}</h2>
          <p class="mb-3 text-xs text-muted-foreground">{{ t('gptRecharge.recoveryCodeHint') }}</p>
          <div class="flex flex-wrap items-center gap-3">
            <code class="rounded-md bg-muted px-3 py-2 text-sm break-all">{{ recoveryCode }}</code>
            <Button type="button" variant="outline" size="sm" @click="copyRecoveryCode">
              {{ copied ? t('gptRecharge.copied') : t('gptRecharge.copy') }}
            </Button>
          </div>
        </section>

        <div class="mt-6 flex flex-wrap gap-3">
          <Button
            v-if="can('pay')"
            class="font-bold"
            :disabled="acting"
            @click="handlePay"
          >
            {{ acting ? t('gptRecharge.paying') : t('gptRecharge.payButton') }}
          </Button>
          <Button v-if="can('recheck')" type="button" variant="outline" :disabled="acting" @click="handleRecheck">
            {{ t('gptRecharge.recheck') }}
          </Button>
          <Button
            v-if="can('issue_recovery_code')"
            type="button"
            variant="outline"
            :disabled="acting"
            @click="handleIssueRecoveryCode"
          >
            {{ t('gptRecharge.saveOrderInfo') }}
          </Button>
        </div>

        <!-- 授权 / 目标账号确认 -->
        <section v-if="can('preview_grant') || can('confirm_grant')" class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <h2 class="mb-3 text-base font-bold">{{ t('gptRecharge.grantTitle') }}</h2>
          <div v-if="grantTarget" class="mb-3 text-sm">
            {{ t('gptRecharge.targetPreview') }}：<span class="font-semibold">{{ grantTarget }}</span>
          </div>
          <div class="flex flex-wrap gap-3">
            <Button v-if="can('preview_grant')" type="button" variant="outline" :disabled="acting" @click="handlePreviewGrant">
              {{ t('gptRecharge.previewButton') }}
            </Button>
            <Button v-if="can('confirm_grant')" type="button" :disabled="acting || !grantTarget" @click="handleConfirmGrant">
              {{ t('gptRecharge.confirmGrant') }}
            </Button>
            <Button v-if="can('change_account')" type="button" variant="outline" :disabled="acting" @click="handleChangeAccount">
              {{ t('gptRecharge.changeAccount') }}
            </Button>
          </div>
        </section>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge, type BadgeVariants } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { usePageSeo } from '../composables/usePageSeo'
import { gptRechargeAPI, type RechargeOrderSummary } from '../api'
import { copyText } from '../utils/clipboard'
import {
  buyerStage,
  resolveRechargeLookup,
  resolveRechargeStage,
  type RechargeStageKey,
} from '../utils/rechargeStage'

const { t } = useI18n()
const route = useRoute()

usePageSeo({
  title: () => t('gptRecharge.title'),
  noindex: () => true,
})

type ViewState = 'loading' | 'recover' | 'detail' | 'empty' | 'error'

const viewState = ref<ViewState>('loading')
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
const stageVariant = computed<BadgeVariants['variant']>(() => {
  const map: Record<RechargeStageKey, BadgeVariants['variant']> = {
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
  return err?.message || t('gptRecharge.errors.generic')
}

const loadOrder = async (orderNo: string) => {
  viewState.value = 'loading'
  error.value = ''
  try {
    const response = await gptRechargeAPI.getOrder(orderNo)
    order.value = (response.data.data as RechargeOrderSummary) ?? null
    viewState.value = order.value ? 'detail' : 'empty'
    if (order.value && !isClosed.value) startPolling()
  } catch (err: any) {
    error.value = resolveErrorMessage(err)
    viewState.value = 'error'
  }
}

const handleRecover = async () => {
  recoverError.value = ''
  if (!recoverForm.value.contact.trim() || !recoverForm.value.code.trim()) {
    recoverError.value = t('gptRecharge.contactRequired')
    return
  }
  recovering.value = true
  try {
    const response = await gptRechargeAPI.recover({
      contact: recoverForm.value.contact.trim(),
      code: recoverForm.value.code.trim(),
    })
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
    const response = await gptRechargeAPI.pay(order.value.order_no)
    const data = response.data.data || {}
    const payUrl: string = data.pay_url || data.pay_link || ''
    // 支付入口只作跳转入口；付款事实以服务端订单状态为准，不从跳转参数解锁
    if (payUrl) window.open(payUrl, '_blank', 'noopener')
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
    await gptRechargeAPI.recheck(order.value.order_no)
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
    const response = await gptRechargeAPI.issueRecoveryCode(order.value.order_no)
    const data = response.data.data || {}
    recoveryCode.value = data.recovery_code || ''
  } catch (err: any) {
    error.value = resolveErrorMessage(err)
  } finally {
    acting.value = false
  }
}

const copyRecoveryCode = async () => {
  if (!recoveryCode.value) return
  await copyText(recoveryCode.value)
  copied.value = true
}

const handlePreviewGrant = async () => {
  if (!order.value) return
  acting.value = true
  try {
    const response = await gptRechargeAPI.previewGrant(order.value.order_no, {})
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
    await gptRechargeAPI.confirmGrant(order.value.order_no, {})
    grantTarget.value = ''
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
    await gptRechargeAPI.changeAccount(order.value.order_no, {})
    grantTarget.value = ''
    await reloadCurrent()
  } catch (err: any) {
    error.value = resolveErrorMessage(err)
  } finally {
    acting.value = false
  }
}

const reloadCurrent = async () => {
  if (order.value) await loadOrder(order.value.order_no)
}

const startPolling = () => {
  stopPolling()
  pollTimer = setInterval(reloadCurrent, 15000)
}

const stopPolling = () => {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

onMounted(() => {
  const lookup = resolveRechargeLookup(route.query as Record<string, unknown>, route.params as Record<string, unknown>)
  if (lookup.kind === 'direct' && lookup.orderNo) {
    void loadOrder(lookup.orderNo)
  } else {
    viewState.value = 'recover'
  }
})

onUnmounted(stopPolling)
</script>
