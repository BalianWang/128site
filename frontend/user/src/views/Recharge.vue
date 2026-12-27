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
          <!-- 半自动回填：跨域读不到会话（无 CORS、Cookie 是 HttpOnly+SameSite=Lax），
               所以只做「新标签打开会话页 + 从剪贴板读回」，凭据不落任何持久化存储。 -->
          <div class="mb-3 flex flex-wrap items-center gap-2">
            <Button variant="outline" as="a" href="https://chatgpt.com/api/auth/session" target="_blank" rel="noopener noreferrer">
              <ExternalLink class="h-4 w-4" aria-hidden="true" />
              {{ t('gptRecharge.openSessionButton') }}
            </Button>
            <Button v-if="canPasteFromClipboard" variant="outline" type="button" :disabled="submitting" @click="pasteSession">
              <ClipboardPaste class="h-4 w-4" aria-hidden="true" />
              {{ t('gptRecharge.pasteButton') }}
            </Button>
          </div>
          <p
            v-if="pasteFeedback"
            :role="pasteFeedback.kind === 'error' ? 'alert' : 'status'"
            aria-live="polite"
            class="mb-2 text-xs"
            :class="pasteFeedback.kind === 'error' ? 'text-destructive' : 'text-muted-foreground'"
          >
            {{ pasteFeedback.text }}
          </p>
          <Textarea
            ref="sessionInput"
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
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { ClipboardPaste, ExternalLink } from 'lucide-vue-next'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { PLAN_SKU_CODES, parsePlanQuery, resolvePlanSelection } from '../constants/plans'
import { clipboardReadable, resolveClipboardSession, sessionExpired } from '../utils/sessionCredential'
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
// 「所选套餐不可售」是唯一一条会跟着档位走的提示：买家自己改选可售档后必须消失，
// 所以它单独记一个标志，避免和提交过程中的其它 notice 混在一个字符串里互相踩。
const planUnavailable = ref(false)
const sessionInput = ref<{ $el?: HTMLTextAreaElement } | null>(null)
const pasteFeedback = ref<{ kind: 'ok' | 'error'; text: string } | null>(null)
let pasteFeedbackTimer: ReturnType<typeof setTimeout> | undefined

// 非 HTTPS / 旧内核没有 navigator.clipboard.readText：直接不渲染这个按钮，只留手贴。
const canPasteFromClipboard = clipboardReadable(typeof navigator === 'undefined' ? undefined : navigator)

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
  // 纯 JS 异常（没有 status）的 message 是英文原文，不进买家视野，只留痕。
  if (status === undefined || status === null) {
    console.error('[recharge] unexpected error', err)
    return t('gptRecharge.errors.generic')
  }
  return err?.message || t('gptRecharge.errors.generic')
}

/**
 * 从剪贴板读回会话页内容：读不到 / 读到空 / 读到无效会话都给一句人话，
 * 无效内容仍然填进去（买家能看见自己复制到了什么），但立刻标红，别拖到付款才炸。
 */
const pasteSession = async () => {
  if (submitting.value) return
  let raw = ''
  try {
    raw = await navigator.clipboard.readText()
  } catch (err: any) {
    // NotAllowedError = 用户/权限策略拒绝；其余（含无安全上下文）一律按未授权处理。
    clearPasteFeedback()
    pasteFeedback.value = { kind: 'error', text: t('gptRecharge.pasteDenied') }
    return
  }
  const { text, error: errorKey } = resolveClipboardSession(raw)
  if (text) {
    sessionText.value = text
    sessionInput.value?.$el?.focus()
  }
  clearPasteFeedback()
  if (errorKey) {
    pasteFeedback.value = { kind: 'error', text: t(errorKey) }
    return
  }
  pasteFeedback.value = { kind: 'ok', text: t('gptRecharge.pasteSuccess') }
  // 成功提示 3 秒后自行淡出，不占着版面。
  pasteFeedbackTimer = setTimeout(() => {
    pasteFeedback.value = null
  }, 3000)
}

function clearPasteFeedback() {
  if (pasteFeedbackTimer) {
    clearTimeout(pasteFeedbackTimer)
    pasteFeedbackTimer = undefined
  }
  pasteFeedback.value = null
}

onUnmounted(clearPasteFeedback)

/**
 * 按当前 URL 里的 ?plan= 决定预选。目录已经拿到手时只重算不重取：
 * 首页「订阅」带的档位在站内是同一路由换 query，不需要为了换个档再打一次接口。
 */
const applyPlanSelection = () => {
  const requestedPlan = parsePlanQuery(route.query.plan)
  // 目录通常只含可售档；指名档缺货时可能整条都不返回。两种情况都由决策函数统一处理：
  // 不预选 + 提示，绝不下沉到别的档。
  const selection = resolvePlanSelection(plans.value, requestedPlan ? PLAN_SKU_CODES[requestedPlan] : '')
  selectedId.value = selection.selectedId
  planUnavailable.value = selection.requestedUnavailable
  notice.value = selection.requestedUnavailable ? t('gptRecharge.planUnavailable') : ''
}

const loadPlans = async () => {
  loading.value = true
  error.value = ''
  try {
    await gptRechargeAPI.establishBrowser()
    const response = await gptRechargeAPI.plans()
    plans.value = parsePlanCatalog(response.data?.data)
    applyPlanSelection()
  } catch (err: any) {
    error.value = resolveErrorMessage(err)
  } finally {
    loading.value = false
  }
}

// 同一路由只换 ?plan=（首页四张卡的「订阅」都指向 /recharge）：就地按新档重算，
// 不重新挂载、不重取目录，因此不会闪一次骨架屏。
watch(
  () => route.query.plan,
  () => {
    if (!plans.value.length) return
    applyPlanSelection()
  },
)

const selectPlan = (plan: RechargePlanItem) => {
  selectedId.value = plan.sku_id
  // 买家自己改选了一个可售档：那条「所选套餐暂时不可售」说的已经不是他现在要买的档，随手指一起消失。
  if (planUnavailable.value) {
    planUnavailable.value = false
    notice.value = ''
  }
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
  // 剪贴板那行提示属于输入阶段，进入提交就撤掉，避免和提交结果混在一起。
  clearPasteFeedback()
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
