<template>
  <div class="flex flex-col items-center justify-center rounded-xl border border-border bg-card p-4 text-center">
    <template v-if="showQR">
      <div class="mb-3 text-sm text-muted-foreground">{{ t('gptRecharge.payQrTip') }}</div>
      <div class="aspect-square w-full max-w-[240px] overflow-hidden rounded-lg bg-white p-2">
        <img :src="qrImageUrl" alt="QR Code" class="h-full w-full object-contain" />
      </div>
      <div class="mt-3 space-y-1 text-xs text-muted-foreground">
        <div v-if="showQrWindowCountdown">
          {{ t('payment.qrWindowHint', { minutes: qrWindowMinutes }) }}
          <span class="ml-1 font-medium tabular-nums text-foreground">{{ qrCountdownText }}</span>
        </div>
        <div v-if="showOrderCountdown">
          {{ t('payment.countdownLabel') }}：
          <span class="font-medium tabular-nums text-foreground">{{ orderCountdownText }}</span>
        </div>
      </div>
      <button
        v-if="payUrl"
        type="button"
        class="mt-3 text-xs font-medium text-primary underline-offset-2 hover:underline"
        @click="emit('open-link')"
      >
        {{ t('payment.qrFallbackLink') }}
      </button>
    </template>

    <div v-else-if="orderExpired" class="flex flex-col items-center gap-2 py-4">
      <h3 class="text-base font-semibold text-foreground">{{ t('payment.qrExpiredTitle') }}</h3>
      <p class="max-w-sm text-sm text-muted-foreground">{{ t('payment.qrExpiredDesc') }}</p>
      <Button type="button" variant="outline" @click="emit('reorder')">
        {{ t('payment.reorder') }}
      </Button>
    </div>

    <div v-else-if="qrDisplayExpired" class="flex flex-col items-center gap-2 py-4">
      <h3 class="text-base font-semibold text-foreground">{{ t('payment.qrRefreshTitle') }}</h3>
      <p class="max-w-sm text-sm text-muted-foreground">{{ t('payment.qrRefreshDesc') }}</p>
      <Button type="button" :disabled="refreshing" @click="emit('refresh')">
        {{ t('payment.qrRefreshAction') }}
      </Button>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { getActivePinia } from 'pinia'
import { useI18n } from 'vue-i18n'
import QRCode from 'qrcode'
import { Button } from '@/components/ui/button'
import { useAppStore } from '../stores/app'
import { formatQRCountdown, QR_DISPLAY_WINDOW_MS, resolveQRDisplayDeadline } from '../utils/paymentQRWindow'

const props = defineProps<{
  qrContent: string
  payUrl?: string
  paymentCreatedAt?: string | null
  orderExpiresAt?: string | null
  refreshing?: boolean
}>()

const emit = defineEmits<{
  (e: 'refresh'): void
  (e: 'open-link'): void
  (e: 'reorder'): void
}>()

const { t } = useI18n()
const appStore = getActivePinia() ? useAppStore() : null
const currentTime = () => appStore ? appStore.getServerTime() : Date.now()
const now = ref(currentTime())
let timer: ReturnType<typeof setInterval> | null = null

const qrImageUrl = ref('')
let qrRenderVersion = 0

const renderQRCodeImage = async () => {
  const content = String(props.qrContent || '').trim()
  const version = ++qrRenderVersion
  if (!content) {
    qrImageUrl.value = ''
    return
  }
  if (content.startsWith('data:image/')) {
    qrImageUrl.value = content
    return
  }
  if (/^https?:\/\/.+\.(png|jpe?g|gif|webp|svg)(\?.*)?$/i.test(content)) {
    qrImageUrl.value = content
    return
  }
  try {
    const dataUrl = await QRCode.toDataURL(content, { width: 320, margin: 1, errorCorrectionLevel: 'M' })
    if (version !== qrRenderVersion) return
    qrImageUrl.value = dataUrl
  } catch {
    if (version !== qrRenderVersion) return
    qrImageUrl.value = ''
  }
}

watch(() => props.qrContent, () => { void renderQRCodeImage() }, { immediate: true })

const qrDisplayDeadlineMs = computed(() =>
  resolveQRDisplayDeadline(props.paymentCreatedAt, props.orderExpiresAt),
)
const qrRemainingMs = computed(() =>
  qrDisplayDeadlineMs.value === null ? null : qrDisplayDeadlineMs.value - now.value,
)
const qrWindowMinutes = computed(() => Math.round(QR_DISPLAY_WINDOW_MS / 60_000))
const qrCountdownText = computed(() => formatQRCountdown(qrRemainingMs.value))
const showQrWindowCountdown = computed(() => qrDisplayDeadlineMs.value !== null)
const qrDisplayExpired = computed(() => (
  qrDisplayDeadlineMs.value !== null
  && qrRemainingMs.value !== null
  && qrRemainingMs.value <= 0
))

const orderExpiresAtMs = computed(() => {
  const raw = props.orderExpiresAt
  if (!raw) return null
  const parsed = Date.parse(raw)
  return Number.isFinite(parsed) && parsed > 0 ? parsed : null
})
const orderRemainingMs = computed(() =>
  orderExpiresAtMs.value === null ? null : orderExpiresAtMs.value - now.value,
)
const orderExpired = computed(() =>
  orderRemainingMs.value !== null && orderRemainingMs.value <= 0,
)
const orderCountdownText = computed(() => formatQRCountdown(orderRemainingMs.value))
const showOrderCountdown = computed(() => orderExpiresAtMs.value !== null)

const showQR = computed(() => (
  Boolean(String(props.qrContent || '').trim())
  && Boolean(qrImageUrl.value)
  && !qrDisplayExpired.value
  && !orderExpired.value
))

onMounted(() => {
  timer = setInterval(() => {
    now.value = currentTime()
  }, 1000)
})

onUnmounted(() => {
  if (timer) {
    clearInterval(timer)
    timer = null
  }
})
</script>
