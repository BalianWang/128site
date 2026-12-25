import { createI18n } from 'vue-i18n'
// 默认语言（兜底语言）静态打包，其余语言按需动态加载
import zhCN from './locales/zh-CN.json'
import { SUPPORTED_LOCALES, isSiteLocale, type SiteLocale } from '../constants/locales.ts'

// 语言清单的单一来源在 constants/locales.ts：新增语言只改那里
const supportedLocales: readonly string[] = SUPPORTED_LOCALES

// 非默认语言的懒加载器：切换语言时才下载对应语言包 chunk
// 类型上要求「除默认语言外」每个语言都配一个加载器：新增第 4 个语言时编译期就会拦下
const localeLoaders: Record<Exclude<SiteLocale, 'zh-CN'>, () => Promise<{ default: Record<string, unknown> }>> = {
    'zh-TW': () => import('./locales/zh-TW.json'),
    'en-US': () => import('./locales/en-US.json'),
}

const loadedLocales = new Set(['zh-CN'])

export function detectLocale(): string {
    const saved = localStorage.getItem('locale')
    if (saved && supportedLocales.includes(saved)) return saved

    const browserLang = navigator.language || ''
    if (supportedLocales.includes(browserLang)) return browserLang

    const langPrefix = browserLang.split('-')[0]
    if (langPrefix === 'zh') {
        if (browserLang.includes('TW') || browserLang.includes('HK') || browserLang.includes('Hant')) {
            return 'zh-TW'
        }
        return 'zh-CN'
    }
    if (langPrefix === 'en') return 'en-US'

    return 'zh-CN'
}

const i18n = createI18n({
    legacy: false,
    locale: 'zh-CN',
    fallbackLocale: 'zh-CN',
    // 键断言为 string，避免 locale 类型被收窄为 "zh-CN" 字面量（其余语言在运行时动态注入）
    messages: { 'zh-CN': zhCN } as Record<string, typeof zhCN>,
})

async function loadLocaleMessages(locale: SiteLocale): Promise<void> {
    if (loadedLocales.has(locale)) return
    // 默认语言静态打包，没有加载器；其余语言由上面的 Record 类型保证一定存在
    const loader = locale === 'zh-CN' ? undefined : localeLoaders[locale]
    if (!loader) return
    const messages = await loader()
    i18n.global.setLocaleMessage(locale, (messages.default ?? messages) as any)
    loadedLocales.add(locale)
}

// 记录最新一次切换请求，防止快速连续切换时慢加载的旧请求覆盖新选择
let pendingLocale = ''

// 切换语言：先确保语言包加载完成再更新 locale，避免闪现缺失文案。
// 语言包加载失败时保持当前语言不变，避免整页文案退化为 key。
export async function setI18nLocale(locale: string): Promise<void> {
    if (!isSiteLocale(locale)) return
    pendingLocale = locale
    try {
        await loadLocaleMessages(locale)
    } catch (error) {
        console.error(`Failed to load locale messages: ${locale}`, error)
        return
    }
    if (pendingLocale !== locale) return
    i18n.global.locale.value = locale
}

// 空闲时预取其余语言包：让语言切换即时生效，也避免部署更新后旧页面
// 再切语言时请求已失效的旧 chunk（预取时已进入浏览器缓存）
export function warmupLocaleMessages(): void {
    if (typeof window === 'undefined') return

    const prefetch = () => {
        // 键集就是「除默认语言外的全部语言」，由 Record 类型保证
        for (const locale of Object.keys(localeLoaders) as Array<Exclude<SiteLocale, 'zh-CN'>>) {
            void loadLocaleMessages(locale).catch(() => {
                // 预取失败静默忽略，实际切换时会重试并走 setI18nLocale 的错误处理
            })
        }
    }

    if ('requestIdleCallback' in window && typeof window.requestIdleCallback === 'function') {
        window.requestIdleCallback(prefetch, { timeout: 3000 })
        return
    }
    window.setTimeout(prefetch, 1000)
}

export default i18n
