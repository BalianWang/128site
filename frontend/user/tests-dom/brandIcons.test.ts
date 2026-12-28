import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import zhCN from '../src/i18n/locales/zh-CN.json'
import ContactGlyph from '../src/components/ContactGlyph.vue'
import ContactQrDialog from '../src/components/ContactQrDialog.vue'
import { AlipayGlyph, QqGlyph, WechatGlyph } from '../src/components/BrandIcons'

/**
 * 品牌图标守卫（视觉规范的可执行部分）。
 *
 * 守三件事：
 * 1) QQ 企鹅的 viewBox 比例 ≈0.729 且 svg 上不许出现 width/height
 *    —— 上游 qq.svg 根节点自带 width="1200" height="800"，谁把它内联回来，企鹅就会被压扁；
 * 2) 联系入口是 36/40px 圆角方形（rounded-xl），不是 rounded-full（圆形容器会切掉长构图企鹅）；
 * 3) 微信在暗色主题切白图、支付宝图标恒为白色官方图形。
 *
 * 说明：jsdom 没有布局引擎，算不出「渲染出来的像素宽高」，所以「宽高比」在用例里落成
 * viewBox 比例 + 无 width/height 属性 + 宽度交给 `w-auto`（由高度和 viewBox 推出宽度）三者同时成立。
 */

const i18n = createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zhCN } })

const QQ_VIEWBOX = '-18.15 -35.9725 157.3 215.835'

describe('品牌图标：官方图形未被篡改', () => {
  it('QQ 企鹅保持官方 viewBox、比例 ≈0.729，且不带宽高属性', () => {
    const wrapper = mount(QqGlyph, { props: { class: 'h-5 w-auto' } })
    const svg = wrapper.get('svg')
    expect(svg.attributes('viewBox')).toBe(QQ_VIEWBOX)
    expect(svg.attributes('width')).toBeUndefined()
    expect(svg.attributes('height')).toBeUndefined()
    // 宽度只能由 w-auto 交给 viewBox，任何固定宽度都会破坏比例
    expect(svg.classes()).toContain('w-auto')

    const [, , w, h] = QQ_VIEWBOX.split(' ').map(Number)
    expect(w / h).toBeCloseTo(0.729, 3)
    wrapper.unmount()
  })

  it('微信 512×512、支付宝 24×24 官方 viewBox，且不带宽高属性', () => {
    for (const [name, comp, viewBox] of [
      ['wechat', WechatGlyph, '0 0 512 512'],
      ['alipay-dark', AlipayGlyph, '0 0 24 24'],
    ] as const) {
      const wrapper = mount(comp as never)
      const svg = wrapper.get('svg')
      expect(svg.attributes('viewBox'), `${name} 应为 ${viewBox}`).toBe(viewBox)
      expect(svg.attributes('width'), `${name} 不许带 width`).toBeUndefined()
      expect(svg.attributes('height'), `${name} 不许带 height`).toBeUndefined()
      expect(svg.attributes('aria-hidden')).toBe('true')
      wrapper.unmount()
    }
  })

  it('支付宝图形是官方白色版（页面在墨色胶囊里用它）', () => {
    const wrapper = mount(AlipayGlyph)
    expect(wrapper.get('svg').attributes('fill')).toBe('#FFFFFF')
    wrapper.unmount()
  })
})

describe('ContactGlyph 联系渠道图标容器', () => {
  const mountGlyph = (props: Record<string, unknown>) =>
    mount(ContactGlyph, { props: props as never })

  it('36px 默认容器：rounded-xl + 发丝边框 + 4% 墨底，且不是圆形', () => {
    const wrapper = mountGlyph({ channel: 'qq' })
    const box = wrapper.get('span')
    expect(box.classes()).toEqual(expect.arrayContaining(['h-9', 'w-9', 'rounded-xl']))
    expect(box.classes()).toContain('border-hairline')
    expect(box.classes().join(' ')).not.toContain('rounded-full')
    // 装饰性容器不进无障碍树（可交互的是外层按钮，自带 aria-label/文案）
    expect(box.attributes('aria-hidden')).toBe('true')
    expect(box.get('svg').classes()).toEqual(expect.arrayContaining(['h-5', 'w-auto']))
    wrapper.unmount()
  })

  it('40px 容器用于 About 网格按钮', () => {
    const wrapper = mountGlyph({ channel: 'wechat', size: 'md' })
    const box = wrapper.get('span')
    expect(box.classes()).toEqual(expect.arrayContaining(['h-10', 'w-10', 'rounded-xl']))
    expect(box.findAll('svg')[0].classes()).toEqual(expect.arrayContaining(['h-6', 'w-6']))
    wrapper.unmount()
  })

  it('微信双图：浅色品牌绿 / 暗色纯白，靠 dark: 类切换而不是 JS', () => {
    const wrapper = mountGlyph({ channel: 'wechat' })
    const svgs = wrapper.findAll('svg')
    expect(svgs).toHaveLength(2)
    expect(svgs[0].classes()).toEqual(expect.arrayContaining(['dark:hidden']))
    expect(svgs[0].attributes('fill')).toBe('#00C70A')
    expect(svgs[1].classes()).toEqual(expect.arrayContaining(['hidden', 'dark:block']))
    expect(svgs[1].attributes('fill')).toBe('#FFFFFF')
    wrapper.unmount()
  })

  it('QQ 只有一枚彩色企鹅，不随主题换色', () => {
    const wrapper = mountGlyph({ channel: 'qq' })
    const svgs = wrapper.findAll('svg')
    expect(svgs).toHaveLength(1)
    expect(svgs[0].attributes('viewBox')).toBe(QQ_VIEWBOX)
    expect(svgs[0].element.innerHTML).toContain('#faab07')
    wrapper.unmount()
  })
})

describe('ContactQrDialog 弹层标题图标', () => {
  const buildWrapper = (channel: 'qq' | 'wechat') => {
    const Entry = {
      components: { ContactQrDialog },
      data: () => ({ open: true, channel }),
      template: '<ContactQrDialog v-model="open" :channel="channel" />',
    }
    return mount(Entry, { global: { plugins: [i18n] }, attachTo: document.body })
  }

  it('QQ 弹层：标题左侧是 24px 真实企鹅，且与标题同在一个行盒里', () => {
    const wrapper = buildWrapper('qq')
    const title = document.getElementById('contact-qr-dialog-title')
    expect(title).not.toBeNull()
    const svg = title!.parentElement!.querySelector('svg')!
    expect(svg).not.toBeNull()
    expect(svg.getAttribute('viewBox')).toBe(QQ_VIEWBOX)
    expect(svg.getAttribute('aria-hidden')).toBe('true')
    expect(svg.classList.contains('h-6')).toBe(true)
    expect(svg.classList.contains('w-auto')).toBe(true)
    // 图标必须在标题之前（左侧），不是装饰性的背景元素
    expect(svg.compareDocumentPosition(title!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    wrapper.unmount()
  })

  it('微信弹层：标题左侧是双图（浅色品牌绿 / 暗色白）', () => {
    const wrapper = buildWrapper('wechat')
    const title = document.getElementById('contact-qr-dialog-title')
    const svgs = Array.from(title!.parentElement!.querySelectorAll('svg'))
    expect(svgs).toHaveLength(2)
    expect(svgs[0].getAttribute('viewBox')).toBe('0 0 512 512')
    expect(svgs[0].classList.contains('dark:hidden')).toBe(true)
    expect(svgs[1].classList.contains('dark:block')).toBe(true)
    wrapper.unmount()
  })
})