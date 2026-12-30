import type { Component } from 'vue'
import {
  Ban,
  Bot,
  Brain,
  Code2,
  FolderOpen,
  Gauge,
  HardDrive,
  Image as ImageIcon,
  Layers,
  Rocket,
  Sparkles,
  Wallet,
  Zap,
} from 'lucide-vue-next'

/**
 * 订阅方案档位（顺序即页面顺序）：Plus 与 Pro 的三个周额度档位。
 * 文案在 i18n 的 home.plans.<key> 下，这里只放不会翻译的东西。
 */
export const PLAN_KEYS = ['plus', 'pro100', 'pro200', 'pro500'] as const

export type PlanKey = (typeof PLAN_KEYS)[number]

/**
 * 月费（分）。唯一事实源是设计文档 §16.1 的套餐表，与后台 SKU 单价逐档一致：
 * Plus 128 / Pro100 658 / Pro200 1128 / Pro500 3128。
 * 改价必须同时改后台 SKU 与本表——回归用例会钉住这四组数字，避免再出现
 * 「页面写着暂定 598、后台实际 658」的漂移。
 */
export const PLAN_PRICES_CENTS: Record<PlanKey, number> = {
  plus: 12800,
  pro100: 65800,
  pro200: 112800,
  pro500: 312800,
}

/** 运营推荐档位：默认选中，并打「最受欢迎」（默认推最便宜的 128 元 Plus 档） */
export const POPULAR_PLAN: PlanKey = 'plus'

/**
 * 档位 → 后台 SKU 编码。首页「订阅」把档位带进 /recharge?plan=，充值页用它匹配
 * `/plans` 返回的 `sku_code` 完成预选；这是前后端唯一的一处档位映射，
 * 与后端 `contract.MatchSKUPlan` 的 CDK 前缀表一一对应（PLUS-/PRO5-/PRO20-/PRO50-）。
 */
export const PLAN_SKU_CODES: Record<PlanKey, string> = {
  plus: 'PLUS',
  pro100: 'PRO5',
  pro200: 'PRO20',
  pro500: 'PRO50',
}

/**
 * 解析 /recharge?plan=... 的档位参数：大小写不敏感、数组取首项，
 * 无法识别一律返回 null（页面按「未指定档位」处理，不猜也不静默落到别的档）。
 */
export const parsePlanQuery = (raw: unknown): PlanKey | null => {
  const value = Array.isArray(raw) ? raw[0] : raw
  if (typeof value !== 'string') return null
  const key = value.trim().toLowerCase()
  return (PLAN_KEYS as readonly string[]).includes(key) ? (key as PlanKey) : null
}

/** 首页「订阅」的跳转目标：档位随 query 带进充值页，绝不指向商品中心。 */
export const planSubscribeTarget = (planKey: PlanKey) => ({
  path: '/recharge',
  query: { plan: planKey },
})

/**
 * 内部测试 SKU（Task 6 后端白名单、Task 8 仅在测试渠道就绪时下发）。
 * 它不属于对外四档：PLAN_KEYS / PLAN_SKU_CODES 保持四档不变，
 * planKeyOfSkuCode('MOCK001') 也必须是 null。仅由 ?plan=mock001 进入的
 * 测试模式使用，首页/导航不提供静态入口。
 */
export const TEST_PLAN_KEY = 'mock001'
export const TEST_SKU_CODE = 'MOCK001'

/** 充值页目录模式：普通对外目录，或只含内部测试 SKU 的直连测试目录。 */
export type RechargePlanMode = 'normal' | 'mock'

/**
 * 解析充值页 ?plan=：在四档 key 之外额外接受内部测试档 mock001
 * （大小写不敏感、去空白、数组取首项）。其余无法识别的值返回 null，
 * 与 parsePlanQuery 同样不猜档位。
 */
export const parseRechargePlanQuery = (
  raw: unknown,
): PlanKey | typeof TEST_PLAN_KEY | null => {
  const value = Array.isArray(raw) ? raw[0] : raw
  if (typeof value !== 'string') return null
  const key = value.trim().toLowerCase()
  if (key === TEST_PLAN_KEY) return TEST_PLAN_KEY
  return (PLAN_KEYS as readonly string[]).includes(key) ? (key as PlanKey) : null
}

/**
 * 目录请求参数按模式统一：
 * - mock：带 `plan=mock001` 过滤，后端只回测试 SKU；
 * - normal：不带 plan（与既有 SAME_ORIGIN 同站凭据语义完全一致）。
 * 初始目录加载与支付前实时库存闸共用这一份，避免两处参数漂移。
 */
export const planRequestOptions = (mode: RechargePlanMode): {
  plan?: typeof TEST_PLAN_KEY
  credentials: 'same-origin'
} =>
  mode === 'mock'
    ? { plan: TEST_PLAN_KEY, credentials: 'same-origin' }
    : { credentials: 'same-origin' }

/** 预选决策只看这三类字段：目录条目身份、是否可售、库存计数。 */
export type PlanCatalogEntry = { sku_id: string; sku_code: string; saleable: boolean; available?: unknown }

export type PlanSelection = {
  /** 命中的可售档；null 表示不预选，交给买家自己点。 */
  selectedId: string | null
  /** query 指名了档位、但目录里没有该档或它不可售：页面必须提示，且不得换成别的档。 */
  requestedUnavailable: boolean
}

/**
 * 充值页的预选决策（唯一实现，组件只负责把它写进 UI 状态）：
 * - 指定了档位且该档可售 → 选中它；
 * - 指定了档位但缺货/不在目录 → 不预选，并标记需要提示（绝不退而选别的档）；
 * - 没指定档位（直接打开 /recharge，或 ?plan= 是认不出来的垃圾值）→ 选**第一个可售档**；
 *   全都不可售时返回 null，由页面按现有口径提示 + 禁用，不猜一个买不了的档。
 * SKU 编码大小写不敏感（后端 NormalizeSKUCode 下发大写）。
 */
export const resolvePlanSelection = (
  plans: readonly PlanCatalogEntry[],
  requestedSkuCode: string,
): PlanSelection => {
  const wanted = requestedSkuCode.trim().toUpperCase()
  if (wanted) {
    const target = plans.find((plan) => plan.sku_code.trim().toUpperCase() === wanted)
    if (target && target.saleable) return { selectedId: target.sku_id, requestedUnavailable: false }
    return { selectedId: null, requestedUnavailable: true }
  }
  // 可售 = 开售闸放行 + 有货；available 读不到按"还能买"处理（与全站口径一致：读不到不拦人）
  const firstOnSale = plans.find(
    (plan) => plan.saleable && planAvailability(plan.available) !== 'out',
  )
  return { selectedId: firstOnSale?.sku_id ?? null, requestedUnavailable: false }
}

/**
 * 单档库存三态。卡片按钮要靠它区分「订阅」与「联系客服补货」，
 * 所以「拿不到」必须独立成 unknown 而不是折叠成 0 或 1：
 * - in      目录给了 available > 0，确认有货
 * - out     目录给了 available === 0，确认售罄
 * - unknown 目录没返回这一档 / available 字段缺失 / 整个目录请求失败
 *
 * unknown 一律按「有货」对待（按钮仍是可点的「订阅」），由充值页点击时的实时
 * 库存闸兜底——绝不把「读不到」当成「售罄」去拦买家（读不到就放行，与全站
 * 库存口径一致：拦人的地方在看得到实时库存的那一侧）。
 */
export type PlanAvailability = 'in' | 'out' | 'unknown'

/** available 是后端整数字段；缺失 / 非数字 / 负数一律 unknown，不做"猜 0"。 */
export const planAvailability = (available: unknown): PlanAvailability => {
  const count = typeof available === 'number' ? available : Number.NaN
  if (!Number.isFinite(count) || count < 0) return 'unknown'
  return count > 0 ? 'in' : 'out'
}

/** SKU 编码 → 档位 key（PLAN_SKU_CODES 的反查）；目录里出现不认识的编码返回 null。 */
export const planKeyOfSkuCode = (skuCode: string): PlanKey | null => {
  const wanted = skuCode.trim().toUpperCase()
  if (!wanted) return null
  const hit = (PLAN_KEYS as readonly PlanKey[]).find((key) => PLAN_SKU_CODES[key] === wanted)
  return hit ?? null
}

/** 逐档库存表：目录里没出现的档不在表里，调用方按 unknown 处理。 */
export type PlanStockMap = Partial<Record<PlanKey, PlanAvailability>>

/**
 * 目录条目 → 逐档库存。只认 sku_code 与 available 两个字段：
 * `saleable === false` 不翻译成「售罄」（停售 / 闸门未开与「缺货补货」是两件事，
 * 那种情况该由充值页的"暂停售卖"文案解释，而不是催买家去找客服补货）。
 * 目录可能一条都不返回（开售闸未就绪时后端回空数组），此时表为空 = 全 unknown。
 */
export const planStockFromCatalog = (
  items: readonly { sku_code?: unknown; available?: unknown }[],
): PlanStockMap => {
  const stock: PlanStockMap = {}
  for (const item of items) {
    const key = typeof item.sku_code === 'string' ? planKeyOfSkuCode(item.sku_code) : null
    if (!key) continue
    stock[key] = planAvailability(item.available)
  }
  return stock
}

/**
 * 逐条权益的图标，下标与 i18n 的 benefits 数组一一对应。
 * 条数对不上时多出来的条目退化成勾（见 PlanCard），不会渲染空图标。
 */
export const PLAN_BENEFIT_ICONS: Record<PlanKey, Component[]> = {
  plus: [Brain, Bot, ImageIcon, Layers, Code2, HardDrive, FolderOpen, Wallet, Ban],
  pro100: [Sparkles, Bot, Gauge, HardDrive, Rocket, Ban],
  pro200: [Zap, Sparkles, Bot, Gauge, HardDrive, Rocket, Ban],
  pro500: [Zap, Sparkles, Bot, Gauge, HardDrive, Rocket, Ban],
}

/**
 * 月费展示：分 → 整额金额。
 * narrowSymbol 保证任何 locale 下人民币都是 ¥（不会变成 en-US 的 CN¥），
 * 小数位抹掉是因为套餐价是整额，标价不该出现 128.00；
 * useGrouping 关掉是因为四位数档位（1128 / 3128）要按价目表的写法原样呈现，
 * 不该被 Intl 按 locale 插成 ¥1,088（同一张卡片在不同语言下位数分隔不一致）。
 */
export const formatPlanPrice = (cents: number, currency: string, locale: string): string =>
  new Intl.NumberFormat(locale, {
    style: 'currency',
    currency: currency || 'CNY',
    currencyDisplay: 'narrowSymbol',
    maximumFractionDigits: 0,
    useGrouping: false,
  }).format(cents / 100)
