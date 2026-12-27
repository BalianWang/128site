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
        <Alert v-if="notice" class="mb-6">
          <AlertDescription>{{ notice }}</AlertDescription>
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

          <label class="mb-2 mt-5 block text-sm font-semibold">{{ t('gptRecharge.sessionLabel') }}</label>
          <p class="mb-2 text-xs text-muted-foreground">{{ t('gptRecharge.sessionHint') }}</p>
          <Textarea
            v-model="sessionText"
            class="min-h-[120px]"
            autocomplete="off"
            spellcheck="false"
            :placeholder="t('gptRecharge.sessionPlaceholder')"
            :disabled="submitting"
          />

          <label class="mt-5 flex flex-wrap items-start gap-3 text-sm">
            <Checkbox v-model="consented" class="mt-1" :disabled="submitting" />
            <span>
              <span class="font-semibold">{{ t('gptRecharge.consentCheck') }}</span>
              <ul class="mt-2 list-disc space-y-1 pl-5 text-muted-foreground">
                <li>{{ t('gptRecharge.consentPoint1') }}</li>
                <li>{{ t('gptRecharge.consentPoint2') }}</li>
                <li>{{ t('gptRecharge.consentPoint3') }}</li>
                <li>{{ t('gptRecharge.consentPoint4') }}</li>
              </ul>
            </span>
          </label>

          <div class="mt-5 flex flex-wrap items-center gap-3">
            <Button
              class="font-bold"
              :disabled="submitDisabled"
              @click="handleSubmit"
            >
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
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { PLAN_SKU_CODES, parsePlanQuery, pickPlanForSkuCode } from '../constants/plans'
import { usePageSeo } from '../composables/usePageSeo'
import { gptRechargeAPI, parsePlanCatalog, type RechargePlanItem } from '../api'
import {
  rechargeIntentFingerprint,
  resolveCheckoutRequestKey,
  type RechargeCheckoutKey,
} from '../utils/rechargeStage'

const { t } = useI18n()
const router = useRouter()
const route = useRoute()

// 首页「订阅」带进来的档位（/recharge?plan=plus）。识别不了就当未指定：
// 宁可让买家自己选，也不能静默落到另一个档位去买。
const requestedPlan = parsePlanQuery(route.query.plan)
const requestedSkuCode = requestedPlan ? PLAN_SKU_CODES[requestedPlan] : ''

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
// 会话凭据只存组件内存：不写 localStorage / sessionStorage / Cookie，不进 URL。
const sessionText = ref('')
const consented = ref(false)
const error = ref('')
const notice = ref('')
const requestKey = ref<RechargeCheckoutKey | null>(null)

const saleClosed = computed(
  () => plans.value.length > 0 && plans.value.every((plan) => !plan.saleable),
)

const submitDisabled = computed(
  () =>
    submitting.value ||
    selectedId.value === null ||
    !contact.value.trim() ||
    !sessionText.value.trim() ||
    !consented.value ||
    plans.value.every((p) => !p.saleable),
)

const resolveErrorMessage = (err: any): string => {
  const status = err?.status ?? err?.statusCode
  if (status === 429) return t('gptRecharge.errors.rateLimited')
  if (err?.name === 'AbortError') return t('gptRecharge.errors.network')
  return err?.message || t('gptRecharge.errors.generic')
}

/** base64url → 字符串；补全缺失填充，兼容 URL Safe 字符。 */
function decodeBase64Url(segment: string): string {
  const normalized = segment.replace(/-/g, '+').replace(/_/g, '/')
  const padded = normalized.padEnd(Math.ceil(normalized.length / 4) * 4, '=')
  return atob(padded)
}

/**
 * 本地预校验：空、非 JSON、accessToken 缺 exp / exp 不可解析 / 已过期，
 * 一律按「会话已过期，请重新复制」处理；不回显整段 JSON 或任何字段。
 */
function sessionExpired(raw: string): boolean {
  let root: any
  try {
    root = JSON.parse(raw)
  } catch {
    return true
  }
  if (!root || typeof root !== 'object') return true
  const accessToken = String(typeof root.accessToken === 'string' ? root.accessToken : '')
  const parts = accessToken.split('.')
  if (parts.length !== 3) return true
  let claims: any
  try {
    claims = JSON.parse(decodeBase64Url(parts[1] ?? ''))
  } catch {
    return true
  }
  const exp = Number(claims?.exp)
  if (!Number.isFinite(exp)) return true
  return exp <= Math.floor(Date.now() / 1000)
}

const loadPlans = async () => {
  loading.value = true
  error.value = ''
  try {
    await gptRechargeAPI.establishBrowser()
    const response = await gptRechargeAPI.plans()
    plans.value = parsePlanCatalog(response.data?.data)
    const [firstPlan] = plans.value
    if (requestedSkuCode) {
      // 目录只返回可售套餐：点进来的档缺货时不给默认选中，避免买成别的档。
      const target = pickPlanForSkuCode(plans.value, requestedSkuCode)
      if (target) selectedId.value = target.sku_id
      else notice.value = t('gptRecharge.planUnavailable')
    } else if (plans.value.length === 1 && firstPlan) {
      selectedId.value = firstPlan.sku_id
    }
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
  notice.value = ''
  const planId = selectedId.value
  if (planId === null) {
    error.value = t('gptRecharge.selectPlan')
    return
  }
  const contactTrimmed = contact.value.trim()
  if (!contactTrimmed) {
    error.value = t('gptRecharge.contactRequired')
    return
  }
  if (!sessionText.value.trim() || sessionExpired(sessionText.value.trim())) {
    error.value = t('gptRecharge.sessionExpired')
    return
  }
  if (!consented.value) {
    error.value = t('gptRecharge.consentRequired')
    return
  }
  submitting.value = true
  // 凭据原文只在本次提交周期内停留于内存；提交成功后立即清空本地输入与变量。
  const submittedSession = sessionText.value.trim()
  let sessionRef = ''
  try {
    const sessionResponse = await gptRechargeAPI.submitSession(submittedSession)
    const sessionData = sessionResponse.data?.data ?? {}
    sessionRef = typeof sessionData.session_ref === 'string' ? sessionData.session_ref.trim() : ''
    if (!sessionRef) {
      error.value = t('gptRecharge.errors.generic')
      return
    }
    notice.value = t('gptRecharge.sessionSavedTip')
    // 后端已加密落库：本地立即清除粘贴内容，不再保留凭据副本。
    sessionText.value = ''

    // 意图（套餐 + 联系方式）未变才复用键：双击 / 网络重试只占一次卡；换了任一项就换新键。
    const intent = rechargeIntentFingerprint(planId, contactTrimmed)
    requestKey.value = resolveCheckoutRequestKey(requestKey.value, intent, newRequestKey)
    const response = await gptRechargeAPI.createOrder(
      { sku_id: planId, contact: contactTrimmed, session_ref: sessionRef },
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
    // 下单失败：清掉"凭据已保存"的成功提示；未绑单的会话引用主动销毁，不留可复用凭据。
    notice.value = ''
    if (sessionRef) {
      try {
        await gptRechargeAPI.destroySession(sessionRef)
      } catch {
        // 销毁失败不覆盖下单错误；会话按自身 TTL 到期回收。
      }
    }
    error.value = resolveErrorMessage(err)
  } finally {
    submitting.value = false
  }
}

onMounted(loadPlans)
</script>
