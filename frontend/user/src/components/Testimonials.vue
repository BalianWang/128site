<template>
  <!--
    证言墙：两行同向（左移）循环滚动的跑马灯。
    每行把内容渲染两遍拼成无缝循环，第二遍对读屏隐藏；
    悬停或键盘聚焦时暂停，系统开启「减少动态效果」时改为静态换行排布。
  -->
  <section id="home-testimonials" class="container mx-auto px-4 py-16 md:py-20">
    <SectionHeading :title="t('home.testimonials.title')" />

    <div class="marquee mt-8" role="group" :aria-label="t('home.testimonials.ariaLabel')">
      <div v-for="row in rows" :key="row.key" class="marquee-row">
        <div class="marquee-track" :style="{ animationDuration: row.duration }">
          <figure
            v-for="entry in row.items"
            :key="`${entry.item.id}-${entry.clone}`"
            :aria-hidden="entry.clone ? 'true' : undefined"
            class="flex w-[300px] shrink-0 flex-col rounded-[6px] border border-hairline p-6"
          >
            <blockquote class="t-body flex-1">{{ openQuote }}{{ entry.copy.quote }}{{ closeQuote }}</blockquote>
            <figcaption class="mt-5 flex items-center gap-3">
              <span
                class="grid h-9 w-9 shrink-0 place-items-center rounded-full bg-secondary text-sm font-medium text-foreground"
                aria-hidden="true"
              >{{ entry.initial }}</span>
              <span class="min-w-0">
                <span class="block truncate text-sm font-medium text-foreground">{{ entry.copy.name }}</span>
                <span class="t-caption block truncate text-muted-foreground">{{ entry.copy.role }}</span>
              </span>
              <span class="t-caption ml-auto shrink-0 text-muted-foreground">{{ entry.planName }}</span>
            </figcaption>
          </figure>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import SectionHeading from './SectionHeading.vue'
import { useAppStore } from '../stores/app'
import { TESTIMONIALS, type Testimonial, type TestimonialLocale } from '../constants/testimonials'

const { t } = useI18n()
const appStore = useAppStore()

const locale = computed<TestimonialLocale>(() => {
  const raw = String(appStore.locale || 'zh-CN')
  return (['zh-CN', 'zh-TW', 'en-US'] as const).includes(raw as TestimonialLocale)
    ? (raw as TestimonialLocale)
    : 'zh-CN'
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
  const first = TESTIMONIALS.slice(0, half)
  const second = TESTIMONIALS.slice(half)
  return [
    // 两行同向流动，速度错开一点，避免像同一条内容卡住不动
    { key: 'a', duration: '96s', items: looped(first) },
    { key: 'b', duration: '76s', items: looped(second) },
  ]
})
</script>

<style scoped>
.marquee {
  overflow: hidden;
  /* 两侧渐隐，卡片不会硬切在容器边缘 */
  mask-image: linear-gradient(to right, transparent, #000 6%, #000 94%, transparent);
  -webkit-mask-image: linear-gradient(to right, transparent, #000 6%, #000 94%, transparent);
}

.marquee-row + .marquee-row {
  margin-top: 1rem;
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
  .marquee-track {
    animation: none;
    flex-wrap: wrap;
    width: auto;
  }

  /* 复制出来的那一遍只为无缝循环，静态时没有意义 */
  .marquee-row [aria-hidden='true'] {
    display: none;
  }
}
</style>