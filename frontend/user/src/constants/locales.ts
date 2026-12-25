/**
 * 站点支持的语言单一来源。
 *
 * 放在叶子模块里（不 import 任何东西），让 i18n 与数据模块共用同一份清单：
 * 以后新增语言只改这里，不会出现「界面切了、证言静默回退简体」的混排。
 */
export const SUPPORTED_LOCALES = ['zh-CN', 'zh-TW', 'en-US'] as const

export type SiteLocale = (typeof SUPPORTED_LOCALES)[number]

export function isSiteLocale(value: string): value is SiteLocale {
  return (SUPPORTED_LOCALES as readonly string[]).includes(value)
}