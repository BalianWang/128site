import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import zhCN from '../src/i18n/locales/zh-CN.json'
import enUS from '../src/i18n/locales/en-US.json'
import { useAppStore } from '../src/stores/app'
import EmailChangeForm from '../src/components/security/EmailChangeForm.vue'
import AtelierRegister from '../src/templates/atelier/auth/Register.vue'
import AtelierForgot from '../src/templates/atelier/auth/Forgot.vue'
import ClassicRegister from '../src/views/auth/Register.vue'
import ClassicForgot from '../src/views/auth/Forgot.vue'
import VaultRegister from '../src/templates/vault/auth/Register.vue'
import VaultForgot from '../src/templates/vault/auth/Forgot.vue'

/**
 * 验证码有效期提示：`verify_code_ttl_minutes` 只认后端公开配置下发的值。
 *
 * 两条硬口径：
 * 1. 配置给了 10 → 页面上出现「验证码 10 分钟内有效」；配置给 25 → 出现 25（证明不是写死 10）。
 * 2. 字段缺失 / 非数字 / 非正数 → **完全不渲染**，绝不能出现「undefined 分钟内有效」。
 */

const hoisted = vi.hoisted(() => ({ configGet: vi.fn() }))

// 页面挂载会拉起 appStore.loadConfig → configAPI.get；其余接口只在点击时才用，统一给空桩。
vi.mock('../src/api', () => {
  const stubModule = () => new Proxy({}, { get: () => vi.fn() })
  return {
    configAPI: { get: hoisted.configGet },
    userAuthAPI: stubModule(),
    captchaAPI: stubModule(),
    userProfileAPI: stubModule(),
    userOrderAPI: stubModule(),
    guestOrderAPI: stubModule(),
    paymentAPI: stubModule(),
    walletAPI: stubModule(),
    giftCardAPI: stubModule(),
    affiliateAPI: stubModule(),
    resellerAPI: stubModule(),
    apiCredentialAPI: stubModule(),
    gptRechargeAPI: stubModule(),
    parsePlanCatalog: (raw: { plans?: unknown[] } | null) => raw?.plans ?? [],
  }
})

// SEO 头与本题无关（appStore 在 setup 里调 useHead，只读用例不需要真 unhead 实例）
vi.mock('@unhead/vue', () => ({ useHead: () => ({}) }))
vi.mock('../src/composables/usePageSeo', () => ({ usePageSeo: () => {} }))

const HINT_FRAGMENT = '分钟内有效'

const siteConfig = (extra: Record<string, unknown> = {}) => ({
  data: {
    data: {
      brand: { site_name: '128PLUS' },
      registration_enabled: true,
      email_verification_enabled: true,
      captcha: { provider: 'none' },
      ...extra,
    },
  },
})

const buildI18n = (locale = 'zh-CN') =>
  locale === 'en-US'
    ? createI18n({ legacy: false, locale, messages: { 'en-US': enUS } })
    : createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })

const buildRouter = async () => {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/auth/login', name: 'login', component: { template: '<div />' } },
      { path: '/auth/register', name: 'register', component: { template: '<div />' } },
      { path: '/auth/forgot', name: 'forgot', component: { template: '<div />' } },
      { path: '/privacy', name: 'privacy', component: { template: '<div />' } },
      { path: '/terms', name: 'terms', component: { template: '<div />' } },
      { path: '/:pathMatch(.*)*', name: 'fallback', component: { template: '<div />' } },
    ],
  })
  await router.push('/auth/register')
  await router.isReady()
  return router
}

const mountPage = async (component: unknown, path = '/auth/register', locale = 'zh-CN') => {
  const router = await buildRouter()
  await router.push(path)
  const pinia = createPinia()
  setActivePinia(pinia)
  const wrapper = mount(component as never, {
    global: { plugins: [pinia, buildI18n(locale), router] },
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

/** 找到页面上的有效期提示（不依赖具体模板标签，只看文案）。 */
const hintText = (wrapper: { findAll: (sel: string) => { text: () => string }[] }) =>
  wrapper
    .findAll('p, span, small, div')
    .map((node) => node.text().trim())
    .find((text) => text.includes(HINT_FRAGMENT) && text.length < 60) || ''

const PAGES: Array<{ name: string; component: unknown; path: string }> = [
  { name: 'atelier 注册页', component: AtelierRegister, path: '/auth/register' },
  { name: 'atelier 找回密码页', component: AtelierForgot, path: '/auth/forgot' },
  { name: 'classic 注册页', component: ClassicRegister, path: '/auth/register' },
  { name: 'classic 找回密码页', component: ClassicForgot, path: '/auth/forgot' },
  { name: 'vault 注册页', component: VaultRegister, path: '/auth/register' },
  { name: 'vault 找回密码页', component: VaultForgot, path: '/auth/forgot' },
]

beforeEach(() => {
  hoisted.configGet.mockReset()
})

describe('验证码有效期提示：注册/找回密码页', () => {
  it('配置下发 10 → 每个页面都出现「验证码 10 分钟内有效，请及时使用」', async () => {
    for (const page of PAGES) {
      hoisted.configGet.mockResolvedValue(siteConfig({ verify_code_ttl_minutes: 10 }))
      const wrapper = await mountPage(page.component, page.path)
      const expected = zhCN.auth.common.codeTtlHint.replace('{minutes}', '10')
      expect(wrapper.text(), `${page.name} 应渲染有效期提示`).toContain(expected)
      expect(wrapper.text()).not.toContain('undefined')
      wrapper.unmount()
    }
  })

  it('配置下发 25 → 文案跟着配置走（不是写死 10）', async () => {
    for (const page of PAGES) {
      hoisted.configGet.mockResolvedValue(siteConfig({ verify_code_ttl_minutes: 25 }))
      const wrapper = await mountPage(page.component, page.path)
      expect(wrapper.text(), `${page.name} 应渲染 25`).toContain(zhCN.auth.common.codeTtlHint.replace('{minutes}', '25'))
      wrapper.unmount()
    }
  })

  it('配置缺失 → 一个字都不渲染', async () => {
    for (const page of PAGES) {
      hoisted.configGet.mockResolvedValue(siteConfig())
      const wrapper = await mountPage(page.component, page.path)
      expect(hintText(wrapper), `${page.name} 配置缺失时不该有提示`).toBe('')
      expect(wrapper.text()).not.toContain('undefined')
      wrapper.unmount()
    }
  })

  it('配置非数字 / 非正数 → 同样不渲染', async () => {
    for (const bad of ['abc', null, 0, -5, '']) {
      for (const page of PAGES) {
        hoisted.configGet.mockResolvedValue(siteConfig({ verify_code_ttl_minutes: bad }))
        const wrapper = await mountPage(page.component, page.path)
        expect(hintText(wrapper), `${page.name} 配置=${String(bad)} 时不该有提示`).toBe('')
        wrapper.unmount()
      }
    }
  })
})

describe('验证码有效期提示：换邮箱表单', () => {
  const mountForm = async (config: Record<string, unknown>, locale = 'zh-CN') => {
    const pinia = createPinia()
    setActivePinia(pinia)
    const appStore = useAppStore()
    appStore.config = config
    const wrapper = mount(EmailChangeForm, {
      props: {
        currentEmailDisplay: 'buyer@example.com',
        requiresOldEmailCode: true,
        newEmail: 'new@example.com',
        oldCode: '',
        newCode: '',
        sendingCode: false,
        oldCodeCooldown: 0,
        newCodeCooldown: 0,
        changingEmail: false,
      },
      global: { plugins: [pinia, buildI18n(locale)] },
      attachTo: document.body,
    })
    await flushPromises()
    return wrapper
  }

  it('配置 10 → 新旧两个验证码行下面都出现提示', async () => {
    const wrapper = await mountForm({ verify_code_ttl_minutes: 10 })
    const expected = zhCN.auth.common.codeTtlHint.replace('{minutes}', '10')
    expect(wrapper.findAll('p').filter((node) => node.text().trim() === expected)).toHaveLength(2)
    wrapper.unmount()
  })

  it('配置缺失 → 不渲染', async () => {
    const wrapper = await mountForm({})
    expect(hintText(wrapper)).toBe('')
    expect(wrapper.text()).not.toContain('undefined')
    wrapper.unmount()
  })

  it('配置 1 → 英文用单数「1 minute」，不出现「1 minutes」；中文仍是「1 分钟」', async () => {
    const en = await mountForm({ verify_code_ttl_minutes: 1 }, 'en-US')
    expect(en.text()).toContain('This code is valid for 1 minute. Use it soon.')
    expect(en.text()).not.toContain('1 minutes')
    en.unmount()

    const zh = await mountForm({ verify_code_ttl_minutes: 1 })
    expect(zh.text()).toContain('验证码 1 分钟内有效，请及时使用')
    zh.unmount()
  })

  it('配置是非整数（10.5）→ 不渲染：不能把小数悄悄取整成 10', async () => {
    for (const bad of [10.5, '10.5']) {
      const wrapper = await mountForm({ verify_code_ttl_minutes: bad })
      expect(hintText(wrapper), `配置=${String(bad)} 时不该有提示`).toBe('')
      wrapper.unmount()
    }
  })
})