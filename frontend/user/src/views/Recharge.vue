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

          <!-- 探测中轻量状态：不做骨架屏，也不禁用整个页面；卡片出来后这块自然消失。 -->
          <div
            v-if="probing && !accountInfo"
            class="theme-float mt-5 rounded-[22px] border border-border bg-card p-4"
          >
            <span class="text-xs text-muted-foreground">{{ t('gptRecharge.accountCard.probing') }}</span>
          </div>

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
                @click="handlePay"
              >
                {{ submitting ? t('gptRecharge.buying') : t('gptRecharge.buyButton') }}
              </Button>
              <span v-if="accountActive" class="text-sm text-destructive">{{ t('gptRecharge.accountCard.activeBlocked', { plan: accountPlanLabel }) }}</span>
            </div>
            <span v-if="saleClosed" class="text-sm text-muted-foreground">{{ t('gptRecharge.saleClosed') }}</span>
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
const consented = ref(true)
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
// 本轮已提交会话的服务端引用：有它在手就直接下单，不再重复提交会话。
const sessionRef = ref('')
// 自动探测在途标志：只用于卡片区域的轻量状态，不禁用整个页面。
const probing = ref(false)
// 上次成功探测过的内容（trim 后原文）：同一段粘贴/改动后改回也不重复请求。
const probedText = ref('')
// 成功后由代码把 sessionText 清空：watch 靠这个标志位识别程序化清空，
// 不能当成用户手动清空去销毁会话、拆掉卡片。
const clearingSession = ref(false)
let probeTimer: ReturnType<typeof setTimeout> | null = null
// 递增序号：内容换成新一段时旧序号作废，迟到的旧响应一律丢弃，不得覆盖新内容的状态。
let probeSeq = 0
// 在途探测：同一段内容正在探测时，点付款复用这次请求，绝不并行提交同一段会话。
// 记下内容是为了区分"同一段"与"用户又换了一段"——后者必须重新探测。
let inflightProbe: { text: string; task: Promise<boolean> } | null = null
/** 会话输入防抖时长：粘贴/停顿后自动探测，不要求买家再点一次按钮。 */
const PROBE_DEBOUNCE_MS = 400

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
    case 'active': return t('gptRecharge.accountCard.activeBlocked', { plan: accountPlanLabel.value })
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
  if (accountState.value === 'active') return t('gptRecharge.accountCard.activeBlocked', { plan: accountPlanLabel.value })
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
    (!sessionRef.value && !sessionText.value.trim()) ||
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

/** 尽力销毁未绑单的会话引用：失败不阻塞，会话按自身 TTL 到期回收。 */
const destroyRefBestEffort = async (ref: string) => {
  if (!ref) return
  try {
    await gptRechargeAPI.destroySession(ref)
  } catch {
    // 销毁失败不覆盖业务错误；会话按自身 TTL 到期回收。
  }
}

/**
 * 探测一段会话：提交会话、取回 session_ref 与账号快照。
 * 返回是否成功；失败时输入原样保留，只清空本地引用与卡片，允许直接重试。
 */
const probeSession = async (text: string): Promise<boolean> => {
  if (probeTimer) {
    clearTimeout(probeTimer)
    probeTimer = null
  }
  const seq = ++probeSeq
  probing.value = true
  // 换成新一段：旧引用先尽力销毁，不留可复用凭据。
  const oldRef = sessionRef.value
  if (oldRef) {
    sessionRef.value = ''
    void destroyRefBestEffort(oldRef)
  }
  try {
    const sessionResponse = await gptRechargeAPI.submitSession(text)
    // 竞态：这段内容已被换成别的一段（或又被改回），迟到响应一律丢弃，不得覆盖新状态。
    if (seq !== probeSeq) return false
    const sessionData = sessionResponse.data?.data ?? {}
    const ref = typeof sessionData.session_ref === 'string' ? sessionData.session_ref.trim() : ''
    accountInfo.value = sessionData.account && typeof sessionData.account === 'object'
      ? sessionData.account as RechargeAccountSnapshot
      : null
    if (!ref) {
      sessionRef.value = ''
      accountInfo.value = null
      probedText.value = ''
      error.value = t('gptRecharge.errors.generic')
      return false
    }
    sessionRef.value = ref
    probedText.value = text
    error.value = ''
    notice.value = t('gptRecharge.sessionSavedTip')
    // 后端已加密落库：本地立即清除粘贴内容，不再保留凭据副本。
    // 标志位由 watcher 消费一次：watcher 在下次渲染前才回调，这里不能同步复位。
    clearingSession.value = true
    sessionText.value = ''
    return true
  } catch (err: any) {
    if (seq !== probeSeq) return false
    // 失败：输入原样保留，错误照旧，引用与卡片清空，允许继续编辑重试。
    sessionRef.value = ''
    accountInfo.value = null
    probedText.value = ''
    error.value = resolveErrorMessage(err)
    return false
  } finally {
    if (seq === probeSeq) {
      probing.value = false
      // 只清掉自己登记的那条：内容已被换掉时，这里可能已经是新一轮的登记。
      if (inflightProbe && inflightProbe.text === text) inflightProbe = null
    }
  }
}

/** 启动一次探测；同一段内容已有在途请求时复用，不重复提交会话。 */
const startProbe = (text: string): Promise<boolean> => {
  if (inflightProbe && inflightProbe.text === text) return inflightProbe.task
  const task = probeSession(text)
  inflightProbe = { text, task }
  return task
}

const scheduleProbe = (text: string) => {
  if (probeTimer) {
    clearTimeout(probeTimer)
    probeTimer = null
  }
  if (!text || text === probedText.value) return
  probeTimer = setTimeout(() => {
    probeTimer = null
    // 定时器触发时再复核一次：这段内容已被探测过（或已被别的输入取代），不重复请求。
    if (text === probedText.value) return
    void startProbe(text)
  }, PROBE_DEBOUNCE_MS)
}

// 输入防抖后自动探测：空内容不探测；与上次成功探测内容完全相同不重复请求；
// 内容换成新一段时旧在途请求作废（序号递增），迟到响应不得覆盖新卡片。
watch(sessionText, (newVal) => {
  const text = newVal.trim()
  // 成功后程序化清空：标志位由这里消费一次，不当作用户手动清空，不销毁会话、不拆卡片。
  if (clearingSession.value) {
    clearingSession.value = false
    return
  }
  if (!text) {
    // 用户手动清空：作废在途探测与待发定时器，尽力销毁本地会话引用并清空卡片；
    // 重新粘贴同一段允许再探测。
    probeSeq += 1
    if (probeTimer) {
      clearTimeout(probeTimer)
      probeTimer = null
    }
    // 在途任务已作废，登记也要一起清：否则重贴同一段会复用这条废任务，
    // 不再发新探测、卡在"正在核验"。
    inflightProbe = null
    probing.value = false
    if (sessionRef.value) {
      void destroyRefBestEffort(sessionRef.value)
      sessionRef.value = ''
      accountInfo.value = null
    }
    probedText.value = ''
    return
  }
  if (text === probedText.value) return
  probeSeq += 1
  scheduleProbe(text)
})

const handlePay = async () => {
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
  // 已有本轮会话引用就直接复用；否则校验当前粘贴内容（空 / 本地预校验过期）。
  if (!sessionRef.value && (!sessionText.value.trim() || sessionExpired(sessionText.value.trim()))) {
    error.value = t('gptRecharge.sessionExpired')
    return
  }
  if (!consented.value) {
    error.value = t('gptRecharge.consentRequired')
    return
  }

  let ref = sessionRef.value
  try {
    if (!ref) {
      // 点付款时还没有会话引用：先探测一次；若已有在途探测（刚粘贴、防抖已触发），
      // 复用它而不是再提交一次会话。探测期间不冻结整个页面。
      const ok = await startProbe(sessionText.value.trim())
      if (!ok) return
      ref = sessionRef.value
    }

    // 快照已判定订阅未到期：不再发注定被拒的下单请求（后端同样会拒）。原因由卡片与
    // 按钮下方那行中性说明承担，不写进顶部 destructive 报错条——那不是错误，是业务规则。
    if (accountActive.value) return

    // 只有下单段冻结输入与勾选框；探测段不冻结。
    submitting.value = true
    // 意图（套餐 + 联系方式）未变才复用键：双击 / 网络重试只占一次卡；换了任一项就换新键。
    const intent = rechargeIntentFingerprint(planId, contactTrimmed)
    requestKey.value = resolveCheckoutRequestKey(requestKey.value, intent, newRequestKey)
    const response = await gptRechargeAPI.createOrder(
      { sku_id: planId, contact: contactTrimmed, session_ref: ref },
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
    if (ref) {
      await destroyRefBestEffort(ref)
    }
    sessionRef.value = ''
    accountInfo.value = null
    probedText.value = ''
    error.value = resolveErrorMessage(err)
  } finally {
    submitting.value = false
  }
}

onMounted(loadPlans)
onUnmounted(() => {
  if (probeTimer) {
    clearTimeout(probeTimer)
    probeTimer = null
  }
})
</script>
