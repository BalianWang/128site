<template>
  <div class="min-h-screen bg-background text-foreground pt-24 pb-16">
    <div class="container mx-auto px-4">
      <div class="mb-6 flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
        <div>
          <h1 class="t-display flex flex-wrap items-center gap-3">
            {{ t('payment.title') }}
            <router-link :to="backLink" class="theme-pill-link tracking-normal">{{ t('payment.backToOrders') }}<ChevronRight class="h-3.5 w-3.5" aria-hidden="true" /></router-link>
          </h1>
          <p class="t-body mt-1 text-muted-foreground">{{ t('payment.subtitle') }}</p>
        </div>
        <CheckoutSteps plain class="w-full sm:w-[26rem]" current-step="payment" />
      </div>

      <!-- Loading Skeleton -->
      <div v-if="loading" class="space-y-6">
        <div class="space-y-4 rounded-[6px] border border-hairline bg-card p-5 md:p-6">
          <div class="flex items-center justify-between gap-4">
            <div class="space-y-2">
              <div class="h-5 w-40 rounded theme-skeleton"></div>
              <div class="h-3 w-56 rounded theme-skeleton"></div>
            </div>
            <div class="h-7 w-20 rounded-full theme-skeleton"></div>
          </div>
          <div class="grid grid-cols-1 lg:grid-cols-3 gap-6 pt-4 border-t">
            <div class="lg:col-span-2 space-y-3">
              <div class="w-full max-w-[260px] aspect-square rounded-xl theme-skeleton mx-auto lg:mx-0"></div>
              <div class="h-3 w-48 rounded theme-skeleton"></div>
            </div>
            <div class="space-y-3">
              <div class="h-4 w-24 rounded theme-skeleton"></div>
              <div class="h-4 w-32 rounded theme-skeleton"></div>
              <div class="h-4 w-28 rounded theme-skeleton"></div>
            </div>
          </div>
        </div>
      </div>

      <div v-else-if="showGuestAuthForm"
        class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
        <h2 class="mb-2 t-heading-s">{{ t('payment.guestAuthTitle') }}</h2>
        <p class="text-xs text-muted-foreground mb-4">{{ t('payment.guestAuthHint') }}</p>
        <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
          <Input v-model="guestAuth.email" type="email"
            class="h-11"
            :placeholder="t('guestOrders.emailPlaceholder')" />
          <Input v-model="guestAuth.order_password" type="password"
            class="h-11"
            :placeholder="t('guestOrders.passwordPlaceholder')" />
        </div>
        <Alert v-if="guestAuthError" variant="destructive" class="mt-4">
          <AlertDescription>{{ guestAuthError }}</AlertDescription>
        </Alert>
        <Button size="lg" class="mt-4 px-6" @click="handleGuestAuthSubmit">
          {{ t('payment.guestAuthSubmit') }}
        </Button>
      </div>

      <EmptyState
        v-else-if="!order"
        icon="alert"
        :title="t('payment.orderNotFound')"
        :action-label="t('payment.backToOrders')"
        :action-to="backLink"
      />

      <div v-else-if="showResultView" class="space-y-6">
        <div class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
          <div class="flex flex-col md:flex-row md:items-center md:justify-between gap-4">
            <div>
              <h2 class="t-heading-m text-foreground">{{ paymentResultTitle }}</h2>
              <p class="text-sm text-muted-foreground mt-1">{{ paymentGuideTip }}</p>
              <div class="mt-2 text-xs text-muted-foreground">
                {{ t('payment.methodLabel') }}：{{ resultChannelName }}
              </div>
            </div>
            <div class="flex flex-wrap items-center gap-2">
              <Button variant="secondary"  :disabled="loading" @click="handleRefresh">
                {{ t('payment.refreshStatus') }}
              </Button>
              <Button variant="secondary"  @click="handleChangePaymentMethod">
                {{ t('payment.changeMethod') }}
              </Button>
            </div>
          </div>

          <div class="mt-6 grid grid-cols-1 lg:grid-cols-3 gap-6">
            <div class="lg:col-span-2 space-y-4">
              <div v-if="showQRCode || showQRExpired"
                class="relative flex flex-col items-center justify-center rounded-[6px] border border-hairline p-4 text-center sm:p-6">
                <div v-if="showQRCode" class="contents">
                  <div class="text-sm text-muted-foreground mb-4">{{ paymentGuideTitle }}</div>
                  <div class="aspect-square w-full max-w-[280px] overflow-hidden rounded-[6px] bg-white p-2 sm:max-w-[240px]">
                    <img :src="qrImageUrl" alt="QR Code" class="w-full h-full object-contain" />
                  </div>
                  <div v-if="qrUsingPayLinkFallback" class="mt-3 text-xs text-muted-foreground">
                    {{ t('payment.qrFallbackHint') }}
                  </div>
                  <div v-if="showQrWindowCountdown" class="mt-3 text-xs text-muted-foreground">
                    {{ t('payment.qrWindowHint', { minutes: qrWindowMinutes }) }}
                    <span class="ml-1 tabular-nums font-medium text-foreground">{{ qrCountdownText }}</span>
                  </div>
                  <button
                    v-if="payLink && paymentPresentationMode === 'qr'"
                    type="button"
                    class="mt-3 text-xs font-medium text-primary underline-offset-2 hover:underline"
                    @click="handleOpenPayLink"
                  >
                    {{ t('payment.qrFallbackLink') }}
                  </button>
                  <div v-if="hasCryptoPaymentDetails" class="mt-4 w-full max-w-xl space-y-2 rounded-[6px] border border-hairline bg-card p-3 text-left">
                    <div
                      v-for="item in cryptoPaymentDetails"
                      :key="item.key"
                      class="flex flex-col gap-1 border-b pb-2 last:border-b-0 last:pb-0 sm:flex-row sm:items-start sm:justify-between sm:gap-4"
                    >
                      <span class="shrink-0 text-xs text-muted-foreground">{{ item.label }}</span>
                      <span class="min-w-0 text-sm font-semibold text-foreground break-all sm:text-right">
                        {{ item.value }}
                        <span v-if="item.detail" class="ml-1 font-normal text-muted-foreground">({{ item.detail }})</span>
                      </span>
                    </div>
                    <div v-if="cryptoWalletAddress" class="flex flex-wrap items-center justify-end gap-2 pt-1">
                      <Button variant="secondary" size="sm"  @click="handleCopyWalletAddress">
                        {{ t('payment.copyWalletAddress') }}
                      </Button>
                      <span v-if="walletAddressCopied" class="text-xs text-success">{{ t('payment.copied') }}</span>
                    </div>
                  </div>
                </div>

                <div
                  v-if="showQRExpired"
                  class="absolute inset-0 z-10 flex flex-col items-center justify-center gap-3 rounded-[6px] bg-card/95 p-6"
                >
                  <h3 class="text-base font-semibold text-foreground">{{ t('payment.qrRefreshTitle') }}</h3>
                  <p class="max-w-sm text-sm text-muted-foreground">{{ t('payment.qrRefreshDesc') }}</p>
                  <Button :disabled="submitting" @click="refreshQRCode">
                    {{ t('payment.qrRefreshAction') }}
                  </Button>
                </div>
              </div>

              <div v-else-if="showPayLink" class="rounded-[6px] border border-hairline p-6">
                <div class="text-sm text-muted-foreground mb-3">{{ t('payment.openPayLink') }}</div>
                <Button type="button" variant="default" class="h-11 px-5" @click="handleOpenPayLink">
                  <ExternalLink class="h-4 w-4" aria-hidden="true" />
                  {{ t('payment.openPayLink') }}
                </Button>
                <div v-if="openedPayWindow" class="mt-3 text-xs text-success">
                  {{ payLinkOpenedTip }}
                </div>
                <div v-if="showTelegramPayHint" class="mt-3 text-xs text-muted-foreground">
                  {{ t('payment.telegramExternalHint') }}
                </div>
                <div class="mt-3 flex flex-wrap items-center gap-2">
                  <Button type="button" variant="outline" size="sm"  @click="handleCopyPayLink">
                    <Copy class="h-4 w-4" aria-hidden="true" />
                    {{ t('payment.copyPayLink') }}
                  </Button>
                  <span v-if="copied" class="text-xs text-success">{{ t('payment.copied') }}</span>
                </div>
              </div>
            </div>

            <div class="space-y-4">
              <div class="rounded-[6px] border border-hairline p-4">
                <div class="text-xs text-muted-foreground">{{ t('payment.orderNo') }}</div>
                <div class="text-sm font-semibold text-foreground mt-1">{{ order.order_no }}</div>
                <div class="mt-3 text-xs text-muted-foreground">{{ t('payment.orderStatus') }}：{{ statusLabel(order.status) }}</div>
                <div class="mt-2 text-xs text-muted-foreground">
                  {{ t('payment.methodLabel') }}：{{ resultChannelName }}
                </div>
              </div>
              <PaymentAmountBreakdown
                class="border-0!"
                :order="order"
                :payment-result="paymentResult"
                :customer-fee-applied="customerFeeApplied"
                :customer-fee-amount-display="customerFeeAmountDisplay"
                :payable-amount-display="payableAmountDisplay"
                :wallet-paid-display="paymentWalletPaidDisplay"
                :online-pay-display="paymentOnlinePayDisplay"
                :show-countdown="showCountdown"
                :countdown-text="countdownText"
                :polling-active="pollingActive"
                :format-money="formatMoney"
                :format-discount-money="formatDiscountMoney"
                :has-discount-amount="hasDiscountAmount"
              />
              <div v-if="paymentResult.expires_at"
                class="rounded-2xl bg-secondary/60 p-4 text-xs text-muted-foreground">
                {{ t('payment.expiresAt') }}：{{ formatDate(paymentResult.expires_at) }}
              </div>
            </div>
          </div>
        </div>
      </div>

      <div v-else-if="orderExpired || orderCanceled" class="space-y-6">
        <div class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
          <div class="flex flex-col md:flex-row md:items-center md:justify-between gap-4">
            <div>
              <h2 class="t-heading-m text-foreground">
                {{ orderCanceled ? t('payment.orderCanceled') : t('payment.qrExpiredTitle') }}
              </h2>
              <p v-if="!orderCanceled" class="mt-1 text-sm text-muted-foreground">
                {{ t('payment.qrExpiredDesc') }}
              </p>
              <p class="text-sm text-muted-foreground mt-1">{{ order.order_no }}</p>
            </div>
            <div class="flex flex-wrap items-center gap-2">
              <Button as-child variant="default">
                <router-link :to="reorderLink">
                  {{ t('payment.reorder') }}
                </router-link>
              </Button>
              <Button as-child variant="secondary" >
                <router-link :to="backLink">
                  {{ t('payment.backToOrders') }}
                </router-link>
              </Button>
            </div>
          </div>
          <div class="mt-6 grid grid-cols-1 sm:grid-cols-3 gap-3 text-sm">
            <div class="rounded-[6px] border border-hairline p-3">
              <div class="text-xs text-muted-foreground">{{ t('payment.orderNo') }}</div>
              <div class="text-foreground tabular-nums mt-1">{{ order.order_no }}</div>
            </div>
            <div class="rounded-[6px] border border-hairline p-3">
              <div class="text-xs text-muted-foreground">{{ t('payment.orderStatus') }}</div>
              <div class="text-foreground tabular-nums mt-1">{{ statusLabel(order.status) }}</div>
            </div>
            <div class="rounded-[6px] border border-hairline p-3">
              <div class="text-xs text-muted-foreground">{{ t('orderDetail.amountTotal') }}</div>
              <div class="text-foreground tabular-nums mt-1">{{ formatMoney(order.total_amount, order.currency) }}</div>
            </div>
          </div>
        </div>
      </div>

      <div v-else class="grid grid-cols-1 lg:grid-cols-3 gap-5 lg:gap-6">
        <div class="lg:col-span-2 space-y-5">
          <div class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
            <h2 class="mb-4 t-heading-s">{{ t('payment.orderInfo') }}</h2>
            <div class="flex flex-col md:flex-row md:items-start md:justify-between gap-4">
              <div>
                <div class="text-xs text-muted-foreground">{{ t('payment.orderNo') }}</div>
                <div class="text-sm font-semibold text-foreground mt-1">{{ order.order_no }}</div>
              <div class="text-xs text-muted-foreground mt-2">{{ t('orderDetail.createdAtLabel') }}：{{
                  formatDate(order.created_at) }}</div>
            </div>
            <div class="w-full rounded-[6px] border border-hairline p-4 md:w-auto md:min-w-[280px]">
              <div class="text-xs text-muted-foreground md:text-right">{{ t('payment.payableAmountLabel') }}</div>
              <div class="t-heading-l t-num mt-1 md:text-right">{{ payableAmountDisplay }}</div>
              <div class="mt-4 space-y-2 text-xs">
                <div class="flex items-center justify-between gap-4">
                  <span class="text-muted-foreground">{{ t('orderDetail.amountTotal') }}</span>
                  <span class="font-semibold text-foreground">{{ formatMoney(order.total_amount, order.currency) }}</span>
                </div>
                <div v-if="showBalanceOption && useBalance" class="flex items-center justify-between gap-4">
                  <span class="text-muted-foreground">{{ t('payment.walletDeductLabel') }}</span>
                  <span class="font-medium text-foreground">{{ expectedWalletPaidDisplay }}</span>
                </div>
                <div v-if="showBalanceOption && useBalance" class="flex items-center justify-between gap-4">
                  <span class="text-muted-foreground">{{ t('payment.onlinePayLabel') }}</span>
                  <span class="font-medium text-foreground">{{ expectedOnlinePayDisplay }}</span>
                </div>
              </div>
              <div class="mt-4 border-t pt-3 text-xs">
                <div class="flex items-center justify-between gap-4">
                  <span class="text-muted-foreground">{{ t('payment.orderStatus') }}</span>
                  <span class="font-medium text-foreground">{{ statusLabel(order.status) }}</span>
                </div>
              </div>
            </div>
            </div>
            <div class="mt-4 grid grid-cols-1 sm:grid-cols-3 gap-3 text-sm">
              <div class="rounded-[6px] border border-hairline p-3">
                <div class="text-xs text-muted-foreground">{{ t('orderDetail.amountOriginal') }}</div>
                <div class="text-foreground tabular-nums mt-1">{{ formatMoney(order.original_amount,
                  order.currency) }}</div>
              </div>
              <div class="rounded-[6px] border border-hairline p-3">
                <div class="text-xs text-muted-foreground">{{ t('orderDetail.amountDiscount') }}</div>
                <div
                  class="t-num mt-1 text-foreground"
                  
                >
                  {{ formatDiscountMoney(order.discount_amount, order.currency) }}
                </div>
              </div>
              <div class="rounded-[6px] border border-hairline p-3">
                <div class="text-xs text-muted-foreground">{{ t('orderDetail.promotionDiscountLabel') }}</div>
                <div
                  class="t-num mt-1 text-foreground"
                  
                >
                  {{ formatDiscountMoney(order.promotion_discount_amount, order.currency) }}
                </div>
              </div>
              <div v-if="hasDiscountAmount(order.wholesale_discount_amount)" class="rounded-[6px] border border-hairline p-3">
                <div class="text-xs text-muted-foreground">{{ t('orderDetail.amountWholesaleDiscount') }}</div>
                <div class="t-num mt-1 text-foreground">
                  {{ formatDiscountMoney(order.wholesale_discount_amount, order.currency) }}
                </div>
              </div>
            </div>
            <div class="mt-3 text-sm text-muted-foreground">
              <span v-if="order.expires_at">{{ t('payment.expiresAt') }}：{{ formatDate(order.expires_at) }}</span>
            </div>
            <Badge
              v-if="showCountdown"
              :variant="countdownExpired ? 'danger' : 'success'"
              class="mt-3 gap-2"
            >
              <span>{{ t('payment.countdownLabel') }}</span>
              <span class="tabular-nums">{{ countdownText }}</span>
            </Badge>
            <div v-if="pollingActive" class="mt-3 text-xs text-muted-foreground">{{ t('payment.pollingHint') }}</div>
          </div>

          <div v-if="orderItems.length"
            class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
            <h2 class="mb-4 t-heading-s">{{ t('payment.itemsTitle') }}</h2>
            <div class="space-y-3 text-sm text-muted-foreground">
              <div v-for="(item, idx) in orderItems" :key="idx"
                class="flex flex-col md:flex-row md:items-center md:justify-between gap-2 border-b pb-3 last:border-b-0 last:pb-0">
                <div>
                  <div class="text-foreground font-medium">{{ getLocalizedText(item.title) }}</div>
                  <div class="text-xs text-muted-foreground mt-1">
                    {{ t('orderDetail.quantityLabel') }}：{{ item.quantity }} · {{ t('orderDetail.itemFulfillmentLabel') }}：{{
                      fulfillmentTypeLabelText(item.fulfillment_type) }}
                  </div>
                  <div v-if="orderItemSkuText(item)" class="text-xs text-muted-foreground mt-1">
                    {{ t('orderDetail.itemSkuLabel') }}：{{ orderItemSkuText(item) }}
                  </div>
                </div>
                <div class="text-[15px] font-bold tabular-nums text-foreground">
                  {{ formatMoney(item.total_price, order.currency) }}
                </div>
              </div>
            </div>
          </div>

          <div class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
            <h2 class="mb-4 t-heading-s">{{ t('payment.channelTitle') }}</h2>
            <div v-if="!configReady" class="text-sm text-muted-foreground">
              {{ t('common.loading') }}
            </div>
            <template v-else>
              <div
                v-if="showBalanceOption"
                class="mb-4 rounded-2xl bg-secondary/60 p-4"
              >
                <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                  <div>
                    <div class="text-xs text-muted-foreground">{{ t('payment.walletBalanceLabel') }}</div>
                    <div class="mt-1 text-sm font-semibold text-foreground">
                      {{ walletLoading ? t('common.loading') : walletBalanceDisplay }}
                    </div>
                  </div>
                  <label class="inline-flex items-center gap-2 text-xs text-muted-foreground">
                    <Checkbox v-model="useBalance" class="bg-card" :disabled="walletOnlyPayment" />
                    <span>{{ t('payment.useBalance') }}</span>
                  </label>
                </div>
                <div v-if="walletOnlyPayment" class="mt-3 text-xs text-warning">
                  {{ t('payment.walletOnlyHint') }}
                </div>
                <div v-if="useBalance" class="mt-3 space-y-1 text-xs text-muted-foreground">
                  <div>{{ t('payment.walletDeductLabel') }}：{{ expectedWalletPaidDisplay }}</div>
                  <div v-if="!walletOnlyPayment">{{ t('payment.onlinePayLabel') }}：{{ expectedOnlinePayDisplay }}</div>
                  <div v-if="walletOnlyPayment && expectedOnlinePayCents > 0" class="text-warning">
                    {{ t('payment.walletInsufficientHint') }}
                  </div>
                </div>
              </div>
              <div v-if="cachedPayment"
                class="mb-4 space-y-2 rounded-[6px] border border-warning/40 bg-warning/10 p-4 text-sm text-warning">
                <div class="font-semibold">{{ t('payment.cachedTitle') }}</div>
                <div>
                  {{ t('payment.cachedHint', {
                    channel: cachedChannelName,
                  }) }}
                </div>
                <div class="flex flex-wrap items-center gap-2">
                  <Button variant="secondary" size="sm"  @click="restoreCachedPayment">
                    {{ t('payment.useCached') }}
                  </Button>
                  <span class="text-xs opacity-80">
                    {{ t('payment.cachedCreateHint') }}
                  </span>
                </div>
              </div>
              <PaymentChannelSelector
                v-if="!walletOnlyPayment"
                :channels="channels"
                :model-value="selectedChannelId"
                :show-balance-option="showBalanceOption"
                ink
                :is-channel-disabled-for-amount="isChannelDisabledForAmount"
                :channel-amount-limit-hint="channelAmountLimitHint"
                @update:model-value="selectChannel($event)"
              />
            </template>
          </div>

          <div v-if="paymentResult"
            class="rounded-[6px] border border-hairline bg-card p-5 md:p-6">
            <h2 class="mb-4 t-heading-s">{{ t('payment.infoTitle') }}</h2>
            <div class="text-sm text-muted-foreground space-y-2">
              <div>{{ t('payment.methodLabel') }}：{{ resultChannelName }}</div>
              <div>{{ t('payment.interactionLabel') }}：{{ interactionLabel }}</div>
              <div v-if="paymentResult.expires_at">{{ t('payment.expiresAt') }}：{{ formatDate(paymentResult.expires_at)
                }}</div>
            </div>

            <div v-if="showQRCode" class="mt-6 grid grid-cols-1 md:grid-cols-2 gap-6 items-center">
              <div
                class="flex items-center justify-center rounded-[6px] border border-hairline p-4">
                <img :src="qrImageUrl" alt="QR Code" class="h-48 w-48 object-contain" />
              </div>
              <div class="text-sm text-muted-foreground space-y-3">
                <div class="text-foreground font-semibold">{{ paymentGuideTitle }}</div>
                <div>{{ paymentGuideTip }}</div>
                <div v-if="qrUsingPayLinkFallback" class="text-xs text-muted-foreground">
                  {{ t('payment.qrFallbackHint') }}
                </div>
                <div v-if="hasCryptoPaymentDetails" class="space-y-2 rounded-[6px] border border-hairline bg-card p-3">
                  <div
                    v-for="item in cryptoPaymentDetails"
                    :key="item.key"
                    class="flex flex-col gap-1 border-b pb-2 last:border-b-0 last:pb-0"
                  >
                    <span class="text-xs text-muted-foreground">{{ item.label }}</span>
                    <span class="min-w-0 font-semibold text-foreground break-all">
                      {{ item.value }}
                      <span v-if="item.detail" class="ml-1 font-normal text-muted-foreground">({{ item.detail }})</span>
                    </span>
                  </div>
                  <div v-if="cryptoWalletAddress" class="flex flex-wrap items-center gap-2 pt-1">
                    <Button variant="secondary" size="sm"  @click="handleCopyWalletAddress">
                      {{ t('payment.copyWalletAddress') }}
                    </Button>
                    <span v-if="walletAddressCopied" class="text-xs text-success">{{ t('payment.copied') }}</span>
                  </div>
                </div>
                <div v-if="paymentResult.pay_url" class="pt-2 flex flex-wrap items-center gap-2">
                  <Button type="button" variant="outline" size="sm"  @click="handleCopyPayLink">
                    <Copy class="h-4 w-4" aria-hidden="true" />
                    {{ t('payment.copyPayLink') }}
                  </Button>
                  <span v-if="copied" class="text-xs text-success">{{ t('payment.copied') }}</span>
                </div>
              </div>
            </div>

            <div v-if="showPayLink" class="mt-6 flex flex-col md:flex-row md:items-center gap-3">
              <Button type="button" variant="default" class="h-11 px-5" @click="handleOpenPayLink">
                <ExternalLink class="h-4 w-4" aria-hidden="true" />
                {{ t('payment.openPayLink') }}
              </Button>
              <Button type="button" variant="outline"  @click="handleCopyPayLink">
                <Copy class="h-4 w-4" aria-hidden="true" />
                {{ t('payment.copyPayLink') }}
              </Button>
              <div v-if="showTelegramPayHint" class="text-xs text-muted-foreground">
                {{ t('payment.telegramExternalHint') }}
              </div>
            </div>
          </div>
        </div>

        <div class="h-fit rounded-[6px] border border-hairline bg-card p-5 md:p-6 lg:sticky lg:top-24">
          <h2 class="mb-4 t-heading-s">{{ t('payment.actionTitle') }}</h2>
          <div v-if="showCountdown" class="text-xs text-muted-foreground mb-3">
            {{ t('payment.countdownLabel') }}：<span class="tabular-nums">{{ countdownText }}</span>
          </div>
          <Alert
            v-if="paymentAlert"
            :variant="pageAlertVariant(paymentAlert.level)"
            :class="['mb-4', pageAlertToneClass(paymentAlert.level)]"
          >
            <AlertDescription>{{ paymentAlert.message }}</AlertDescription>
          </Alert>

          <div
            v-if="selectedChannel"
            class="mb-4 rounded-[6px] border border-success/40 bg-success/10 p-3 text-xs text-success"
          >
            <div class="font-semibold">{{ t('payment.methodLabel') }}：{{ selectedChannelName }}</div>
          </div>
          <div
            v-else-if="!requiresOnlineChannel && !orderExpired && !orderCanceled"
            class="mb-4 rounded-[6px] border border-success/40 bg-success/10 p-3 text-xs text-success"
          >
            {{ t('payment.walletPayOnly') }}
          </div>
          <div
            v-else-if="walletOnlyPayment && expectedOnlinePayCents > 0 && !orderExpired && !orderCanceled"
            class="mb-4 rounded-[6px] border border-warning/40 bg-warning/10 p-3 text-xs text-warning"
          >
            {{ t('payment.walletInsufficientHint') }}
          </div>
          <div
            v-else-if="!walletOnlyPayment && requiresOnlineChannel && !orderExpired && !orderCanceled"
            class="mb-4 rounded-[6px] border border-warning/40 bg-warning/10 p-3 text-xs text-warning"
          >
            {{ t('payment.selectChannelError') }}
          </div>

          <Button size="xl" class="w-full" :disabled="!canSubmitPayment" @click="handlePayment">
            {{ submitting ? t('payment.submitting') : t('payment.submitButton') }}
          </Button>
          <Button variant="outline" size="xl" class="mt-2 w-full" :disabled="loading" @click="handleRefresh">
            {{ t('payment.refreshStatus') }}
          </Button>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { ChevronRight, Copy, ExternalLink } from 'lucide-vue-next'
import { pageAlertVariant, pageAlertToneClass } from '../utils/alerts'
import PaymentAmountBreakdown from '../components/payment/PaymentAmountBreakdown.vue'
import PaymentChannelSelector from '../components/payment/PaymentChannelSelector.vue'
import EmptyState from '../components/EmptyState.vue'
import CheckoutSteps from '../components/checkout/CheckoutSteps.vue'
import { Input } from '@/components/ui/input'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Badge } from '@/components/ui/badge'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { usePayment } from '../composables/usePayment'

const { t } = useI18n()

const {
  loading, submitting, order, paymentResult, selectedChannelId, copied, walletAddressCopied,
  openedPayWindow, cachedPayment, guestAuth, guestAuthError, walletLoading, useBalance,
  backLink, showGuestAuthForm, walletOnlyPayment, showBalanceOption, configReady, channels,
  selectedChannel, selectedChannelName, selectChannel, cachedChannelName, resultChannelName, interactionLabel,
  paymentResultTitle, paymentGuideTitle, paymentGuideTip, payLink, paymentPresentationMode, showPayLink,
  showTelegramPayHint, payLinkOpenedTip,
  cryptoWalletAddress, cryptoPaymentDetails, hasCryptoPaymentDetails, qrUsingPayLinkFallback, showQRCode, qrImageUrl,
  showQRExpired, showQrWindowCountdown, qrCountdownText, qrWindowMinutes, refreshQRCode,
  orderExpired, orderCanceled, paymentAlert, countdownExpired, countdownText, showCountdown, showResultView, pollingActive, orderItems,
  reorderLink,
  customerFeeApplied, customerFeeAmountDisplay, payableAmountDisplay, walletBalanceDisplay,
  expectedWalletPaidDisplay, expectedOnlinePayDisplay, expectedOnlinePayCents, requiresOnlineChannel,
  paymentWalletPaidDisplay, paymentOnlinePayDisplay, isChannelDisabledForAmount, channelAmountLimitHint, canSubmitPayment,
  formatDate, statusLabel, formatMoney, hasDiscountAmount, formatDiscountMoney, getLocalizedText, orderItemSkuText, fulfillmentTypeLabelText,
  handleCopyPayLink, handleCopyWalletAddress, handleOpenPayLink, restoreCachedPayment, handleChangePaymentMethod,
  handlePayment, handleGuestAuthSubmit, handleRefresh,
} = usePayment()
</script>
