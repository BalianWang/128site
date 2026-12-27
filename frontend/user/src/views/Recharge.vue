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
        <!-- 核验不可用：按钮仍可点（后端 fail-closed 会拒），这里只给中性警示条，不做成破坏性样式。 -->
        <Alert v-if="accountUnavailable" class="mb-6">
          <AlertDescription>{{ t('gptRecharge.accountCard.unavailableWarning') }}</AlertDescription>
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
          <!-- 跨域读不到会话（无 CORS、Cookie 是 HttpOnly+SameSite=Lax），所以只提供
               「新标签打开会话页」一个入口，复制粘贴由买家在下方输入框里自己完成：
               不读剪贴板、不问权限，凭据也不落任何持久化存储。 -->
          <div class="mb-3 flex flex-wrap items-center gap-2">
            <Button variant="outline" as="a" href="https://chatgpt.com/api/auth/session" target="_blank" rel="noopener noreferrer">
              <ExternalLink class="h-4 w-4" aria-hidden="true" />
              {{ t('gptRecharge.openSessionButton') }}
            </Button>
          </div>
          <Textarea
            v-model="sessionText"
            class="min-h-[120px]"
            autocomplete="off"
            spellcheck="false"
            :placeholder="t('gptRecharge.sessionPlaceholder')"
            :disabled="submitting"
          />

          <!-- 账号确认卡：快照来自同一次提交会话的响应，不另发请求；旧后端缺省 account 对象时整块不渲染。 -->
          <div
            v-if="accountInfo"
            class="theme-float mt-5 rounded-[22px] border border-border bg-card p-4"
            :aria-label="t('gptRecharge.accountCard.title')"
          >
            <div class="flex flex-col gap-4 sm:flex-row sm:items-center">
              <div class="flex h-10 w-10 shrink-0 items-center justify-center rounded-full border border-border bg-muted text-sm font-semibold text-foreground">
                {{ accountInitial }}
              </div>
              <div class="min-w-0 flex-1">
                <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
                  <div class="min-w-0">
                    <div class="truncate text-sm font-semibold">{{ accountName }}</div>
                    <div v-if="accountInfo.email" class="truncate text-xs text-muted-foreground">{{ accountInfo.email }}</div>
                  </div>
                  <span class="inline-flex items-center rounded-full border border-border bg-muted px-2 py-0.5 text-xs">{{ accountPlanLabel }}</span>
                  <span class="text-xs tabular-nums text-muted-foreground">{{ accountExpiryText }}</span>
                </div>
                <p v-if="accountHint" class="mt-2 text-xs text-muted-foreground">{{ accountHint }}</p>
              </div>
              <div class="flex items-center gap-2 sm:ml-auto">
                <span class="h-2 w-2 rounded-full" :class="accountDotClass" aria-hidden="true" />
                <span class="text-sm">{{ accountStatusText }}</span>
              </div>
            </div>
          </div>

          <label class="mt-5 flex flex-wrap items-start gap-3 text-sm">
            <Checkbox v-model="consented" class="mt-1" :disabled="submitting" />
            <span>
              <span class="font-semibold">{{ t('gptRecharge.consentCheck') }}</span>
              <ul class="mt-2 list-disc space-y-1 pl-5 text-muted-foreground">
                <li>{{ t('gptRecharge.consentPoint1') }}</li>
                <li>{{ t('gptRecharge.consentPoint2') }}</li>
              </ul>
            </span>
          </label>

          <div class="mt-5 flex flex-wrap items-center gap-3">
            <div class="flex flex-col gap-1">
              <Button
                class="font-bold"
                :disabled="submitDisabled"
                @click="handleSubmit"
              >
                {{ submitting ? t('gptRecharge.buying') : t('gptRecharge.buyButton') }}
              </Button>
              <span v-if="accountActive" class="text-sm text-destructive">{{ t('gptRecharge.accountCard.activeSubscription') }}</span>
            </div>
            <span v-if="saleClosed" class="text-sm text-muted-foreground">{{ t('gptRecharge.saleClosed') }}</span>
          </div>
        </section>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { ExternalLink } from 'lucide-vue-next'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { PLAN_SKU_CODES, parsePlanQuery, resolvePlanSelection } from '../constants/plans'
import { sessionExpired } from '../utils/sessionCredential'
import { usePageSeo } from '../composables/usePageSeo'
import { gptRechargeAPI, parsePlanCatalog, type RechargePlanItem, type RechargeAccountSnapshot } from '../api'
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
const saleClosed = computed(
  () => plans.value.length > 0 && plans.value.every((plan) => !plan.saleable),
)

// 账号快照：只取自提交会话的同一响应，不另发核验请求；旧后端缺省时为 null，卡片整块不渲染。
const accountInfo = ref<RechargeAccountSnapshot | null>(null)

const accountActive = computed(() => accountInfo.value?.subscription_status === 'active')
const accountUnavailable = computed(() => accountInfo.value?.check_status === 'unavailable')

/** 卡片展示态：rechargeable 可充值 / active 订阅未到期 / unknown 读不到状态 / unavailable 核验不可用。 */
const accountState = computed<'rechargeable' | 'active' | 'unknown' | 'unavailable' | 'none'>(() => {
  const snapshot = accountInfo.value
  if (!snapshot) return 'none'
  if (snapshot.check_status === 'unavailable') return 'unavailable'
  switch (snapshot.subscription_status) {
    case 'active': return 'active'
    case 'none':
    case 'expired': return 'rechargeable'
    default: return 'unknown'
  }
})

const accountName = computed(() => {
  const snapshot = accountInfo.value
  if (!snapshot) return ''
  const emailLocal = (snapshot.email || '').split('@')[0]
  return (snapshot.name || emailLocal || '').trim()
})

const accountInitial = computed(() => {
  const source = accountName.value || accountInfo.value?.email || ''
  return (source.trim()[0] || '').toUpperCase()
})

const PLAN_TYPE_FALLBACK: Record<string, string> = {
  free: 'Free',
  plus: 'Plus',
  pro: 'Pro',
  team: 'Team',
  business: 'Business',
}

const accountPlanLabel = computed(() => {
  const snapshot = accountInfo.value
  if (!snapshot) return ''
  const label = (snapshot.plan_label || '').trim()
  if (label) return label
  const type = (snapshot.plan_type || '').trim()
  if (!type) return PLAN_TYPE_FALLBACK.free
  return PLAN_TYPE_FALLBACK[type] || type.charAt(0).toUpperCase() + type.slice(1)
})

/** active_until 为 RFC3339 UTC；取 UTC 日期片段，避免本地时区把到期日平移一天。 */
const formatAccountDate = (raw?: string): string => {
  if (!raw) return ''
  const date = new Date(raw)
  if (Number.isNaN(date.getTime())) return raw
  return date.toISOString().slice(0, 10)
}

const accountExpiryText = computed(() => {
  const snapshot = accountInfo.value
  if (!snapshot) return ''
  const date = formatAccountDate(snapshot.active_until)
  switch (snapshot.subscription_status) {
    case 'active':
      // 契约上 active 必带到期时间；缺了只显示状态，不渲染"到期 "这种半句话。
      return date ? t('gptRecharge.accountCard.expiresAt', { date }) : t('gptRecharge.accountCard.activeSubscription')
    case 'expired':
      return date ? t('gptRecharge.accountCard.expiredAt', { date }) : t('gptRecharge.accountCard.planUnknown')
    case 'none':
      return t('gptRecharge.accountCard.noSubscription')
    default:
      return t('gptRecharge.accountCard.planUnknown')
  }
})

const accountStatusText = computed(() => {
  switch (accountState.value) {
    case 'rechargeable': return t('gptRecharge.accountCard.canRecharge')
    case 'active': return t('gptRecharge.accountCard.activeSubscription')
    case 'unknown':
    case 'unavailable': return t('gptRecharge.accountCard.statusUnknown')
    default: return ''
  }
})

const accountDotClass = computed(() => {
  switch (accountState.value) {
    case 'rechargeable': return 'bg-success'
    case 'active': return 'bg-destructive'
    case 'unavailable': return 'border border-border bg-muted'
    default: return 'bg-destructive'
  }
})

const accountHint = computed(() => {
  if (accountState.value === 'active') return t('gptRecharge.accountCard.activeHint')
  if (accountState.value === 'unknown' || accountState.value === 'unavailable') {
    return t('gptRecharge.accountCard.unavailableHint')
  }
  return ''
})

const submitDisabled = computed(
  () =>
    submitting.value ||
    selectedId.value === null ||
    !contact.value.trim() ||
    !sessionText.value.trim() ||
    !consented.value ||
    accountActive.value ||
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
    accountInfo.value = sessionData.account && typeof sessionData.account === 'object'
      ? sessionData.account as RechargeAccountSnapshot
      : null
    if (!sessionRef) {
      error.value = t('gptRecharge.errors.generic')
      return
    }
    notice.value = t('gptRecharge.sessionSavedTip')
    // 后端已加密落库：本地立即清除粘贴内容，不再保留凭据副本。
    sessionText.value = ''

    // 快照已判定订阅未到期：不再发下单请求（后端同样会拒）。原因由卡片与按钮下方
    // 那行中性说明承担，不写进顶部 destructive 报错条——那不是错误，是业务规则。
    if (accountActive.value) {
      return
    }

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
