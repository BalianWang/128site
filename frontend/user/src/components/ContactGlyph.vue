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
      <XhsGlyph :class="[glyphClass, 'dark:hidden']" />
      <XhsGlyphDark :class="[glyphClass, 'hidden dark:block']" />
    </template>
  </span>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { QqGlyph, XhsGlyph, XhsGlyphDark } from './BrandIcons'

const props = withDefaults(
  defineProps<{
    channel: 'qq' | 'xhs'
    /** sm = 36px 容器（密集列表/小胶囊内），md = 40px 容器（About 网格按钮）。 */
    size?: 'sm' | 'md'
  }>(),
  { size: 'sm' },
)

const boxClass = computed(() => (props.size === 'md' ? 'h-10 w-10' : 'h-9 w-9'))

/**
 * 图形尺寸走 8pt 网格：36px 容器配 20px 图形、40px 容器配 24px 图形。
 * QQ 只给高度、宽度交给 viewBox 比例（w-auto），否则会被容器或固定宽高拉扁。
 */
const glyphClass = computed(() => {
  if (props.channel === 'qq') {
    return props.size === 'md' ? 'h-6 w-auto' : 'h-5 w-auto'
  }
  return props.size === 'md' ? 'h-6 w-6' : 'h-5 w-5'
})
</script>