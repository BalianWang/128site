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

/** 月费（分）：Plus 128 元，Pro 三档暂定 598 元；定价落地后以商品页价格为准 */
export const PLAN_PRICES_CENTS: Record<PlanKey, number> = {
  plus: 12800,
  pro100: 59800,
  pro200: 59800,
  pro500: 59800,
}

/** 运营推荐档位：默认选中，并打「最受欢迎」 */
export const POPULAR_PLAN: PlanKey = 'pro100'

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
 * 小数位抹掉是因为套餐价是整额，标价不该出现 128.00。
 */
export const formatPlanPrice = (cents: number, currency: string, locale: string): string =>
  new Intl.NumberFormat(locale, {
    style: 'currency',
    currency: currency || 'CNY',
    currencyDisplay: 'narrowSymbol',
    maximumFractionDigits: 0,
  }).format(cents / 100)
