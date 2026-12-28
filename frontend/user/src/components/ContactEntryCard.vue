<template>
  <!--
    首页「联系我们」入口卡：两张卡共用**同一份类名**（等高 h-16 / 等宽 w-full / 同一 rounded-xl
    与发丝边 / 同一 px-4），差异只允许出现在品牌图形与文案上。
    图形尺寸不在这里定：交给 ContactGlyph 的 entry 档做光学对齐（QQ 26px 高、小红书 22px 方）。
  -->
  <button
    type="button"
    class="group flex h-16 w-full items-center gap-3 rounded-xl border border-hairline bg-surface-soft px-4 text-left transition-colors hover:border-hairline-strong hover:bg-muted/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2"
    @click="emit('open')"
  >
    <ContactGlyph :channel="channel" size="entry" />
    <span class="min-w-0 flex-1">
      <span class="block truncate text-sm font-medium text-foreground">{{ title }}</span>
      <span v-if="subtitle" class="mt-0.5 block truncate text-xs text-muted-foreground">{{ subtitle }}</span>
    </span>
    <ChevronRight
      class="h-4 w-4 shrink-0 text-muted-foreground transition-transform group-hover:translate-x-0.5"
      aria-hidden="true"
    />
  </button>
</template>

<script setup lang="ts">
import { ChevronRight } from 'lucide-vue-next'
import ContactGlyph from './ContactGlyph.vue'

defineProps<{
  channel: 'qq' | 'xhs'
  /** 主标题（14px）：QQ 客服 / 小红书 */
  title: string
  /** 可选副标题（12px 极淡）：扫码添加好友 / 关注反馈问题 */
  subtitle?: string
}>()

const emit = defineEmits<{ open: [] }>()
</script>