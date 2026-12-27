import { h, type FunctionalComponent } from 'vue'

/**
 * 联系渠道入口图标：黑白单色线性图形，stroke 跟随 currentColor。
 * 不引入 icon 库，也不复制各平台官方品牌 logo。
 */

const svgAttrs = {
  viewBox: '0 0 20 20',
  fill: 'none',
  stroke: 'currentColor',
  'stroke-width': 1.5,
  'stroke-linecap': 'round',
  'stroke-linejoin': 'round',
  'aria-hidden': 'true',
} as const

/** QQ：极简企鹅轮廓（身体 + 两只脚 + 眼睛圆点） */
export const QqIcon: FunctionalComponent = () =>
  h('svg', svgAttrs, [
    h('path', {
      d: 'M10 2.6c-2.7 0-4.6 2.4-4.6 5.5 0 2.3 1.1 4.1 2.3 5.4.7.7 1.4 1.1 2.3 1.1s1.6-.4 2.3-1.1c1.2-1.3 2.3-3.1 2.3-5.4 0-3.1-1.9-5.5-4.6-5.5Z',
    }),
    h('circle', { cx: '8.3', cy: '7.4', r: 0.75, fill: 'currentColor', stroke: 'none' }),
    h('circle', { cx: '11.7', cy: '7.4', r: 0.75, fill: 'currentColor', stroke: 'none' }),
    h('path', { d: 'M6.4 16.6c.5.7 1.3 1 2.1 1' }),
    h('path', { d: 'M11.5 17.6c.8 0 1.6-.3 2.1-1' }),
  ])

/** 小红书：圆角便签轮廓 + 内文中线 */
export const XhsIcon: FunctionalComponent = () =>
  h('svg', svgAttrs, [
    h('path', {
      d: 'M5 2.8h10A1.5 1.5 0 0 1 16.5 4.3v11.4A1.5 1.5 0 0 1 15 17.2H5A1.5 1.5 0 0 1 3.5 15.7V4.3A1.5 1.5 0 0 1 5 2.8Z',
    }),
    h('path', { d: 'M6.8 7h6.4' }),
    h('path', { d: 'M6.8 10h6.4' }),
    h('path', { d: 'M6.8 13h3.6' }),
  ])
