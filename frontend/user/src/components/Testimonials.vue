<template>
  <!--
    证言墙：两行同向（左移）循环滚动的跑马灯。
    每行把内容渲染两遍拼成无缝循环，第二遍对读屏隐藏。
    停止滚动有三条路：标题行的「暂停」按钮（唯一对触屏有效的路径）、鼠标悬停、
    键盘聚焦整条带（一个焦点位）；系统开启「减少动态效果」时停掉动画、隐藏按钮，
    改成两条带共用一个横向滚动容器，不自动移动。

    接缝数学成立的前提（改动卡片尺寸时务必维持）：两遍内容逐字相同、无外边距、
    间距唯一且均匀、轨道 width: max-content。位移是相对轨道宽度的百分比，所以
    卡片本身不必等宽；这里统一卡宽是编辑式网格的节奏选择，不是循环的技术要求。

    已知边界：副本只挡可访问性树，页内查找与框选仍会命中副本文字。
  -->
  <section id="home-testimonials" class="container mx-auto px-4 py-16 md:py-20">
    <div class="flex items-center justify-between gap-4">
      <SectionHeading :title="t('home.testimonials.title')" />
      <button type="button" class="theme-pill-link pause-toggle" @click="paused = !paused">
        {{ paused ? t('home.testimonials.play') : t('home.testimonials.pause') }}
      </button>
    </div>

    <div class="marquee mt-8" role="group" :aria-label="t('home.testimonials.ariaLabel')" tabindex="0">
      <div v-for="row in rows" :key="row.key" class="marquee-row">
        <div
          class="marquee-track"
          :style="{
            animationDuration: row.duration,
            animationDelay: row.delay,
            animationPlayState: paused ? 'paused' : undefined,
          }"
        >
          <figure
            v-for="entry in row.items"
            :key="`${entry.item.id}-${entry.clone}`"
            :aria-hidden="entry.clone ? 'true' : undefined"
            class="flex w-[280px] shrink-0 flex-col rounded-[6px] border border-hairline p-6 md:w-[300px]"
          >
            <blockquote class="t-body flex-1">{{ openQuote }}{{ entry.copy.quote }}{{ closeQuote }}</blockquote>
            <figcaption class="mt-5">
              <div class="flex items-center gap-3">
                <span
                  class="grid h-8 w-8 shrink-0 place-items-center rounded-full bg-secondary text-[13px] font-medium text-muted-foreground"
                  aria-hidden="true"
                >{{ entry.initial }}</span>
                <span class="t-label min-w-0 flex-1 truncate text-foreground">{{ entry.copy.name }}</span>
              </div>
              <p class="t-caption mt-2 text-muted-foreground">{{ entry.copy.role }} · {{ entry.planName }}</p>
            </figcaption>
          </figure>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import SectionHeading from './SectionHeading.vue'
import { useAppStore } from '../stores/app'
import { isSiteLocale } from '../constants/locales.ts'
import { TESTIMONIALS, type Testimonial, type TestimonialLocale } from '../constants/testimonials'

const { t } = useI18n()
const appStore = useAppStore()

/** 暂停状态：CSS 的 hover / focus-within 覆盖不到触屏，这个按钮是触屏唯一的停止手段 */
const paused = ref(false)

const locale = computed<TestimonialLocale>(() => {
  const raw = String(appStore.locale || '')
  return isSiteLocale(raw) ? raw : 'zh-CN'
})

/** 中文用「」，英文用 “”，跟随当前语言 */
const openQuote = computed(() => (locale.value.startsWith('zh') ? '「' : '“'))
const closeQuote = computed(() => (locale.value.startsWith('zh') ? '」' : '”'))

const copyFor = (item: Testimonial) => item.copy[locale.value] ?? item.copy['zh-CN']

/** 每行把内容拼两遍：第二遍是补上循环接缝的副本，对读屏隐藏 */
const looped = (list: Testimonial[]) =>
  [...list, ...list].map((item, index) => {
    const copy = copyFor(item)
    return {
      item,
      copy,
      clone: index >= list.length,
      initial: Array.from(copy.name)[0] ?? '',
      planName: t(`home.plans.${item.plan}.name`),
    }
  })

const rows = computed(() => {
  const half = Math.ceil(TESTIMONIALS.length / 2)
  return [
    // 两行同向流动；第二行用负延迟直接从中途起跑，首帧就不是一张对齐的网格
    { key: 'a', duration: '96s', delay: undefined, items: looped(TESTIMONIALS.slice(0, half)) },
    { key: 'b', duration: '76s', delay: '-18s', items: looped(TESTIMONIALS.slice(half)) },
  ]
})
</script>

<style scoped>
.marquee-row + .marquee-row {
  margin-top: 1.25rem;
}

.marquee {
  overflow: hidden;
  /* 两侧渐隐，卡片不会硬切在容器边缘 */
  mask-image: linear-gradient(to right, transparent, #000 6%, #000 94%, transparent);
  -webkit-mask-image: linear-gradient(to right, transparent, #000 6%, #000 94%, transparent);
}

/* 聚焦时撤掉渐隐：mask 会连焦点环和首尾卡片一起淡掉，键盘用户就找不到自己停在哪 */
.marquee:focus-visible {
  mask-image: none;
  -webkit-mask-image: none;
}

.marquee-track {
  display: flex;
  width: max-content;
  gap: 1rem;
  animation-name: marquee-left;
  animation-timing-function: linear;
  animation-iteration-count: infinite;
}

/* 悬停或键盘聚焦时停住，方便逐条读 */
.marquee:hover .marquee-track,
.marquee:focus-within .marquee-track {
  animation-play-state: paused;
}

@keyframes marquee-left {
  from {
    transform: translateX(0);
  }
  /* 半程再补半个 gap：否则循环接缝处会跳一下 */
  to {
    transform: translateX(calc(-50% - 0.5rem));
  }
}

@media (prefers-reduced-motion: reduce) {
  /* 没有动画可暂停，按钮留着就是空转的开关：连读屏和 Tab 序列一起移出 */
  .pause-toggle {
    display: none;
  }

  .marquee {
    /* 静态排版下渐隐会裁到首尾卡，横向滚动已经有边缘提示 */
    mask-image: none;
    -webkit-mask-image: none;
    /* 两条带共用一个滚动容器：不会出现「只发现第一条」的情况，方向键也能一起滚 */
    overflow-x: auto;
  }

  .marquee-track {
    animation: none;
  }

  /* 复制出来的那一遍只为无缝循环，静态时没有意义 */
  .marquee-row [aria-hidden='true'] {
    display: none;
  }
}
</style>