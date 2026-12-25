<template>
  <!-- 尺寸与圆角全部由外部 class 决定（列表缩略图 / 网格卡 / lead 卡共用一块） -->
  <div
    aria-hidden="true"
    :class="cn('relative isolate flex items-center justify-center overflow-hidden bg-surface-soft', props.class)"
    :style="{ backgroundImage: art.backgroundImage }"
  >
    <!-- 8% 噪点只做质感，不参与识别 -->
    <div class="pointer-events-none absolute inset-0 opacity-[0.08]" :style="{ backgroundImage: NOISE }" />
    <span v-if="initial" class="t-heading-l relative text-foreground/[0.82]">{{ initial }}</span>
    <!-- 封面底色跟主题走，深色下墨标同样会糊掉，换成白标 -->
    <template v-else>
      <img src="/brand-mark-ink.svg" alt="" class="relative h-1/3 w-auto opacity-90 dark:hidden" />
      <img src="/brand-mark-white.svg" alt="" class="relative hidden h-1/3 w-auto opacity-90 dark:block" />
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { HTMLAttributes } from 'vue'
import { cn } from '@/lib/utils'
import { coverArtStyle } from '@/lib/coverArt'

const props = defineProps<{
  seed?: string
  label?: string
  class?: HTMLAttributes['class']
}>()

// feTurbulence 噪点：内联 SVG，不新增静态资产
const NOISE =
  "url(\"data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' width='120' height='120'><filter id='n'><feTurbulence type='fractalNoise' baseFrequency='0.8' numOctaves='2'/></filter><rect width='120' height='120' filter='url(%23n)'/></svg>\")"

const art = computed(() => coverArtStyle(props.seed))
const initial = computed(() => Array.from((props.label ?? '').trim())[0] ?? '')
</script>