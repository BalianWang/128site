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
        <!-- 单号失效（换设备 / 旧链接）时同样要能回到找回入口。 -->
        <Button class="mt-4 font-bold" variant="outline" @click="goRecover">
          {{ t('gptRecharge.recoverTitle') }}
        </Button>
      </div>

      <section v-else-if="viewState === 'error'" class="theme-float rounded-[22px] bg-card p-12 text-center">
        <Alert variant="destructive">
          <AlertDescription>{{ error }}</AlertDescription>
        </Alert>
        <!-- 单号失效 / 换设备的买家在这里也得有出口：不然只有一个错误提示，没有找回入口。 -->
        <Button class="mt-4 font-bold" variant="outline" @click="goRecover">
          {{ t('gptRecharge.recoverTitle') }}
        </Button>
      </section>

      <!-- 订单详情 -->
      <template v-else-if="order">
        <div class="theme-float rounded-[22px] bg-card p-5 md:p-6">
          <div class="flex flex-col gap-4 md:flex-row md:items-start md:justify-between">
            <div>
              <div class="text-xs text-muted-foreground">{{ t('gptRecharge.orderNo') }}</div>
              <div class="mt-1 flex flex-wrap items-center gap-2">
                <span data-testid="order-no" class="text-sm font-semibold break-all">{{ order.order_no }}</span>
                <button
                  type="button"
                  data-testid="copy-order-no"
                  class="text-xs text-muted-foreground underline underline-offset-4 hover:text-foreground"
                  @click="onCopyOrderNo"
                >
                  {{ orderCopied ? t('gptRecharge.copied') : t('gptRecharge.orderNoCopy') }}
                </button>
              </div>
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
              <div class="flex flex-wrap items-center gap-2">
                <Badge :variant="stageVariant" size="sm">{{ t(stageKey) }}</Badge>
                <!-- 支付态独立展示：充值进度未知或停在待授权时，买家仍能确认钱是否已到账 -->
                <Badge variant="neutral" size="sm">{{ t(paymentKey) }}</Badge>
              </div>
            </div>
          </div>
        </div>

        <!-- 主链路支付发起失败回落：订单已生成，提示可点「去支付」重试；不自动重发支付。 -->
        <Alert v-if="payFailedNotice" class="mt-6">
          <AlertDescription>{{ payFailedNotice }}</AlertDescription>
        </Alert>

        <!-- 非成功态出口：中立原因说明 + 下一步 + 可点客服入口；阶段/支付态均来自后端真实下发。 -->
        <section v-if="exitState" data-testid="order-exit" class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <Alert>
            <AlertDescription>
              <p data-testid="exit-reason">{{ exitReason }}</p>
              <p class="mt-2" data-testid="exit-next">{{ exitNext }}</p>
            </AlertDescription>
          </Alert>
          <div data-testid="order-contact" class="mt-4">
            <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <ContactEntryCard
                channel="qq"
                :title="t('contactQr.qq')"
                :subtitle="t('contactQr.qqSubtitle')"
                @open="openDialog('qq')"
              />
              <ContactEntryCard
                channel="wechat"
                :title="t('contactQr.wechat')"
                :subtitle="t('contactQr.wechatSubtitle')"
                @open="openDialog('wechat')"
              />
            </div>
            <div class="mt-3 flex flex-wrap items-center gap-3">
              <a
                v-if="contactEmail"
                :href="`mailto:${contactEmail}`"
                class="text-sm text-primary underline underline-offset-4 hover:opacity-80"
              >
                {{ t('footer.email') }}
              </a>
              <a
                v-if="contactSupportUrl"
                :href="contactSupportUrl"
                :target="contactSupportUrl.startsWith('https://') ? '_blank' : undefined"
                rel="noopener noreferrer"
                class="text-sm text-primary underline underline-offset-4 hover:opacity-80"
              >
                {{ t('footer.supportUrl') }}
              </a>
              <router-link to="/about" class="text-sm text-primary underline underline-offset-4 hover:opacity-80">
                {{ t('gptRecharge.contactAbout') }}
              </router-link>
            </div>
          </div>
        </section>

        <!-- 动作级失败提示（缺陷 N21）：详情已渲染时订单级 error 不会显示，
             支付 / 重新查询 / 发找回码 / 补交 / 销毁凭据失败必须在这里给回执和重试出口。 -->
        <Alert v-if="actionError" variant="destructive" class="mt-6">
          <AlertDescription>
            <div class="flex flex-wrap items-center justify-between gap-3">
              <span>{{ actionError }}</span>
              <!-- 动作已被撤销（actionUnavailable）时不再给重试按钮：留着只会点了没反应 -->
              <Button
                v-if="lastFailedAction"
                type="button"
                variant="outline"
                size="sm"
                :disabled="acting"
                @click="retryLastAction"
              >
                {{ t('gptRecharge.actionRetry') }}
              </Button>
            </div>
          </AlertDescription>
        </Alert>

        <!-- 一次性找回码（仅显示一次） -->
        <section v-if="recoveryCode" class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <h2 class="mb-2 text-base font-bold">{{ t('gptRecharge.recoveryCodeTitle') }}</h2>
          <p class="mb-3 text-xs text-muted-foreground">{{ t('gptRecharge.recoveryCodeHint') }}</p>
          <div class="flex flex-wrap items-center gap-3">
            <code class="rounded-md bg-muted px-3 py-2 text-sm break-all">{{ recoveryCode }}</code>
            <Button type="button" variant="outline" size="sm" @click="onCopyRecoveryCode">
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

        <!-- 补交会话：待授权 / 会话过期类人工复核单，由后端动作词表放行；其余冻结态不渲染。 -->
        <section v-if="can('attach_session')" class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <h2 class="mb-2 text-base font-bold">{{ t('gptRecharge.attachTitle') }}</h2>
          <p class="mb-3 text-xs text-muted-foreground">{{ t('gptRecharge.attachHint') }}</p>
          <Textarea
            v-model="sessionText"
            class="min-h-[120px]"
            autocomplete="off"
            spellcheck="false"
            :placeholder="t('gptRecharge.sessionPlaceholder')"
            :disabled="acting"
          />
          <div class="mt-4 flex flex-wrap items-center gap-3">
            <Button class="font-bold" :disabled="acting" @click="handleAttach">
              {{ acting ? t('gptRecharge.buying') : t('gptRecharge.attachButton') }}
            </Button>
            <Button
              v-if="canDestroy"
              type="button"
              variant="outline"
              :disabled="acting"
              @click="handleDestroy"
            >
              {{ t('gptRecharge.destroyButton') }}
            </Button>
          </div>
        </section>

        <!-- 网关尚未给出可用入口时的中性提示（不走订单级 error，刷新订单不会把它清掉） -->
        <div
          v-if="payNotice"
          class="theme-float mt-4 rounded-[22px] border border-amber-300/60 bg-amber-50/60 p-4 text-sm text-amber-900"
        >
          {{ payNotice }}
        </div>

        <!-- 网关只返回二维码时在本页展示，避免"点了没反应" -->
        <div v-if="payQRCode" class="theme-float mt-4 rounded-[22px] bg-card p-5 md:p-6">
          <p class="mb-3 text-sm font-semibold text-foreground">{{ t('gptRecharge.payQrTip') }}</p>
          <div class="flex items-center justify-center">
            <img :src="payQRCodeImage" alt="支付二维码" class="h-52 w-52 object-contain" />
          </div>
          <p class="mt-3 text-xs break-all text-muted-foreground">{{ payQRCode }}</p>
        </div>

        <!-- 通用帮助入口：在途 / 成功态也保留一条可点的人工通道，不只依赖找回码。 -->
        <section class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <h2 class="mb-3 text-base font-bold">{{ t('gptRecharge.contactBlockTitle') }}</h2>
          <div data-testid="order-contact-help">
            <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <ContactEntryCard
                channel="qq"
                :title="t('contactQr.qq')"
                :subtitle="t('contactQr.qqSubtitle')"
                @open="openDialog('qq')"
              />
              <ContactEntryCard
                channel="wechat"
                :title="t('contactQr.wechat')"
                :subtitle="t('contactQr.wechatSubtitle')"
                @open="openDialog('wechat')"
              />
            </div>
            <div class="mt-3 flex flex-wrap items-center gap-3">
              <a
                v-if="contactEmail"
                :href="`mailto:${contactEmail}`"
                class="text-sm text-primary underline underline-offset-4 hover:opacity-80"
              >
                {{ t('footer.email') }}
              </a>
              <a
                v-if="contactSupportUrl"
                :href="contactSupportUrl"
                :target="contactSupportUrl.startsWith('https://') ? '_blank' : undefined"
                rel="noopener noreferrer"
                class="text-sm text-primary underline underline-offset-4 hover:opacity-80"
              >
                {{ t('footer.supportUrl') }}
              </a>
              <router-link to="/about" class="text-sm text-primary underline underline-offset-4 hover:opacity-80">
                {{ t('gptRecharge.contactAbout') }}
              </router-link>
            </div>
          </div>
        </section>

      </template>

      <ContactQrDialog v-model="dialogOpen" :channel="dialogChannel" />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import ContactEntryCard from '@/components/ContactEntryCard.vue'
import ContactQrDialog from '@/components/ContactQrDialog.vue'
import { usePageSeo } from '../composables/usePageSeo'
import { useRechargeOrder } from '../composables/useRechargeOrder'
import { useFooterConfig } from '../composables/useFooterConfig'
import { gptRechargeAPI } from '../api'
import { useAppStore } from '../stores/app'
import { copyText } from '../utils/clipboard'
import { normalizeRechargePayment, normalizeRechargeStage } from '../utils/rechargeStage'
import QRCode from 'qrcode'

const { t } = useI18n()
const appStore = useAppStore()
const route = useRoute()
const router = useRouter()

usePageSeo({
  title: () => t('gptRecharge.title'),
  noindex: () => true,
})

const {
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
  canDestroy,
  payQRCode,
  payNotice,
  payFailedNotice,
  stageKey,
  stageVariant,
  paymentKey,
  can,
  formatMoney,
  formatDate,
  init,
  handleRecover,
  handlePay,
  handleRecheck,
  handleIssueRecoveryCode,
  handleAttach,
  handleDestroy,
  retryLastAction,
  stopPolling,
} = useRechargeOrder({
  api: gptRechargeAPI,
  t,
  query: route.query as Record<string, unknown>,
  params: route.params as Record<string, unknown>,
  locale: appStore.locale,
  // 支付跳转与主链路一致：同标签页交给支付宝页面渲染，不开新标签。
  openUrl: (url: string) => {
    window.location.assign(url)
  },
  // 找回成功后换到正式详情地址（不换的话刷新会退回找回表单，而码已消费）。
  replaceUrl: (orderNo: string) => {
    void router.replace(`/recharge/orders/${encodeURIComponent(orderNo)}`)
  },
})

// 二维码内容由网关给出，本地渲染成图片；无内容时 img 不渲染。
const payQRCodeImage = ref('')
watch(payQRCode, async (value) => {
  payQRCodeImage.value = ''
  if (!value) return
  try {
    payQRCodeImage.value = await QRCode.toDataURL(value, { margin: 1, width: 320 })
  } catch {
    payQRCodeImage.value = ''
  }
}, { immediate: true })

const goRecover = () => {
  void router.replace('/recharge/recover')
}

const onCopyRecoveryCode = async () => {
  if (!recoveryCode.value) return
  await copyText(recoveryCode.value)
  copied.value = true
}

// —— 非成功态出口：阶段/支付态只取后端真实下发值，前端不造进度、不补冻结原因。 ——
type ExitState = 'closed' | 'refunded' | 'manual_review' | 'refund_pending' | 'unknown' | 'payment_canceled'

const exitState = computed<ExitState | null>(() => {
  const stage = normalizeRechargeStage(order.value?.stage ?? '')
  const payment = normalizeRechargePayment(order.value?.payment_status ?? '')
  switch (stage) {
    case 'closed':
      return 'closed'
    case 'refunded':
      return 'refunded'
    case 'manual_review':
      return 'manual_review'
    case 'refund_pending':
      return 'refund_pending'
    case 'unknown':
      return 'unknown'
    case 'pending_payment':
      return payment === 'canceled' ? 'payment_canceled' : null
    default:
      return null
  }
})

const exitReason = computed(() =>
  exitState.value ? t(`gptRecharge.exit.${exitState.value}.reason`) : '',
)
const exitNext = computed(() =>
  exitState.value ? t(`gptRecharge.exit.${exitState.value}.next`) : '',
)

// 订单号一键复制（与找回码复制相互独立）。
const orderCopied = ref(false)
const onCopyOrderNo = async () => {
  if (!order.value?.order_no) return
  await copyText(order.value.order_no)
  orderCopied.value = true
}

// 联系入口：配置项（邮箱 / 在线客服）可选；QQ / 微信卡片与站内联系页兜底，不依赖配置一定有值。
const { contact } = useFooterConfig()
const contactEmail = computed(() => contact.value?.email ?? '')
const contactSupportUrl = computed(() => contact.value?.support_url ?? '')

const dialogOpen = ref(false)
const dialogChannel = ref<'qq' | 'wechat'>('qq')
const openDialog = (channel: 'qq' | 'wechat') => {
  dialogChannel.value = channel
  dialogOpen.value = true
}

onMounted(init)
onUnmounted(stopPolling)
</script>
