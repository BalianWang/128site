<template>
  <div class="min-h-screen bg-background text-foreground pt-24 pb-16">
    <div class="container mx-auto px-4">
      <!-- 标题下面那行副标题已按需求撤掉；间距由 h1 自己的 mb-6 给出（原来是 mb-8 顶着一个
           副标题，撤掉副标题后留着 mb-8 会在标题和「选择套餐」之间留一块空档）。 -->
      <h1 class="mb-6 text-[28px] font-bold tracking-tight">{{ t('gptRecharge.title') }}</h1>

      <div v-if="loading" class="theme-skeleton h-40 rounded-[22px]"></div>

      <template v-else>
        <Alert v-if="error" variant="destructive" class="mb-6">
          <AlertDescription>{{ error }}</AlertDescription>
        </Alert>
        <Alert v-if="notice" class="mb-6">
          <AlertDescription>{{ notice }}</AlertDescription>
        </Alert>

        <!--
          档位用一个下拉选择器而不是四张平铺卡：一次只买一档，单选语义更诚实，
          375 上也不会先滚三屏才看到联系方式。首页四张方案卡保持平铺（那是"挑档位"）。
          售罄档照样可以选中（面板与触发器带「售罄」短标）：不选中就永远到不了
          下面那个「联系客服补货」的态。
        -->
        <div v-if="plans.length" class="mb-6">
          <p :id="planLabelId" class="mb-2 text-sm font-semibold">{{ t('gptRecharge.plansTitle') }}</p>
          <RechargePlanSelect
            :plans="plans"
            :selected-id="selectedId"
            :label-id="planLabelId"
            :disabled="formLocked"
            @select="selectPlan"
          />
        </div>

        <section class="theme-float mt-6 rounded-[22px] bg-card p-5 md:p-6">
          <label for="recharge-contact" class="mb-2 block text-sm font-semibold">
            {{ t('gptRecharge.contactLabel') }}<span class="ml-0.5 text-[13px] font-normal text-destructive" aria-hidden="true">*</span>
          </label>
          <Input
            id="recharge-contact"
            v-model="contact"
            type="text"
            class="h-11"
            required
            aria-required="true"
            :placeholder="t('gptRecharge.contactPlaceholder')"
            :disabled="formLocked"
          />

          <label for="recharge-session" class="mb-2 mt-5 block text-sm font-semibold">
            {{ t('gptRecharge.sessionLabel') }}<span class="ml-0.5 text-[13px] font-normal text-destructive" aria-hidden="true">*</span>
          </label>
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
          <!--
            边框颜色只表达「这段 session 是否有效」，不表达「能不能付款」：
            默认发丝线、聚焦蓝、核验失败红、核验成功绿。非 Free 的账号 session 有效 → 绿框 + 按钮禁用。
            Tailwind 的 border-* 工具类会和 Textarea 自带的 border-input 打架（胜负看生成顺序），
            所以这组状态色写在本文件的 scoped CSS 里，用 data-session-state 切。
          -->
          <Textarea
            id="recharge-session"
            v-model="sessionText"
            class="session-credential min-h-[132px]"
            :class="accountInfo ? 'bg-muted/30' : ''"
            :data-session-state="sessionFieldState"
            autocomplete="off"
            spellcheck="false"
            required
            aria-required="true"
            :aria-invalid="sessionErrorText ? 'true' : undefined"
            :aria-describedby="sessionErrorText ? 'recharge-session-error' : undefined"
            :placeholder="sessionPlaceholder"
            :disabled="submitting"
            :readonly="createdCheckout !== null"
          />

          <!-- 会话自己的错误只挂在框下面（与核验组件同处），不再占用页面顶部那条 red alert。 -->
          <p
            v-if="sessionErrorText"
            id="recharge-session-error"
            role="alert"
            class="mt-2 text-[13px] leading-relaxed text-destructive"
          >
            {{ sessionErrorText }}
          </p>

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
            <Checkbox v-model="consented" class="mt-1" :disabled="formLocked" />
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

          <!--
            本单已创建后的原地回执：把付款按钮区整段换成这块轻面板，主付款按钮不再可点
            （连点造不出第二张单）。联系方式 / 会话文本 / 勾选一律保留，买家从收银台回来
            还能看到订单号、直接进订单页看进度。
            opened=true：收银台已在另一个标签页打开；opened=false：新窗口被拦截，等「继续付款」。
          -->
          <div
            v-if="createdCheckout"
            class="mt-5 rounded-xl border border-hairline bg-muted/40 px-4 py-4"
            role="group"
            aria-labelledby="recharge-checkout-title"
          >
            <div class="flex items-center gap-2">
              <span
                class="h-1.5 w-1.5 rounded-full"
                :class="createdCheckout.mode === 'qr' || createdCheckout.opened ? 'bg-success' : 'bg-muted-foreground'"
                aria-hidden="true"
              />
              <span id="recharge-checkout-title" class="text-sm font-semibold">
                {{ createdCheckout.mode === 'qr' ? t('gptRecharge.checkoutPanel.openedTitle') : createdCheckout.opened ? t('gptRecharge.checkoutPanel.openedTitle') : t('gptRecharge.checkoutPanel.blockedTitle') }}
              </span>
            </div>
            <p class="mt-2 flex flex-wrap items-baseline gap-x-2 text-sm text-muted-foreground">
              <span>{{ t('gptRecharge.checkoutPanel.orderNoLabel') }}</span>
              <span class="tabular-nums text-foreground">{{ createdCheckout.orderNo }}</span>
            </p>
            <template v-if="createdCheckout.mode === 'qr'">
              <div class="mt-4">
                <RechargePaymentQR
                  :qr-content="createdCheckout.qrContent"
                  :pay-url="createdCheckout.payUrl"
                  :payment-created-at="createdCheckout.paymentCreatedAt"
                  :order-expires-at="createdCheckout.orderExpiresAt"
                  :refreshing="createdCheckout.refreshing"
                  @refresh="refreshQRCode"
                  @open-link="openQRPayLink"
                  @reorder="reorderAfterExpiry"
                />
              </div>
              <div class="mt-4 flex flex-wrap items-center gap-3">
                <Button class="font-bold" @click="viewOrderProgress">
                  {{ t('gptRecharge.checkoutPanel.viewProgress') }}
                </Button>
              </div>
            </template>
            <template v-else>
              <p id="recharge-checkout-hint" class="mt-1 text-sm text-muted-foreground">
                {{ createdCheckout.opened ? t('gptRecharge.checkoutPanel.openedHint') : t('gptRecharge.checkoutPanel.blockedHint') }}
              </p>
              <div class="mt-4 flex flex-wrap items-center gap-3">
                <Button v-if="createdCheckout.opened" class="font-bold" @click="viewOrderProgress">
                  {{ t('gptRecharge.checkoutPanel.viewProgress') }}
                </Button>
                <Button v-else class="font-bold" @click="continueCheckout">
                  {{ t('gptRecharge.checkoutPanel.continuePay') }}
                </Button>
                <Button v-if="createdCheckout.opened" variant="outline" @click="reopenCheckout">
                  {{ t('gptRecharge.checkoutPanel.reopen') }}
                </Button>
                <Button v-else variant="outline" @click="viewOrderProgress">
                  {{ t('gptRecharge.checkoutPanel.viewProgress') }}
                </Button>
              </div>
            </template>
          </div>

          <div v-else class="mt-5 flex flex-wrap items-center gap-3">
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
              :aria-describedby="showNewTabHint ? 'recharge-pay-newtab-hint' : undefined"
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
            <!-- 按钮禁用要有原因：会话没通过核验时贴在按钮右侧（站点既有的一行 muted 提示位），
                 非 Free / 读不到账号这类账户级原因由上方账号卡的结论带承担，不再重复一行。 -->
            <span v-if="payHint" class="text-sm text-muted-foreground">{{ payHint }}</span>
            <!-- 桌面会在新标签页打开收银台：按钮可用时就先说清，别让买家以为点了没反应。 -->
            <span
              v-if="showNewTabHint"
              id="recharge-pay-newtab-hint"
              class="text-sm text-muted-foreground"
            >{{ t('gptRecharge.checkoutPanel.newTabHint') }}</span>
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
import RechargePlanSelect from '@/components/RechargePlanSelect.vue'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import {
  PLAN_SKU_CODES,
  TEST_PLAN_KEY,
  TEST_SKU_CODE,
  parseRechargePlanQuery,
  planAvailability,
  planRequestOptions,
  resolvePlanSelection,
  type RechargePlanMode,
} from '../constants/plans'
import { formatMoney } from '../utils/money'
import { SESSION_SAMPLE_PREVIEW } from '../constants/sessionSample'
import { inspectSessionCredential } from '../utils/sessionCredential'
import { usePageSeo } from '../composables/usePageSeo'
import RechargePaymentQR from '../components/RechargePaymentQR.vue'
import { gptRechargeAPI, parsePlanCatalog, type RechargePlanItem, type RechargeAccountSnapshot } from '../api'
import { resolvePaymentDeviceKind } from '../utils/paymentDevice'
import {
  rechargeIntentFingerprint,
  resolveCheckoutRequestKey,
  type RechargeCheckoutKey,
} from '../utils/rechargeStage'

const { t, locale } = useI18n()
const router = useRouter()
const route = useRoute()

/**
 * 收银台开在哪一页 —— 全站只在这里判一次，别在调用点散落魔法值：
 * - 桌面（非粗指针且宽度 >= 768）：新开标签页进支付宝收银台，充值页保留，买家付完能回来查进度；
 * - 粗指针（手机 / 平板触屏）或宽度 < 768：维持当前标签页跳转（旧行为）。手机支付宝要走
 *   App 深链 / 页内收银台，另开一个标签页反而更难回到店铺。
 */
const NEW_TAB_MIN_WIDTH = 768
const viewportWidth = ref(typeof window === 'undefined' ? NEW_TAB_MIN_WIDTH : window.innerWidth)
const coarsePointer = ref(false)
const syncPointerEnv = () => {
  if (typeof window === 'undefined') return
  viewportWidth.value = window.innerWidth
  coarsePointer.value =
    typeof window.matchMedia === 'function' ? window.matchMedia('(pointer: coarse)').matches : false
}
syncPointerEnv()
const opensCheckoutInNewTab = computed(
  () => !coarsePointer.value && viewportWidth.value >= NEW_TAB_MIN_WIDTH,
)

/**
 * 建单成功后的原地回执：订单号 + **同一张单**的收银台地址。
 * `opened` 为 true 表示收银台已在另一个标签页打开；false 表示新窗口被拦截，
 * 等买家点面板上的「继续付款」——两条路都只有这一张单，点几次都不会新建订单。
 */
type CreatedCheckout =
  | { mode: 'redirect'; orderNo: string; payUrl: string; opened: boolean }
  | {
      mode: 'qr'
      orderNo: string
      payUrl: string
      qrContent: string
      paymentCreatedAt: string
      orderExpiresAt: string | null
      refreshing: boolean
    }
const createdCheckout = ref<CreatedCheckout | null>(null)
const paymentDeviceKind = resolvePaymentDeviceKind()

usePageSeo({
  title: () => t('gptRecharge.title'),
  noindex: () => true,
})

const plans = ref<RechargePlanItem[]>([])
const loading = ref(true)
const submitting = ref(false)
/** 套餐选择器的标题 id：触发器的可访问名由它提供（读屏念「选择套餐」而不是把四档全念一遍）。 */
const planLabelId = 'recharge-plan-label'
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

/**
 * placeholder = 引导语 + 示例开头（末尾 `…`）。整段 JSON 在 375 宽下会占十几行、
 * 被输入框裁成半截 token，所以 placeholder 只放示例开头（与完整示例常量同源）。
 */
const sessionPlaceholder = computed(() => t('gptRecharge.sessionPlaceholder') + SESSION_SAMPLE_PREVIEW)

/** 是否展开只读示例（默认收起，但 placeholder 里已经能看见示例开头）。 */

/** 服务端探测失败的分类：rejected=这段会话被服务端拒（4xx），failed=核验服务/网络暂时不可用。 */
const probeFailure = ref<'rejected' | 'failed' | null>(null)

/**
 * 会话结论：**付款按钮只在 `free` 时可用**。
 * 这套状态机是「核验失败=不卖」的唯一落点：之前按钮只看"输入框非空"，随便粘点垃圾就点亮，
 * 把资金安全的判断全推给了下单接口。
 * 注意 `subscribed`（非 Free 但 session 有效）也是"session 有效"——边框给绿色，但按钮必须禁用。
 */
type SessionVerdict =
  | 'empty'
  | 'pending'
  | 'invalid'
  | 'incomplete'
  | 'expired'
  | 'rejected'
  | 'failed'
  | 'unreadable'
  | 'unknown'
  | 'subscribed'
  | 'free'

/** 这一段文本是否已经拿到服务端引用（改动文本会立刻把引用作废，所以两者必须同源）。 */
const sessionVerified = computed(
  () => !!sessionRef.value && probedText.value === sessionText.value.trim(),
)

const sessionVerdict = computed<SessionVerdict>(() => {
  const inspection = inspectSessionCredential(sessionText.value)
  if (inspection.kind === 'issue') {
    switch (inspection.issue) {
      case 'empty': return 'empty'
      case 'incomplete': return 'incomplete'
      case 'expired': return 'expired'
      default: return 'invalid'
    }
  }
  if (!sessionVerified.value) {
    if (probeFailure.value === 'rejected') return 'rejected'
    if (probeFailure.value === 'failed') return 'failed'
    return 'pending'
  }
  const snapshot = accountInfo.value
  // 没有快照（旧后端 / 回滚）：读不到账号就谈不上"确为 Free"，按未知处理，不放行。
  if (!snapshot) return 'unknown'
  if (snapshot.check_status !== 'ok') return 'unreadable'
  if (snapshot.subscription_status === 'active') return 'subscribed'
  if (snapshot.subscription_status === 'none' || snapshot.subscription_status === 'expired') return 'free'
  return 'unknown'
})

/** 框下那句话：只有 session 自己的问题才写在这里（无效 / 不完整 / 已过期 / 被拒 / 不可读）。 */
const sessionErrorText = computed(() => {
  switch (sessionVerdict.value) {
    case 'invalid': return t('gptRecharge.sessionErrors.malformed')
    case 'incomplete': return t('gptRecharge.sessionErrors.incomplete')
    case 'expired': return t('gptRecharge.sessionErrors.expired')
    case 'rejected': return t('gptRecharge.sessionErrors.rejected')
    case 'failed': return t('gptRecharge.sessionErrors.failed')
    case 'unreadable': return t('gptRecharge.sessionErrors.unreadable')
    default: return ''
  }
})

/** 边框状态：只表达 session 有效性，不表达能否付款。 */
const sessionFieldState = computed<'neutral' | 'invalid' | 'valid'>(() => {
  if (sessionErrorText.value) return 'invalid'
  if (sessionVerdict.value === 'free' || sessionVerdict.value === 'subscribed') return 'valid'
  return 'neutral'
})

/**
 * 按钮禁用原因：只补会话侧的两种（核验中 / 核验没过）。
 * 没贴会话时按钮禁用但不再额外提示文案；非 Free、账号读不到这类账户级原因由上方账号卡的结论带承担。
 */
const payHint = computed(() => {
  switch (sessionVerdict.value) {
    case 'empty': return ''
    case 'pending': return t('gptRecharge.payHints.probing')
    case 'invalid':
    case 'incomplete':
    case 'expired':
    case 'rejected':
    case 'failed':
      return t('gptRecharge.payHints.notVerified')
    default: return ''
  }
})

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

/**
 * 付款按钮的放行条件（全部满足才可点）：
 * 选中了档位 + 填了联系方式 + 勾了授权 + 档位有货 + **这段会话确实通过了核验且账号当前是 Free**。
 * 会话侧只认 `sessionVerdict === 'free'`「同一个结论」：空 / 核验中 / 无效 / 不完整 / 已过期 / 被拒 /
 * 核验不可用 / 读不到账号 / 已订阅，一律不放行。以前这里只判"输入框非空"，随便粘点东西就能点亮按钮，
 * 属于把"能不能卖"的判定整个推给下单接口。
 */
const submitDisabled = computed(
  () =>
    submitting.value ||
    createdCheckout.value !== null ||
    selectedId.value === null ||
    !contact.value.trim() ||
    !consented.value ||
    sessionVerdict.value !== 'free' ||
    selectedSoldOut.value ||
    plans.value.every((p) => !isPlanInStock(p)),
)

/**
 * 表单冻结：提交中，或本单已创建（面板已出现）。
 * 面板出现后再改档位 / 联系方式只会让表单与已绑订单脱钩（好在这页已无第二次建单入口），
 * 所以直接冻住；会话框例外——那里用 readonly 而不是 disabled，买家仍要能选中复制自己贴的凭据。
 */
const formLocked = computed(() => submitting.value || createdCheckout.value !== null)

/**
 * 按钮右侧那行提示要提前说清「会开新标签页」，别让买家以为点了没反应。
 * 只在桌面且这段会话已经核验通过（按钮即将可用）时出现；移动端不开新标签，不提示。
 */
const showNewTabHint = computed(
  () => opensCheckoutInNewTab.value && sessionVerdict.value === 'free' && createdCheckout.value === null,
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
 * 探测失败的分类：4xx（限流除外）说明这段会话本身被服务端拒了 → rejected；
 * 5xx / 网络 / 其它 → failed（核验服务暂时不可用，换一段会话也没用）。
 * 限流按 failed 处理：那不是这段会话的问题，别引导买家反复重贴。
 */
const classifyProbeFailure = (err: any): 'rejected' | 'failed' => {
  const status = err?.status ?? err?.statusCode
  if (typeof status === 'number' && status >= 400 && status < 500 && status !== 429) return 'rejected'
  return 'failed'
}

/**
 * 当前路由指名的档位：四档 key 或内部测试档 mock001；无法识别为 null。
 * 测试模式只由 ?plan=mock001 进入，普通模式的目录与预选口径保持原样。
 */
const requestedPlanKey = computed(() => parseRechargePlanQuery(route.query.plan))
const rechargeMode = computed<RechargePlanMode>(
  () => (requestedPlanKey.value === TEST_PLAN_KEY ? 'mock' : 'normal'),
)

const isTestSku = (plan: RechargePlanItem): boolean =>
  typeof plan.sku_code === 'string' &&
  plan.sku_code.trim().toUpperCase() === TEST_SKU_CODE

/**
 * 目录按模式收口：
 * - mock 模式只保留 MOCK001（后端在测试渠道就绪时本就只回它，这里再防一层串档）；
 * - 普通模式绝不渲染内部测试 SKU（默认目录由后端排除，前端同样兜底）。
 * 测试模式下若 MOCK001 不可售/未就绪，结果是空或单条停售项，
 * 预选决策不会下沉到任何真实四档。
 */
const catalogForMode = (
  items: RechargePlanItem[],
  mode: RechargePlanMode,
): RechargePlanItem[] =>
  mode === 'mock'
    ? items.filter(isTestSku)
    : items.filter((item) => !isTestSku(item))

/**
 * 测试档价格是元小数串（如 "0.01"），用保留两位小数的货币格式化补出 ¥ 符号。
 * 不能用 formatPlanPrice：它面向整额套餐、maximumFractionDigits=0，
 * 会把 0.01 直接抹成 0。格式化后币种已并入符号，清空 currency 避免选择器
 * 在金额后再追加一个 "CNY" 代码；真实四档的原始 price/currency 完全不动。
 */
const normalizeDisplayPrices = (
  items: RechargePlanItem[],
  mode: RechargePlanMode,
): RechargePlanItem[] => {
  if (mode !== 'mock') return items
  return items.map((item) =>
    isTestSku(item)
      ? {
          ...item,
          price: formatMoney(item.price, item.currency, locale.value),
          currency: '',
        }
      : item,
  )
}

/**
 * 按当前 URL 里的 ?plan= 决定预选。目录已经拿到手时只重算不重取：
 * 首页「订阅」带的档位在站内是同一路由换 query，不需要为了换个档再打一次接口。
 */
const applyPlanSelection = () => {
  const requestedPlan = requestedPlanKey.value
  // mock001 对应内部 SKU 编码；真实档位走四档映射；未指定时传空串走「第一个可售档」。
  const requestedSkuCode =
    requestedPlan === TEST_PLAN_KEY
      ? TEST_SKU_CODE
      : requestedPlan
        ? PLAN_SKU_CODES[requestedPlan]
        : ''
  // 目录通常只含可售档；指名档缺货/未就绪时可能整条都不返回。两种情况都由决策函数统一处理：
  // 不预选 + 提示，绝不下沉到别的档（测试模式尤其不能回落到真实四档）。
  const selection = resolvePlanSelection(plans.value, requestedSkuCode)
  selectedId.value = selection.selectedId
  planUnavailable.value = selection.requestedUnavailable
  notice.value = selection.requestedUnavailable ? t('gptRecharge.planUnavailable') : ''
}

/** 递增的目录请求序号：模式快速来回切换时，迟到的旧响应一律丢弃，不得覆盖新目录。 */
let catalogSeq = 0

const loadPlans = async () => {
  const seq = ++catalogSeq
  const mode = rechargeMode.value
  loading.value = true
  error.value = ''
  try {
    await gptRechargeAPI.establishBrowser()
    const response = await gptRechargeAPI.plans(planRequestOptions(mode))
    if (seq !== catalogSeq) return
    const catalog = catalogForMode(parsePlanCatalog(response.data?.data), mode)
    plans.value = normalizeDisplayPrices(catalog, mode)
    applyPlanSelection()
  } catch (err: any) {
    if (seq !== catalogSeq) return
    error.value = resolveErrorMessage(err)
  } finally {
    // 只有最新一次请求能结束骨架态；过期请求的 finally 不能把新请求的 loading 提前关掉。
    if (seq === catalogSeq) loading.value = false
  }
}

// 同一路由换 query 分两种情况：
// - 模式切换（mock001 ↔ 真实档，或从空目录的 mock 切到普通档）：后端过滤条件变了，
//   必须按新模式重新拉目录——即使旧目录为空也不能跳过；
// - 同一模式内切换真实档位（如 plus→pro100）：目录不变，就地重算预选，不闪骨架、不发请求。
let lastMode: RechargePlanMode = rechargeMode.value
watch(
  () => route.query.plan,
  () => {
    // 支付成功等场景会跳到 /recharge/orders/:no，query 随之清空；那不是一次
    // 充值档模式切换，组件也即将卸载，不能再触发目录请求。
    if (route.path !== '/recharge') return
    const nextMode = rechargeMode.value
    if (nextMode !== lastMode) {
      lastMode = nextMode
      void loadPlans()
      return
    }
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
      probeFailure.value = 'failed'
      return false
    }
    sessionRef.value = ref
    probedText.value = text
    probeFailure.value = null
    return true
  } catch (err: any) {
    if (seq !== probeSeq) return false
    // 失败：输入原样保留，引用与卡片清空，允许继续编辑重试。
    // 会话类错误一律落到「输入框下方」，不再占用页面顶部那条 red alert（那里只留库存/网关这类全局错误）。
    sessionRef.value = ''
    accountInfo.value = null
    probedText.value = ''
    probeFailure.value = classifyProbeFailure(err)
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
  // 本地就能判死（不是 JSON / 缺必填字段 / 已过期）的不值得再打一次接口：
  // 框下已经给出了具体原因，服务端只会得到同一个结论，白跑一次还多一次失败日志。
  if (inspectSessionCredential(text).kind === 'issue') return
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
    probeFailure.value = null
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
  probeFailure.value = null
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

type ParsedPayStart = {
  interactionMode: string
  payUrl: string
  qrCode: string
  isQr: boolean
  qrContent: string
  createdAt: string
}

const parsePayStart = (data: any): ParsedPayStart => {
  const interactionMode = String(data?.interaction_mode || '').trim().toLowerCase()
  const payUrl = String(data?.pay_url || data?.pay_link || '')
  const qrCode = String(data?.qr_code || '').trim()
  const createdAt = String(data?.created_at || '')
  const isQrMode = interactionMode === 'qr'
  const qrContent = qrCode || (isQrMode ? payUrl : '')
  return {
    interactionMode,
    payUrl,
    qrCode,
    isQr: isQrMode && Boolean(qrContent),
    qrContent,
    createdAt,
  }
}

const refreshQRCode = async () => {
  const current = createdCheckout.value
  if (!current || current.mode !== 'qr' || current.refreshing) return
  current.refreshing = true
  const snapshot = current
  try {
    const response = await gptRechargeAPI.pay(snapshot.orderNo, {
      interaction_mode: 'qr',
      force_new: true,
    })
    const parsed = parsePayStart(response.data?.data || {})
    if (parsed.isQr) {
      createdCheckout.value = {
        ...snapshot,
        qrContent: parsed.qrContent,
        payUrl: parsed.payUrl || snapshot.payUrl,
        paymentCreatedAt: parsed.createdAt || snapshot.paymentCreatedAt,
        refreshing: false,
      }
      return
    }
    if (parsed.payUrl) {
      window.open(parsed.payUrl, '_blank', 'noopener')
    }
    createdCheckout.value = { ...snapshot, refreshing: false }
  } catch (err: any) {
    createdCheckout.value = { ...snapshot, refreshing: false }
    error.value = resolveErrorMessage(err)
  }
}

const openQRPayLink = () => {
  const current = createdCheckout.value
  if (!current || !current.payUrl) return
  window.open(current.payUrl, '_blank', 'noopener')
}

const reorderAfterExpiry = () => {
  const plan = route.query.plan
  void router.push(plan ? { path: '/recharge', query: { plan } } : '/recharge')
}

const handlePay = async () => {
  if (payFlowLock.value) return
  // 面板已经出现（本单已创建）：主按钮本该禁用，这里再兜一次，绝不第二次建单。
  if (createdCheckout.value) return
  payFlowLock.value = true
  try {
    await runPayFlow()
  } finally {
    payFlowLock.value = false
  }
}

const runPayFlow = async () => {
  let ref = sessionRef.value
  let orderBound = false
  let orderNo = ''
  try {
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
    // 会话闸：按钮已经按同一结论禁用，这里再兜一次（键盘 / 程序化触发）。
    // 只有「这段会话核验通过 + 账号确为 Free」才继续，其余一律不发请求。
    if (sessionVerdict.value !== 'free') return
    if (!consented.value) {
      error.value = t('gptRecharge.consentRequired')
      return
    }
    // 下单前最后一道库存闸：实时拉一次目录（禁缓存），确认当前套餐仍有库存。
    // 闸本身不可用（网络 / 500）同样不放行：不建单、不占卡。
    let livePlan: RechargePlanItem | undefined
    try {
      const liveResponse = await gptRechargeAPI.plans({
        ...planRequestOptions(rechargeMode.value),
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

    // 桌面端默认走本页扫码，不预开任何空白标签页（避免下单失败时"新标签闪一下又退回"）。
    // 仅当服务端回退到 redirect 收银台时才尝试新开标签；若被浏览器拦截，订单已落地，
    // 交给面板上的「继续付款」在当前标签页打开同一张单，绝不重复建单。移动端保持当前页跳转。
    const payOptions = paymentDeviceKind === 'desktop' ? { interaction_mode: 'qr' } : {}
    const payResponse = await gptRechargeAPI.pay(orderNo, payOptions)
    const payData = payResponse.data.data || {}
    const parsedPay = parsePayStart(payData)
    const payUrl = parsedPay.payUrl
    if (parsedPay.isQr) {
      const qrCheckout: CreatedCheckout = {
        mode: 'qr',
        orderNo,
        payUrl,
        qrContent: parsedPay.qrContent,
        paymentCreatedAt: parsedPay.createdAt,
        orderExpiresAt: null,
        refreshing: false,
      }
      createdCheckout.value = qrCheckout
      // 订单摘要只用于补订单过期的封顶时间；失败不阻塞二维码展示。
      void gptRechargeAPI.getOrder(orderNo).then((orderResponse) => {
        const expiresRaw = String(orderResponse.data?.data?.expires_at || '')
        if (expiresRaw && createdCheckout.value === qrCheckout) {
          createdCheckout.value = { ...qrCheckout, orderExpiresAt: expiresRaw }
        }
      }).catch(() => {})
      return
    }
    if (payUrl) {
      if (opensCheckoutInNewTab.value) {
        // 不用第三参 'noopener'：需要拿到句柄判断是否被拦截；成功后手动断开 opener，
        // 不给外部收银台反向控制原页面的能力。
        const opened = window.open(payUrl, '_blank')
        if (opened) {
          try {
            opened.opener = null
          } catch {
            /* 个别浏览器只读，断不掉也不影响跳转 */
          }
          createdCheckout.value = { mode: 'redirect', orderNo, payUrl, opened: true }
          return
        }
        createdCheckout.value = { mode: 'redirect', orderNo, payUrl, opened: false }
        return
      }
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
    // 引用已销毁，这段文本不再"核验通过"：立刻重新排队核验，别让按钮停在
    // 「正在核验账号…」却什么都没在跑（重验失败会如实落到框下的红字）。
    scheduleProbe(sessionText.value.trim())
    error.value = resolveErrorMessage(err)
  } finally {
    submitting.value = false
  }
}

/** 主操作：回订单页看进度（面板与非面板两条路都走这里）。 */
const viewOrderProgress = () => {
  const checkout = createdCheckout.value
  if (!checkout) return
  void router.push(`/recharge/orders/${encodeURIComponent(checkout.orderNo)}`)
}

/**
 * 被拦截时的兜底：订单已经建好，用**同一张单**的收银台地址在当前标签页继续付。
 * 绝不在这里调 createOrder —— 重复点多少次都只有这一张单。
 */
const continueCheckout = () => {
  const checkout = createdCheckout.value
  if (!checkout || checkout.mode !== 'redirect') return
  window.location.assign(checkout.payUrl)
}

/**
 * 「重新打开收银台」只复用面板里存着的 pay_url，绝不新建订单。
 * 再被拦截一次就把面板切回「继续付款」形态（同样的地址，同样的单）。
 */
const reopenCheckout = () => {
  const checkout = createdCheckout.value
  if (!checkout || checkout.mode !== 'redirect') return
  // 注意：不能用第三参 'noopener' —— 那样 window.open 会返回 null，和"被拦截"分不开，
  // 面板就没法判断到底开没开。改成拿到句柄再手动断开 opener，效果等价。
  const win = window.open(checkout.payUrl, '_blank')
  if (!win) {
    createdCheckout.value = { ...checkout, opened: false }
    return
  }
  try {
    win.opener = null
  } catch {
    /* 断不掉就算了，收银台地址是自家后端下发的 */
  }
}

onMounted(() => {
  syncPointerEnv()
  window.addEventListener('resize', syncPointerEnv)
  void loadPlans()
})
onUnmounted(() => {
  window.removeEventListener('resize', syncPointerEnv)
  if (probeTimer) {
    clearTimeout(probeTimer)
    probeTimer = null
  }
})
</script>

<style scoped>
/*
 * 会话框的边框只表达「这段 session 是否有效」：默认发丝线 / 聚焦蓝 / 核验失败红 / 核验成功绿。
 * 不表达「能不能付款」——非 Free 账号 session 有效时是绿框 + 按钮禁用 + 原因文案。
 * 用 scoped CSS 而不是叠 Tailwind 边框色：Textarea 自带 border-input，
 * 多个 border-* 工具类谁赢取决于生成顺序，靠 class 顺序压不住。
 */
.session-credential {
  border-color: var(--ui-border);
  transition:
    border-color 150ms ease,
    box-shadow 150ms ease;
}

.session-credential:hover:not(:disabled) {
  border-color: var(--ui-border-strong);
}

/* 聚焦蓝：站点 token --ui-info（亮 #175cd3 / 暗 #84adff），不是浏览器默认蓝 */
.session-credential:focus-visible {
  border-color: var(--ui-info);
  box-shadow: 0 0 0 3px var(--ui-info-soft);
}

/* 状态色写在聚焦规则之后：有效/无效比「正在输入」更该被看见 */
.session-credential[data-session-state='invalid'],
.session-credential[data-session-state='invalid']:focus-visible {
  border-color: var(--ui-danger);
  box-shadow: 0 0 0 3px var(--ui-danger-soft);
}

.session-credential[data-session-state='valid'],
.session-credential[data-session-state='valid']:focus-visible {
  border-color: var(--ui-success);
  box-shadow: 0 0 0 3px var(--ui-success-soft);
}

@media (prefers-reduced-motion: reduce) {
  .session-credential {
    transition: none;
  }
}
</style>
