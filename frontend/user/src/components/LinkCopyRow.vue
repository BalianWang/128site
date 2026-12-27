<template>
  <!--
    一行式「可点链接 + 复制」：加好友：<可点 URL> [复制图标]
    取代原先「一整个大胶囊按钮 + 下面一行裸 URL」的重复结构（按钮和链接做同一件事，视觉还头重脚轻）。
    链接本身就是入口，复制只服务于「要在手机 QQ 里粘贴」的场景，所以做成末尾一枚 32px 图标热区。
  -->
  <div
    class="flex items-center gap-2 rounded-lg border border-hairline px-3 py-2.5 transition-colors hover:bg-muted/40"
  >
    <span class="shrink-0 text-[13px] text-muted-foreground">{{ label }}</span>
    <!--
      min-w-0 + truncate：窄屏（375px 弹层内宽约 190px）只截断不换行，也不撑破容器；
      title 与可复制文本都保留全文，悬停/复制拿到的仍是完整链接。
    -->
    <a
      :href="href"
      target="_blank"
      rel="noopener noreferrer"
      :title="href"
      class="min-w-0 flex-1 truncate font-mono text-[13px] text-foreground underline underline-offset-2 transition-colors hover:text-primary"
    >{{ href }}</a>
    <button
      type="button"
      :aria-label="copyLabel"
      class="-mr-1 grid h-8 w-8 flex-none place-items-center rounded-[6px] text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
      @click="copy"
    >
      <Check v-if="copied" class="h-4 w-4 text-success" />
      <Copy v-else class="h-4 w-4" />
    </button>
    <!-- 屏幕阅读器反馈：图标切成 ✓ 是纯视觉信号，读屏只会听到这一句 -->
    <span class="sr-only" role="status" aria-live="polite">{{ copied ? copiedLabel : '' }}</span>
  </div>
</template>

<script setup lang="ts">
import { onUnmounted, ref } from 'vue'
import { Check, Copy } from 'lucide-vue-next'

const props = defineProps<{
  /** 链接前缀标签，例如「加好友：」 */
  label: string
  /** 要展示、跳转并复制的完整 URL */
  href: string
  /** 复制按钮的无障碍名（三语），例如「复制链接」 */
  copyLabel: string
  /** 复制成功的可读反馈，例如「已复制」 */
  copiedLabel: string
}>()

/** 复制成功后的 ✓ 停留时长：够看见，又不至于让人以为按钮卡住了。 */
const FEEDBACK_MS = 1600

const copied = ref(false)
let timer: number | undefined

const legacyCopy = (text: string): boolean => {
  const ta = document.createElement('textarea')
  ta.value = text
  ta.style.position = 'fixed'
  ta.style.opacity = '0'
  document.body.appendChild(ta)
  ta.focus()
  ta.select()
  let ok = false
  try {
    ok = document.execCommand('copy')
  } catch {
    ok = false
  }
  document.body.removeChild(ta)
  return ok
}

const copy = async () => {
  let ok = false
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(props.href)
      ok = true
    }
  } catch {
    ok = false
  }
  if (!ok) {
    ok = legacyCopy(props.href)
  }
  if (!ok) return
  copied.value = true
  window.clearTimeout(timer)
  timer = window.setTimeout(() => {
    copied.value = false
  }, FEEDBACK_MS)
}

onUnmounted(() => {
  window.clearTimeout(timer)
})
</script>