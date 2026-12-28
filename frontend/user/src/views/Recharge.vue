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
        <!--
          售罄档照样可以选中（仍然带「该套餐暂时无库存」徽标）：不选中就永远到不了
          下面那个「联系客服补货」的态。以前这里是 disabled + 半透明，把售罄档做成
          "点不动"，与首页套餐卡的三态口径打架，改齐成同一条：能选、选完告诉你补货。
        -->
        <div class="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
          <button
            v-for="plan in plans"
            :key="plan.sku_id"
            type="button"
            class="theme-float rounded-[22px] bg-card p-5 text-left transition-colors"
            :class="selectedId === plan.sku_id ? 'ring-2 ring-foreground' : ''"
            @click="selectPlan(plan)"
          >
            <div class="flex items-center justify-between gap-2">
              <div class="text-base font-bold">{{ plan.name || plan.sku_code }}</div>
              <span
                v-if="!isPlanInStock(plan)"
                class="inline-flex items-center rounded-full border border-border px-2 py-0.5 text-[11px] font-medium text-muted-foreground"
              >
                {{ t('gptRecharge.stockUnavailable') }}
              </span>
            </div>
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
          <!--
            操作说明是四步有序流程，不是一个句子：`<ol>` 才有"先做 1 再做 2"的语义和语义化编号
            （读屏会念"第 1 项，共 4 项"）。排版 token 与下方授权说明那两条同源 ——
            space-y-1 / pl-5 / text-muted-foreground 一致，只有编号样式（list-decimal）与字号不同，
            别给它单独加粗或加深色：两句都是同等重要的操作提示。
          -->
          <ol class="mb-3 list-decimal space-y-1 pl-5 text-[13px] text-muted-foreground">
            <li>{{ t('gptRecharge.sessionStep1') }}</li>
            <li>{{ t('gptRecharge.sessionStep2') }}</li>
            <li>{{ t('gptRecharge.sessionStep3') }}</li>
            <li>{{ t('gptRecharge.sessionStep4') }}</li>
          </ol>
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
            :class="accountInfo ? 'bg-muted/30' : ''"
            autocomplete="off"
            spellcheck="false"
            :placeholder="t('gptRecharge.sessionPlaceholder')"
            :disabled="submitting"
          />

          <!-- 探测中轻量状态：不做骨架屏，也不禁用整个页面；卡片出来后这块自然消失。 -->
          <div
            v-if="probing && !accountInfo"
            class="theme-float mt-5 flex items-center gap-3 rounded-[22px] border border-border bg-card p-5"
          >
            <span class="h-2 w-2 animate-pulse rounded-full bg-muted-foreground" aria-hidden="true" />
            <span class="text-xs text-muted-foreground">{{ t('gptRecharge.accountCard.probing') }}</span>
          </div>

          <!-- 账号确认卡：快照来自同一次提交会话的响应，不另发请求；旧后端缺省 account 对象时整块不渲染。 -->
          <div
            v-if="accountInfo"
            class="theme-float mt-5 overflow-hidden rounded-[22px] border border-border bg-card"
            :aria-label="t('gptRecharge.accountCard.title')"
          >
            <div class="flex items-start gap-3 p-4">
              <div class="flex h-10 w-10 shrink-0 select-none items-center justify-center rounded-full bg-foreground text-sm font-semibold text-background">
                {{ accountInitial }}
              </div>
              <div class="min-w-0 flex-1">
                <div class="truncate text-[15px] font-semibold" :title="accountName">{{ accountName }}</div>
                <div
                  v-if="accountInfo.email"
                  class="mt-0.5 truncate font-mono text-xs text-muted-foreground"
                  :title="accountInfo.email"
                >
                  {{ accountInfo.email }}
                </div>
                <div class="mt-2 flex flex-wrap items-center gap-2">
                  <span
                    v-if="accountPlanLabel"
                    class="inline-flex items-center rounded-full border border-border px-2 py-0.5 text-[11px] font-medium"
                  >
                    {{ accountPlanLabel }}
                  </span>
                  <span v-if="accountExpiryText" class="text-[11px] tabular-nums text-muted-foreground">{{ accountExpiryText }}</span>
                </div>
              </div>
            </div>
            <div role="status" class="flex items-center gap-2 border-t border-border px-4 py-2.5">
              <span class="h-1.5 w-1.5 rounded-full" :class="accountDotClass" aria-hidden="true" />
              <span class="text-sm">{{ accountStatusText }}</span>
            </div>
          </div>

          <label class="mt-5 flex flex-wrap items-start gap-3 text-sm">
            <Checkbox v-model="consented" class="mt-1" :disabled="submitting" />
            <span>
              <span class="font-semibold">{{ t('gptRecharge.consentCheck') }}</span>
              <!--
                两条说明必须是同一套排版：都不带自己的 class，颜色/字重全部继承上面 ul 的
                text-muted-foreground。曾经的第一条带着 `text-foreground font-medium`，
                渲染出来比第二条又黑又粗，读作"一句重点一句附注"，实际两句是同等重要的承诺。
                dom 用例锁住了「两个 li 的 class 完全一致」，别再单独给它加色或加粗。
              -->
              <ul class="mt-2 list-disc space-y-1 pl-5 text-muted-foreground">
                <li>{{ t('gptRecharge.consentPoint1') }}</li>
                <li>{{ t('gptRecharge.consentPoint2') }}</li>
              </ul>
            </span>
          </label>

          <div class="mt-5 flex flex-wrap items-center gap-3">
            <!--
              选中档已知售罄（目录里 available === 0）：不给付款入口，改成"联系客服补货"。
              与首页套餐卡同一套三态语义，禁用方式也一致：disabled + aria-disabled，
              可访问名带上"当前无库存"，点击不触发任何请求、不跳转。
              墨色主按钮降级为 muted 描边，别让按不动的按钮看起来像主操作。
            -->
            <Button
              v-if="selectedSoldOut"
              variant="outline"
              class="cursor-not-allowed border-hairline bg-transparent text-muted-foreground shadow-none hover:bg-transparent hover:text-muted-foreground disabled:pointer-events-auto disabled:opacity-100"
              disabled
              aria-disabled="true"
              :aria-label="restockAriaLabel"
              @click.stop
            >
              {{ t('common.planRestock') }}
            </Button>
            <Button
              v-else
              class="font-bold"
              :disabled="submitDisabled"
              @click="handlePay"
            >
              <!--
                支付宝标记：官方白色图形（alipay-dark.svg）放进 24px 墨色胶囊。
                白色图形自带胶囊底：浅色主题按钮本身就是墨色（#111114），暗色主题按钮翻成浅色，
                没有这层墨底白标会直接消失。胶囊用固定墨色而不是 bg-foreground（暗色主题下是浅色）。
                尺寸走 8pt 网格：24px 胶囊 / 16px 图形；文案切换、窄屏、disabled 都不会挤动它。
              -->
              <span
                class="grid h-6 w-6 flex-none place-items-center rounded-md bg-[#111114]"
                aria-hidden="true"
              >
                <AlipayGlyph class="h-4 w-4" />
              </span>
              {{ submitting ? t('gptRecharge.buying') : t('gptRecharge.buyButton') }}
            </Button>
            <span v-if="saleClosed && !selectedSoldOut" class="text-sm text-muted-foreground">{{ t('gptRecharge.saleClosed') }}</span>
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
import { AlipayGlyph } from '@/components/BrandIcons'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { PLAN_SKU_CODES, parsePlanQuery, planAvailability, resolvePlanSelection } from '../constants/plans'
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
/** 库存闸：saleable 与 available>0 同时成立才算可售；available 缺失（旧后端）时退回 saleable。 */
const isPlanInStock = (plan: RechargePlanItem): boolean =>
  plan.saleable && (plan.available === undefined || plan.available > 0)
/** 选中档：下面那个三态按钮要拿它的名字与库存。 */
const selectedPlanEntry = computed<RechargePlanItem | null>(
  () => plans.value.find((plan) => plan.sku_id === selectedId.value) ?? null,
)
/**
 * 选中档已知售罄（available === 0）：付款按钮换成不可点的「联系客服补货」。
 * 与首页套餐卡共用 planAvailability 这一处判定，两页不会各说一套。
 * available 缺失 / 目录没返回 → unknown，这里不成立 → 仍是可点的「付款」，由点击时的实时闸兜底。
 */
const selectedSoldOut = computed(() => {
  const plan = selectedPlanEntry.value
  return plan !== null && planAvailability(plan.available) === 'out'
})
const restockAriaLabel = computed(() => {
  const plan = selectedPlanEntry.value
  return t('common.planRestockAria', { name: plan?.name || plan?.sku_code || '' })
})
/**
 * 全部档"停售"（开售闸没开）才提示「当前暂停售卖」。
 * 注意售罄档的 saleable 同样是 false，所以必须再用 available 把"没货"和"没开售"分开：
 * 全是售罄时该说的是补货，不是"暂停售卖"。
 */
const saleClosed = computed(
  () =>
    plans.value.length > 0 &&
    plans.value.every((plan) => !plan.saleable && planAvailability(plan.available) !== 'out'),
)

// 账号快照：只取自提交会话的同一响应，不另发核验请求；旧后端缺省时为 null，卡片整块不渲染。
const accountInfo = ref<RechargeAccountSnapshot | null>(null)
// 本轮已提交会话的服务端引用：有它在手就直接下单，不再重复提交会话。
const sessionRef = ref('')
// 自动探测在途标志：只用于卡片区域的轻量状态，不禁用整个页面。
const probing = ref(false)
// 上次成功探测过的内容（trim 后原文）：同一段粘贴/改动后改回也不重复请求。
const probedText = ref('')
let probeTimer: ReturnType<typeof setTimeout> | null = null
// 递增序号：内容换成新一段时旧序号作废，迟到的旧响应一律丢弃，不得覆盖新内容的状态。
let probeSeq = 0
// 在途探测：同一段内容正在探测时，点付款复用这次请求，绝不并行提交同一段会话。
// 记下内容是为了区分"同一段"与"用户又换了一段"——后者必须重新探测。
let inflightProbe: { text: string; task: Promise<boolean> } | null = null
/** 会话输入防抖时长：粘贴/停顿后自动探测，不要求买家再点一次按钮。 */
const PROBE_DEBOUNCE_MS = 400

const accountActive = computed(() => accountInfo.value?.subscription_status === 'active')

/** 卡片展示态：rechargeable 可充值 / active 订阅未到期 / unknown 读不到状态 / unavailable 核验不可用。
 *  unknown 与 unavailable 共用同一条"状态未知"结论带与灰点，拆分仅用于内部区分，对买家不做两句区分。 */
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
  if (!type) {
    // 套餐真没读到：核验失败 / 状态未知时不许凭空说 "Free"（"读不到"≠"免费账号"），
    // 只有核验成功且上游没给套餐才按 Free 兜底。
    if (snapshot.check_status === 'unavailable' || snapshot.subscription_status === 'unknown') return ''
    return PLAN_TYPE_FALLBACK.free
  }
  return PLAN_TYPE_FALLBACK[type] || type.charAt(0).toUpperCase() + type.slice(1)
})

/** active_until 为 RFC3339 UTC；取 UTC 日期片段，避免本地时区把到期日平移一天。 */
const formatAccountDate = (raw?: string): string => {
  if (!raw) return ''
  const date = new Date(raw)
  if (Number.isNaN(date.getTime())) return raw
  return date.toISOString().slice(0, 10)
}

/** 到期日元信息：只在拿到真实 active_until 时给日期；没有日期则整段不渲染。 */
const accountExpiryText = computed(() => {
  const snapshot = accountInfo.value
  if (!snapshot) return ''
  const date = formatAccountDate(snapshot.active_until)
  if (!date) return ''
  if (snapshot.subscription_status === 'active') return t('gptRecharge.accountCard.expiresAt', { date })
  if (snapshot.subscription_status === 'expired') return t('gptRecharge.accountCard.expiredAt', { date })
  return ''
})

const accountStatusText = computed(() => {
  switch (accountState.value) {
    case 'rechargeable': return t('gptRecharge.accountCard.canRecharge')
    case 'active': return t('gptRecharge.accountCard.activeBlocked', { plan: accountPlanLabel.value })
    case 'unknown':
    case 'unavailable': return t('gptRecharge.accountCard.unavailableHint')
    default: return ''
  }
})

const accountDotClass = computed(() => {
  switch (accountState.value) {
    case 'rechargeable': return 'bg-success'
    case 'active': return 'bg-destructive'
    case 'unknown':
    case 'unavailable': return 'bg-muted'
    default: return 'bg-muted'
  }
})

const submitDisabled = computed(
  () =>
    submitting.value ||
    selectedId.value === null ||
    !contact.value.trim() ||
    (!sessionRef.value && !sessionText.value.trim()) ||
    !consented.value ||
    accountActive.value ||
    selectedSoldOut.value ||
    plans.value.every((p) => !isPlanInStock(p)),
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
  // 售罄档也允许选中：选中后下面那个按钮才切到「联系客服补货」，
  // 否则买家只能在付款时撞一次"该套餐暂时无库存"的报错。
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

/** 尽力销毁未绑单的会话引用：失败不阻塞，会话由服务端到期回收。 */
const destroyRefBestEffort = async (ref: string) => {
  if (!ref) return
  try {
    await gptRechargeAPI.destroySession(ref)
  } catch {
    // 销毁失败不覆盖业务错误；会话由服务端到期回收。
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
  // 文本一换：旧引用与旧结论都属于被换掉的那段，同步立即作废并销毁，
  // 不能等防抖到期再清——窗口期内旧 ref 不得配新文本去下单。
  if (sessionRef.value) {
    const oldRef = sessionRef.value
    sessionRef.value = ''
    void destroyRefBestEffort(oldRef)
    accountInfo.value = null
  }
  probedText.value = ''
  probeSeq += 1
  scheduleProbe(text)
})

/**
 * 点击级重入锁：从进入 handlePay 到建单 + 支付整段结束，只允许一条在途流程。
 *
 * 不能只靠 submitting：它要等会话探测结束才置位（探测段有意不冻结输入），
 * 首次 await 之前的那段窗口里第二次点击会并发穿透，多发一次实时目录请求
 * 甚至第二次 createOrder。服务端幂等键 + 占位槽仍会兜住数据，但前端不该白跑。
 */
const payFlowLock = ref(false)

const handlePay = async () => {
  if (payFlowLock.value) return
  payFlowLock.value = true
  try {
    await runPayFlow()
  } finally {
    payFlowLock.value = false
  }
}

const runPayFlow = async () => {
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
  let orderBound = false
  let orderNo = ''
  try {
    // 下单前最后一道库存闸：实时拉一次目录（禁缓存），确认当前套餐仍有库存。
    // 闸本身不可用（网络 / 500）同样不放行：不建单、不占卡。
    let livePlan: RechargePlanItem | undefined
    try {
      const liveResponse = await gptRechargeAPI.plans({
        credentials: 'same-origin',
        headers: { 'Cache-Control': 'no-store' },
      })
      livePlan = parsePlanCatalog(liveResponse.data?.data).find((p) => p.sku_id === planId)
    } catch (err: any) {
      error.value = resolveErrorMessage(err)
      return
    }
    if (!livePlan || !isPlanInStock(livePlan)) {
      // 就地标售罄：本地目录条目置灰禁用、清空选择；不建单、不发支付。
      const idx = plans.value.findIndex((p) => p.sku_id === planId)
      const entry = plans.value[idx]
      if (entry) plans.value[idx] = { ...entry, saleable: false, available: 0 }
      if (selectedId.value === planId) selectedId.value = null
      error.value = t('gptRecharge.stockUnavailable')
      return
    }

    // 防御：手上的引用必须对应输入框当前文本；文本已被改动就立即作废旧引用，
    // 回到"无 ref 先探测"路径，绝不拿旧 ref 配新文本下单。
    if (ref && probedText.value !== sessionText.value.trim()) {
      void destroyRefBestEffort(ref)
      sessionRef.value = ''
      accountInfo.value = null
      probedText.value = ''
      ref = ''
    }
    if (!ref) {
      // 点付款时还没有会话引用：先探测一次；若已有在途探测（刚粘贴、防抖已触发），
      // 复用它而不是再提交一次会话。探测期间不冻结整个页面。
      const ok = await startProbe(sessionText.value.trim())
      if (!ok) return
      ref = sessionRef.value
    }

    // 快照已判定订阅未到期：不再发注定被拒的下单请求（后端同样会拒）。原因由卡片底部
    // 状态带承担，不写进顶部 destructive 报错条——那不是错误，是业务规则。
    if (accountActive.value) return

    // 只有下单 + 支付段冻结输入与勾选框；探测段不冻结。
    submitting.value = true
    // 意图（套餐 + 联系方式）未变才复用键：双击 / 网络重试只占一次卡；换了任一项就换新键。
    const intent = rechargeIntentFingerprint(planId, contactTrimmed)
    requestKey.value = resolveCheckoutRequestKey(requestKey.value, intent, newRequestKey)
    const response = await gptRechargeAPI.createOrder(
      { sku_id: planId, contact: contactTrimmed, session_ref: ref },
      requestKey.value.requestKey,
    )
    const data = response.data.data || {}
    orderNo = typeof data.order_no === 'string' ? data.order_no.trim() : ''
    if (!orderNo) {
      error.value = t('gptRecharge.errors.generic')
      return
    }
    // 单已落地：旧键完成使命，再买一单（同套餐同联系方式）必须走新意图而不是回放旧单。
    requestKey.value = null
    orderBound = true

    // 同一次点击内立即发起支付：有 pay_url 就同标签页直跳收银台，
    // 移动端 wap / PC 都交给支付宝页面渲染，不自造收银台、不开新标签。
    const payResponse = await gptRechargeAPI.pay(orderNo)
    const payData = payResponse.data.data || {}
    const payUrl = String(payData.pay_url || payData.pay_link || '')
    if (payUrl) {
      window.location.assign(payUrl)
      return
    }
    // 只有二维码 / 处理中：落订单页渲染，不在本页自造收银台。
    await router.push(`/recharge/orders/${encodeURIComponent(orderNo)}`)
  } catch (err: any) {
    if (orderBound) {
      // 支付发起失败：订单已生成，会话引用不得销毁（买家在订单页可直接重试支付），
      // 落到订单页带参提示，不在这里清会话与联系方式。
      await router.push(`/recharge/orders/${encodeURIComponent(orderNo)}?pay_failed=1`)
      return
    }
    // 建单前失败：未绑单的会话引用主动销毁，不留可复用凭据。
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
