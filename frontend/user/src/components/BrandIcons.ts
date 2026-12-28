import { h, type FunctionalComponent } from 'vue'

import qqSvg from '@/assets/icons/qq.svg?raw'
import wechatSvg from '@/assets/icons/wechat.svg?raw'
import wechatDarkSvg from '@/assets/icons/wechat-dark.svg?raw'
import alipayDarkSvg from '@/assets/icons/alipay-dark.svg?raw'

/**
 * 品牌图标（官方图形，路径数据逐字节沿用资源文件，`d` 一个字符都不改）。
 *
 * 内联时只搬运三样东西：`viewBox`、根节点上的品牌色 `fill`、以及 `<svg>` 内部的图形。
 * 其余根节点属性一律丢弃，尤其是宽高：
 *
 * - 上游 `qq.svg` 的根节点带着 `width="1200" height="800"`，与 viewBox（157.3×215.835，
 *   比例 ≈0.729）完全不符，原样内联会被按 20px 渲染成一只被压扁的企鹅；
 * - 品牌色是挂在根节点 `fill` 上的（`#00C70A` / `#FFFFFF`），不搬过来图形就变成默认黑。
 *
 * `<title>` 一并剥掉：图标在这里是纯装饰（`aria-hidden="true"`），标题节点既读不出来也翻不了。
 *
 * 尺寸一律由调用方 class 决定（`h-5 w-auto` 走 viewBox 比例、方形图标写 `h-5 w-5`），
 * 因此本文件里的 svg 不带 width/height 属性 —— 这是 dom 用例要守住的约束。
 */
type Glyph = { viewBox: string; fill: string; inner: string }

export type GlyphProps = { class?: unknown }

const readGlyph = (raw: string): Glyph => {
  const attrs = /<svg([^>]*)>/.exec(raw)?.[1] ?? ''
  const viewBox = /viewBox="([^"]+)"/.exec(attrs)?.[1] ?? ''
  const fill = /fill="([^"]+)"/.exec(attrs)?.[1] ?? ''
  const inner = raw
    .replace(/^[\s\S]*?<svg[^>]*>/, '')
    .replace(/<\/svg>\s*$/, '')
    .replace(/<title>[\s\S]*?<\/title>/g, '')
    .trim()
  return { viewBox, fill, inner }
}

const qq = readGlyph(qqSvg)
const wechat = readGlyph(wechatSvg)
const wechatDark = readGlyph(wechatDarkSvg)
const alipayDark = readGlyph(alipayDarkSvg)

const renderGlyph = (glyph: Glyph, props: GlyphProps) =>
  h('svg', {
    xmlns: 'http://www.w3.org/2000/svg',
    viewBox: glyph.viewBox,
    fill: glyph.fill || undefined,
    class: props.class,
    'aria-hidden': 'true',
    focusable: 'false',
    innerHTML: glyph.inner,
  })

/** QQ：多彩企鹅原色（#faab07 / #fff / #eb1923，颜色逐条写在 path 上），长构图，比例 ≈0.729。 */
export const QqGlyph: FunctionalComponent<GlyphProps> = (props) => renderGlyph(qq, props)

/** 微信：品牌绿 #00C70A，浅色背景用。 */
export const WechatGlyph: FunctionalComponent<GlyphProps> = (props) => renderGlyph(wechat, props)

/** 微信：纯白 #FFFFFF，暗色主题用（品牌绿在近黑底上对比度不足）。 */
export const WechatGlyphDark: FunctionalComponent<GlyphProps> = (props) => renderGlyph(wechatDark, props)

/** 支付宝：纯白 #FFFFFF，专供墨色胶囊里使用（浅色主题按钮是墨色，暗色主题按钮是浅色）。 */
export const AlipayGlyph: FunctionalComponent<GlyphProps> = (props) => renderGlyph(alipayDark, props)