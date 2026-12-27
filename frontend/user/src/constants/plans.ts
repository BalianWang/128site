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

/**
 * 从可售目录里挑出 query 指定的档：SKU 编码大小写不敏感；缺货或没有该档返回 null，
 * 调用方据此提示「所选套餐暂不可售」，而不是退而选别的档。
 */
export const pickPlanForSkuCode = <T extends { sku_code: string; saleable: boolean }>(
  plans: readonly T[],
  skuCode: string,
): T | null => {
  const wanted = skuCode.trim().toUpperCase()
  if (!wanted) return null
  const target = plans.find((plan) => plan.sku_code.trim().toUpperCase() === wanted)
  return target && target.saleable ? target : null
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
