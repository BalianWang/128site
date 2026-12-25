<template>
  <div class="min-h-screen bg-background text-foreground pt-24 pb-16">
    <div class="container mx-auto px-4">
      <div class="mb-8">
        <h1 class="text-[28px] font-bold tracking-tight">{{ t('gptRecharge.title') }}</h1>
        <p class="mt-1 text-sm text-muted-foreground">{{ t('gptRecharge.subtitle') }}</p>
      </div>

      <div v-if="loading" class="theme-skeleton h-40 rounded-[22px]"></div>

      <template v-else>
        <Alert v-if="error" variant="destructive" class="mb-6">
          <AlertDescription>{{ error }}</AlertDescription>
        </Alert>

        <p class="mb-4 text-sm font-semibold">{{ t('gptRecharge.plansTitle') }}</p>
        <div class="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
          <button
            v-for="plan in plans"
            :key="plan.sku_id"
            type="button"
            class="theme-float rounded-[22px] bg-card p-5 text-left transition-opacity disabled:opacity-50"
            :class="selectedId === plan.sku_id ? 'ring-2 ring-foreground' : ''"
            :disabled="!plan.saleable"
            @click="selectPlan(plan)"
          >
            <div class="text-base font-bold">{{ plan.name || plan.sku_code }}</div>
            <div class="mt-2 text-lg font-bold">
              {{ plan.price }} <span class="text-sm font-normal text-muted-foreground">{{ plan.currency }}</span>
            </div>
          </button>
        </div>

        <section class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <label class="mb-2 block text-sm font-semibold">{{ t('gptRecharge.contactLabel') }}</label>
          <Input
            v-model="contact"
            type="text"
            class="h-11"
            :placeholder="t('gptRecharge.contactPlaceholder')"
            :disabled="submitting"
          />
          <div class="mt-5 flex flex-wrap items-center gap-3">
            <Button class="font-bold" :disabled="submitting || plans.every(p => !p.saleable)" @click="handleSubmit">
              {{ submitting ? t('gptRecharge.buying') : t('gptRecharge.buyButton') }}
            </Button>
            <span v-if="saleClosed" class="text-sm text-muted-foreground">{{ t('gptRecharge.saleClosed') }}</span>
            <!-- 找回入口：买家换了设备 / 丢了页面时，套餐页是它最可能落在的地方。 -->
            <Button variant="outline" :disabled="submitting" @click="goRecover">
              {{ t('gptRecharge.recoverTitle') }}
            </Button>
          </div>
        </section>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { usePageSeo } from '../composables/usePageSeo'
import { gptRechargeAPI, parsePlanCatalog, type RechargePlanItem } from '../api'
import {
  rechargeIntentFingerprint,
  resolveCheckoutRequestKey,
  type RechargeCheckoutKey,
} from '../utils/rechargeStage'

const { t } = useI18n()
const router = useRouter()

usePageSeo({
  title: () => t('gptRecharge.title'),
  noindex: () => true,
})

const goRecover = () => {
  void router.push('/recharge/recover')
}

const plans = ref<RechargePlanItem[]>([])
const loading = ref(true)
const submitting = ref(false)
// 套餐身份线上契约固定为字符串（后端 sku_id 以 JSON 字符串下发），这里不再宽化类型，
// 避免下单时把 string | number 混着传给 createOrder。
const selectedId = ref<string | null>(null)
const contact = ref('')
const error = ref('')
const requestKey = ref<RechargeCheckoutKey | null>(null)

const saleClosed = computed(
  () => plans.value.length > 0 && plans.value.every((plan) => !plan.saleable),
)

const resolveErrorMessage = (err: any): string => {
  const status = err?.status ?? err?.statusCode
  if (status === 429) return t('gptRecharge.errors.rateLimited')
  if (err?.name === 'AbortError') return t('gptRecharge.errors.network')
  return err?.message || t('gptRecharge.errors.generic')
}

const loadPlans = async () => {
  loading.value = true
  error.value = ''
  try {
    await gptRechargeAPI.establishBrowser()
    const response = await gptRechargeAPI.plans()
    plans.value = parsePlanCatalog(response.data?.data)
    const [firstPlan] = plans.value
    if (plans.value.length === 1 && firstPlan) selectedId.value = firstPlan.sku_id
  } catch (err: any) {
    error.value = resolveErrorMessage(err)
  } finally {
    loading.value = false
  }
}

const selectPlan = (plan: RechargePlanItem) => {
  selectedId.value = plan.sku_id
  // 购买意图变化后旧幂等键失效，下次提交重新生成
  requestKey.value = null
}

const newRequestKey = (): string => {
  if (typeof crypto !== 'undefined' && crypto.randomUUID) return crypto.randomUUID()
  return `key-${Date.now()}-${Math.random().toString(36).slice(2)}`
}

const handleSubmit = async () => {
  error.value = ''
  if (!contact.value.trim()) {
    error.value = t('gptRecharge.contactRequired')
    return
  }
  if (selectedId.value === null) {
    error.value = t('gptRecharge.selectPlan')
    return
  }
  submitting.value = true
  try {
    // 意图（套餐 + 联系方式）未变才复用键：双击 / 网络重试只占一次卡；换了任一项就换新键。
    const intent = rechargeIntentFingerprint(selectedId.value, contact.value)
    requestKey.value = resolveCheckoutRequestKey(requestKey.value, intent, newRequestKey)
    const response = await gptRechargeAPI.createOrder(
      { sku_id: selectedId.value, contact: contact.value.trim() },
      requestKey.value.requestKey,
    )
    const data = response.data.data || {}
    const orderNo = data.order_no
    if (orderNo) {
      // 单已落地：旧键完成使命，再买一单（同套餐同联系方式）必须走新意图而不是回放旧单。
      requestKey.value = null
      await router.push(`/recharge/orders/${encodeURIComponent(orderNo)}`)
    } else {
      error.value = t('gptRecharge.errors.generic')
    }
  } catch (err: any) {
    error.value = resolveErrorMessage(err)
  } finally {
    submitting.value = false
  }
}

onMounted(loadPlans)
</script>
