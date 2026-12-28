import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { ref } from 'vue'
import { createI18n } from 'vue-i18n'
import zhCN from '../src/i18n/locales/zh-CN.json'

/**
 * 首页「联系我们」那对入口卡：等宽等高 + 光学对齐 + hover/focus 一致。
 *
 * 背景（截图 7）：两张卡曾是「按内容撑开」的胶囊 —— 宽度跟着文案走（不等宽），
 * 图标盒一样大但 QQ 长构图被塞成 h-5 w-auto（≈14×20），微信 h-5 w-5 满盒绿，
 * 视觉重量差一倍，读作"随手拼的"。
 *
 * 这里守两条口径：
 * 1. 尺寸类**逐字相同**（同一份类名，不是"看起来差不多"）；
 * 2. 图形尺寸**按品牌比例常量断言**（QQ 26 / 微信 22），防止后续又统一成同一个值。
 */

/** 图形尺寸（px）——改这两个值必须先想清楚为什么两个比例差 ~1.4 的标记要一样大。 */
const QQ_GLYPH_HEIGHT = '26px'
const WECHAT_GLYPH_SIZE = '22px'

/** 图标盒（两张卡必须同一套）。 */
const BOX_CLASS = ['h-10', 'w-10', 'rounded-xl']
/** 卡片必须共有的尺寸/形态类。 */
const CARD_SHAPE_CLASS = ['h-16', 'w-full', 'rounded-xl', 'border-hairline', 'bg-surface-soft', 'px-4']
/** 交互三件套：hover 底色 + 边框微深 + focus 环，两卡一致。 */
const CARD_INTERACTION_CLASS = [
  'hover:border-hairline-strong',
  'hover:bg-muted/40',
  'focus-visible:ring-2',
  'focus-visible:ring-ring',
]

// Footer 依赖站点配置与路由；这里只审入口卡的视觉契约，把配置层打桩。
vi.mock('../src/composables/useFooterConfig', () => ({
  useFooterConfig: () => ({
    config: ref({}),
    currentYear: 2026,
    brandSiteName: '128PLUS',
    brandLogo: '',
    brandDescription: '测试站点',
    quickLinks: [],
    footerLinks: [],
  }),
}))

const i18n = createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })

/** 真实渲染 Footer（入口卡就在里面），只把 router-link 换成普通 a。 */
const mountFooter = async () => {
  const Footer = (await import('../src/components/Footer.vue')).default
  const wrapper = mount(Footer, {
    global: {
      plugins: [i18n],
      stubs: { RouterLink: { template: '<a><slot /></a>' } },
    },
  })
  const cards = wrapper.findAll('button').filter((b) => b.classes().includes('h-16'))
  // 先断言数量再取下标：h-16 被改掉时给出"找不到卡"的直接原因，而不是 Cannot read properties of undefined
  expect(cards, '页脚里应有且只有两张 h-16 入口卡').toHaveLength(2)
  return { wrapper, cards }
}

describe('首页联系我们：两张入口卡', () => {
  it('两张卡是同一套类名：等高 h-16、同宽 w-full、同 rounded-xl 与发丝边', async () => {
    const { wrapper, cards } = await mountFooter()
    expect(cards).toHaveLength(2)

    const [qq, wechat] = cards
    // 逐字相同：不是"都包含某几个类"，而是整串类名一致（差异只允许在图形与文案上）
    expect(qq.attributes('class')).toBe(wechat.attributes('class'))

    for (const card of cards) {
      expect(card.classes()).toEqual(expect.arrayContaining(CARD_SHAPE_CLASS))
      expect(card.classes()).toEqual(expect.arrayContaining(CARD_INTERACTION_CLASS))
      expect(card.classes()).toContain('border')
    }
    wrapper.unmount()
  })

  it('图标盒同为 40×40 rounded-xl，图形尺寸按品牌比例取 26 / 22（不是同一个值）', async () => {
    const { wrapper, cards } = await mountFooter()
    const [qq, wechat] = cards

    const boxOf = (card: (typeof cards)[number]) => card.get('span[aria-hidden="true"]')
    const qqBox = boxOf(qq)
    const wechatBox = boxOf(wechat)

    for (const box of [qqBox, wechatBox]) {
      expect(box.classes()).toEqual(expect.arrayContaining(BOX_CLASS))
      expect(box.classes()).toContain('bg-foreground/[0.04]')
    }
    // 盒子尺寸一致，才有"同框不同图"的可比性
    expect(qqBox.classes().sort()).toEqual(wechatBox.classes().sort())

    // QQ 只定高度，宽度交给 viewBox 比例（w-auto），否则长构图会被拉扁
    const qqGlyph = qqBox.get('svg')
    expect(qqGlyph.classes()).toContain(`h-[${QQ_GLYPH_HEIGHT}]`)
    expect(qqGlyph.classes()).toContain('w-auto')

    // 微信是满色方块，按边长给；暗色走 hidden dark:block 的白色变体，尺寸随同一份 class
    const wechatGlyphs = wechatBox.findAll('svg')
    expect(wechatGlyphs).toHaveLength(2)
    for (const glyph of wechatGlyphs) {
      expect(glyph.classes()).toContain(`h-[${WECHAT_GLYPH_SIZE}]`)
      expect(glyph.classes()).toContain(`w-[${WECHAT_GLYPH_SIZE}]`)
    }

    // 硬约束：两个品牌的图形尺寸刻意不同，防止后续被"统一"回一个值
    expect(QQ_GLYPH_HEIGHT).not.toBe(WECHAT_GLYPH_SIZE)
    expect(qqGlyph.classes().join(' ')).not.toContain(`h-[${WECHAT_GLYPH_SIZE}]`)
    wrapper.unmount()
  })

  it('信息层级：14px 主标题 + 可选 12px 副标题 + 16px 箭头（hover 右移 2px）', async () => {
    const { wrapper, cards } = await mountFooter()
    const [qq, wechat] = cards

    for (const card of [qq, wechat]) {
      const texts = card.findAll('span > span')
      expect(texts[0].classes()).toEqual(expect.arrayContaining(['text-sm', 'font-medium']))
      expect(texts[1].classes()).toEqual(expect.arrayContaining(['text-xs', 'text-muted-foreground', 'truncate']))
      // 窄屏不溢出：文字区可压缩、箭头不被挤走
      expect(card.get('span.min-w-0').exists()).toBe(true)
      const chevron = card.get('svg.h-4')
      expect(chevron.classes()).toEqual(expect.arrayContaining(['h-4', 'w-4', 'shrink-0', 'text-muted-foreground']))
      expect(chevron.classes()).toContain('group-hover:translate-x-0.5')
    }
    // 文案各自独立（不是复制粘贴成同一个标题）
    expect(qq.text()).toContain(zhCN.contactQr.qq)
    expect(qq.text()).toContain(zhCN.contactQr.qqSubtitle)
    expect(wechat.text()).toContain(zhCN.contactQr.wechat)
    expect(wechat.text()).toContain(zhCN.contactQr.wechatSubtitle)
    wrapper.unmount()
  })

  it('点击行为不变：各自打开对应渠道的二维码弹层', async () => {
    const { wrapper, cards } = await mountFooter()
    // 弹层走 Teleport 到 body，只能在 document 上找
    await cards[0].trigger('click')
    await flushPromises()
    expect(document.querySelector('[role="dialog"]')?.textContent).toContain(zhCN.contactQr.qqTitle)

    await cards[1].trigger('click')
    await flushPromises()
    expect(document.querySelector('[role="dialog"]')?.textContent).toContain(zhCN.contactQr.wechatTitle)

    wrapper.unmount()
    document.body.innerHTML = ''
  })

  it('布局：桌面两列并排、窄屏单列同宽（xl 起 grid-cols-2）', async () => {
    const { wrapper, cards } = await mountFooter()
    const grid = cards[0].element.parentElement as HTMLElement
    expect(grid.className).toContain('grid')
    expect(grid.className).toContain('grid-cols-1')
    expect(grid.className).toContain('gap-4')
    expect(grid.className).toContain('xl:grid-cols-2')
    // 375px 下不溢出：卡片不设固定宽度，靠 w-full 撑满单列
    for (const card of cards) {
      expect(card.classes()).toContain('w-full')
      expect(card.classes().join(' ')).not.toMatch(/\bw-\[\d/)
    }
    wrapper.unmount()
  })
})