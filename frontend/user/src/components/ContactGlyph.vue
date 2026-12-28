<template>
  <!--
    联系渠道品牌图标容器：36 / 40px 圆角方形 + 发丝边框 + 4% 墨色底。
    黑白 editorial 站点里，品牌色裸图标会显得"贴图乱入"，套一层克制的方形容器后读作"有设计"。
    刻意不用 rounded-full：QQ 企鹅是长构图（≈0.729），圆形会切掉头脚。
  -->
  <span
    class="inline-flex shrink-0 items-center justify-center rounded-xl border border-hairline bg-foreground/[0.04]"
    :class="boxClass"
    aria-hidden="true"
  >
    <QqGlyph v-if="channel === 'qq'" :class="glyphClass" />
    <template v-else>
      <WechatGlyph :class="[glyphClass, 'dark:hidden']" />
      <WechatGlyphDark :class="[glyphClass, 'hidden dark:block']" />
    </template>
  </span>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { QqGlyph, WechatGlyph, WechatGlyphDark } from './BrandIcons'

const props = withDefaults(
  defineProps<{
    channel: 'qq' | 'wechat'
    /**
     * sm = 36px 容器（密集列表/小胶囊内），md = 40px 容器（About 网格按钮），
     * entry = 40px 容器 + **按品牌固有比例单独定尺寸**的图形（首页「联系我们」入口卡）。
     */
    size?: 'sm' | 'md' | 'entry'
  }>(),
  { size: 'sm' },
)

const boxClass = computed(() => (props.size === 'sm' ? 'h-9 w-9' : 'h-10 w-10'))

/**
 * 图形尺寸：
 * - sm / md 走 8pt 网格（36→20、40→24）；
 * - entry 走**光学对齐**：同样的 40px 盒子里放两个比例差 ~1.4 倍的标记，数值相等就等于视觉不等。
 *   QQ 企鹅是长构图（viewBox 157.3×215.835 ≈ 0.729），按**高度 26px**给（宽 ≈19px 交给 viewBox），
 *   微信是满色方块，按**边长 22px**给；两者的实心面积因此接近，读作"一样大"。
 *   改动这两个值前先看 dom 用例 tests-dom/contactEntryCard.test.ts 里的常量断言。
 * QQ 只给高度、宽度交给 viewBox 比例（w-auto），否则会被容器或固定宽高拉扁。
 */
const glyphClass = computed(() => {
  if (props.channel === 'qq') {
    if (props.size === 'entry') return 'h-[26px] w-auto'
    return props.size === 'md' ? 'h-6 w-auto' : 'h-5 w-auto'
  }
  if (props.size === 'entry') return 'h-[22px] w-[22px]'
  return props.size === 'md' ? 'h-6 w-6' : 'h-5 w-5'
})
</script>