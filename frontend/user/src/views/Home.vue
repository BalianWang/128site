<template>
  <div class="home-page min-h-screen bg-background text-foreground">
    <!-- Hero：banner，卡片模式下右侧并排最新动态 -->
    <section id="home-hero" class="relative z-10 pt-24">
      <div class="container mx-auto grid gap-4 px-4 lg:grid-cols-12">
        <div v-if="bannerLoading" class="theme-skeleton" :class="[bannerSizeClass, showNewsPanel ? 'lg:col-span-8' : 'lg:col-span-12']"></div>
        <!-- 新装未配置 banner：不能整段消失，墨底 + Ai 标 + 主张 + 主 CTA 静态回落 -->
        <div
          v-else-if="bannerCount === 0"
          class="relative isolate flex flex-col justify-start overflow-hidden bg-[#111114] p-5 md:p-9"
          :class="[bannerSizeClass, showNewsPanel ? 'lg:col-span-8' : 'lg:col-span-12']"
        >
          <img src="/brand-mark-white.svg" alt="" aria-hidden="true" class="h-9 w-9 md:h-10 md:w-10" />
          <h1 class="t-display mt-auto max-w-[16em] text-white">{{ t('home.hero.title') }}</h1>
          <p class="t-body mt-2 hidden max-w-xl text-white/75 md:block">{{ t('home.hero.subtitle') }}</p>
        </div>
        <div
          v-else
          class="relative isolate flex flex-col justify-end overflow-hidden bg-black p-5 md:p-9"
          :class="[bannerSizeClass, showNewsPanel ? 'lg:col-span-8' : 'lg:col-span-12']"
          @touchstart="onBannerTouchStart"
          @touchend="onBannerTouchEnd"
        >
          <Transition name="banner-fade" mode="out-in">
            <img v-if="heroImage" :src="heroImage" :key="heroImage" alt="" class="absolute inset-0 -z-10 h-full w-full object-cover" />
          </Transition>
          <!-- 只压暗文字所在的左下角，图片其余部分保持原色 -->
          <div class="absolute inset-0 -z-10 bg-gradient-to-tr from-black/65 via-black/20 to-transparent"></div>

          <h1 class="t-display line-clamp-2 max-w-[16em] text-white">{{ heroTitle }}</h1>
          <p class="t-body-lg mt-2.5 hidden max-w-xl truncate text-white/80 md:block">{{ heroSubtitle }}</p>
          <!-- 只在运营给这条 banner 配了跳转目标时才出现；无目标时不摆一个没有去处的按钮 -->
          <button
            v-if="hasHeroLink"
            type="button"
            class="mt-3.5 h-9 w-fit rounded-full bg-white px-4 text-sm font-semibold text-black transition-colors hover:bg-white/85 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-white md:mt-5 md:h-10 md:px-5"
            @click="goToHeroLink"
          >
            {{ heroPrimaryButtonText }}
          </button>

          <!-- 当前项是一条随自动轮播走完的进度条 -->
          <div v-if="bannerCount > 1" class="absolute bottom-2 right-5 flex items-center gap-1.5 md:bottom-5 md:right-7">
            <button
              v-for="(_, index) in banners"
              :key="`hero-dot-${index}`"
              type="button"
              class="group/dot py-2"
              :aria-label="t('common.switchBanner', { n: index + 1 })"
              :aria-current="index === currentBannerIndex"
              @click="selectHeroBanner(index)"
            >
              <span
                class="block h-1.5 overflow-hidden rounded-full transition-all"
                :class="index === currentBannerIndex ? 'w-8 bg-white/35' : 'w-1.5 bg-white/50 group-hover/dot:bg-white/80'"
              >
                <span v-if="index === currentBannerIndex" :key="currentBannerIndex" class="hero-progress block h-full rounded-full bg-white"></span>
              </span>
            </button>
          </div>
        </div>

        <aside v-if="showNewsPanel && leadPost" class="theme-float hidden flex-col overflow-hidden rounded-[6px] bg-card p-5 pb-3 lg:col-span-4 lg:flex lg:h-80">
          <h2 class="flex items-center justify-between gap-3 px-1 text-[17px] font-bold">
            {{ t('home.latest.title') }}
            <span class="flex gap-1.5">
              <router-link v-if="blogEnabled" to="/blog" class="theme-pill-link"><Newspaper class="mr-1 h-3.5 w-3.5" aria-hidden="true" />{{ t('nav.blog') }}<ChevronRight class="h-3.5 w-3.5" aria-hidden="true" /></router-link>
              <router-link v-if="noticeEnabled" to="/notice" class="theme-pill-link"><Bell class="mr-1 h-3.5 w-3.5" aria-hidden="true" />{{ t('nav.notice') }}<ChevronRight class="h-3.5 w-3.5" aria-hidden="true" /></router-link>
            </span>
          </h2>

          <!-- 头条：最新一条放大，带类型、摘要和配图 -->
          <router-link
            :to="`/blog/${leadPost.slug}`"
            class="group mt-4 flex min-h-0 flex-1 items-start gap-3 px-1"
          >
            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-2 text-xs text-muted-foreground">
                <Badge variant="secondary"><component :is="postTypeIcon(leadPost)" class="h-3 w-3" aria-hidden="true" />{{ postTypeLabel(leadPost) }}</Badge>
                <time class="tabular-nums">{{ formatDate(leadPost.published_at) }}</time>
              </div>
              <h3 class="mt-2 line-clamp-2 text-xl font-bold leading-snug transition-colors group-hover:text-muted-foreground">{{ getLocalizedText(leadPost.title) }}</h3>
              <p v-if="getLocalizedText(leadPost.summary)" class="mt-1.5 line-clamp-2 text-sm text-muted-foreground">{{ getLocalizedText(leadPost.summary) }}</p>
            </div>
            <img v-if="leadPost.thumbnail" :src="getImageUrl(leadPost.thumbnail)" alt="" class="h-16 w-16 shrink-0 rounded-[6px] object-cover" />
          </router-link>

          <ol v-if="posts.length > 1" class="mx-1 divide-y divide-hairline border-t border-hairline">
            <li v-for="post in posts.slice(1)" :key="post.id">
              <router-link
                :to="`/blog/${post.slug}`"
                class="flex h-9 items-center gap-2.5 text-sm transition-colors hover:text-muted-foreground"
              >
                <span class="flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-secondary text-muted-foreground" :title="postTypeLabel(post)">
                  <component :is="postTypeIcon(post)" class="h-3.5 w-3.5" aria-hidden="true" />
                  <span class="sr-only">{{ postTypeLabel(post) }}</span>
                </span>
                <span class="min-w-0 flex-1 truncate font-medium">{{ getLocalizedText(post.title) }}</span>
                <time class="shrink-0 text-xs tabular-nums text-muted-foreground">{{ formatDate(post.published_at) }}</time>
              </router-link>
            </li>
          </ol>
        </aside>

        <!-- 小屏没有右侧栏，最新动态以纯列表形式跟在 banner 后面 -->
        <div v-if="latestSectionVisible && posts.length > 0" class="lg:hidden">
          <div class="mb-2 flex items-baseline justify-between gap-3">
            <h2 class="t-heading-m">{{ t('home.latest.title') }}</h2>
            <div class="flex items-center gap-1.5">
              <router-link v-if="blogEnabled" to="/blog" class="theme-pill-link"><Newspaper class="mr-1 h-3.5 w-3.5" aria-hidden="true" />{{ t('nav.blog') }}<ChevronRight class="h-3.5 w-3.5" aria-hidden="true" /></router-link>
              <router-link v-if="noticeEnabled" to="/notice" class="theme-pill-link"><Bell class="mr-1 h-3.5 w-3.5" aria-hidden="true" />{{ t('nav.notice') }}<ChevronRight class="h-3.5 w-3.5" aria-hidden="true" /></router-link>
            </div>
          </div>
          <ol class="divide-y divide-hairline border-t border-hairline">
            <li v-for="post in posts" :key="post.id">
              <router-link :to="`/blog/${post.slug}`" class="flex items-center gap-3 py-3 transition-colors hover:text-muted-foreground">
                <div class="min-w-0 flex-1">
                  <p class="t-body truncate font-medium">{{ getLocalizedText(post.title) }}</p>
                  <p class="t-caption mt-0.5 text-muted-foreground">{{ postTypeLabel(post) }} · {{ formatDate(post.published_at) }}</p>
                </div>
                <ChevronRight class="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
              </router-link>
            </li>
          </ol>
        </div>
      </div>
    </section>

    <!-- 套餐：四档共用同一套交付与售后，订阅落到充值页（档位随 query 带过去） -->
    <section id="home-plans" class="container mx-auto px-4 pt-16 md:pt-20">
      <SectionHeading :title="t('home.plans.title')" />
      <!-- 副标题点明"充的是你自己的账号"：这是和商品中心/代下单最容易被误解的一处。
           16px（t-body）+ muted，跟着区块标题缩进；60ch 上限避免桌面宽屏拉成一整行。 -->
      <p class="t-body mt-3 max-w-[60ch] text-muted-foreground">{{ t('home.plans.subtitle') }}</p>
      <div class="mt-8 grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
        <PlanCard
          v-for="plan in plans"
          :key="plan.key"
          :plan-key="plan.key"
          :name="plan.name"
          :title="plan.title"
          :tagline="plan.tagline"
          :price="plan.price"
          :benefits="plan.benefits"
          :popular="plan.popular"
          :selected="plan.key === selectedPlan"
          :availability="stock[plan.key] ?? 'unknown'"
          @select="selectedPlan = plan.key"
        />
      </div>
    </section>

    <!-- 首页不再有商品区；列表模式的 /products、/categories/:slug 仍复用本视图 -->
    <div v-if="!isHomeRoute" id="home-catalog">
      <ProductCatalog
        class="pb-14 pt-12 lg:pt-16"
        :layout="isListMode ? 'list' : 'grid'"
        show-filters
        @category-name="seoCategoryName = $event"
      />
    </div>

    <!-- 为什么选择：交付 / 保障 / 凭证 -->
    <section id="home-evidence" class="container mx-auto px-4 py-16 md:py-20">
      <SectionHeading :title="t('home.evidence.title')" />
      <div class="mt-8 grid gap-4 md:grid-cols-3">
        <div v-for="item in evidence" :key="item.title" class="rounded-[6px] border border-hairline p-6">
          <component :is="item.icon" class="h-5 w-5 text-muted-foreground" aria-hidden="true" />
          <h3 class="t-heading-s mt-4">{{ item.title }}</h3>
          <p class="t-body mt-2 text-muted-foreground">{{ item.description }}</p>
        </div>
      </div>
    </section>

    <Testimonials />

    <!-- 常见问题 -->
    <section id="home-faq" class="container mx-auto px-4 pb-20 md:pb-24">
      <SectionHeading :title="t('home.faq.title')" />
      <div class="mt-8 max-w-3xl divide-y divide-hairline border-y border-hairline">
        <details v-for="item in faq" :key="item.key" class="group py-4">
          <summary class="t-body flex cursor-pointer list-none items-center justify-between gap-4 font-medium">
            <span>{{ item.q }}</span>
            <span class="shrink-0 text-muted-foreground" aria-hidden="true">
              <Plus class="h-4 w-4 group-open:hidden" />
              <Minus class="hidden h-4 w-4 group-open:block" />
            </span>
          </summary>
          <p class="t-body mt-2 text-muted-foreground">{{ item.a }}</p>
        </details>
      </div>
    </section>

    <AnnouncementModal
      v-if="activeAnnouncement"
      :announcement="activeAnnouncement"
      :visible="announcementVisible"
      @update:visible="announcementVisible = $event"
    />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Bell, Check, ChevronRight, Minus, Newspaper, Plus, ReceiptText, ShieldCheck, Zap } from 'lucide-vue-next'
import { PLAN_BENEFIT_ICONS, PLAN_KEYS, PLAN_PRICES_CENTS, POPULAR_PLAN, formatPlanPrice, type PlanKey } from '../constants/plans'
import { postAPI } from '../api'
import { Badge } from '../components/ui/badge'
import { getImageUrl } from '../utils/image'
import { useLocalized } from '../composables/useProduct'
import { useBannerCarousel } from '../composables/useBannerCarousel'
import { usePageSeo } from '../composables/usePageSeo'
import { useAppStore } from '../stores/app'
import ProductCatalog from '../components/ProductCatalog.vue'
import AnnouncementModal from '../components/AnnouncementModal.vue'
import PlanCard from '../components/PlanCard.vue'
import SectionHeading from '../components/SectionHeading.vue'
import Testimonials from '../components/Testimonials.vue'
import { useAnnouncement, type HomeAnnouncement } from '../composables/useAnnouncement'
import { usePlanStock } from '../composables/usePlanStock'

const { t, tm } = useI18n()
const { getLocalizedText, siteCurrency } = useLocalized()
const appStore = useAppStore()

const templateMode = computed(() => appStore.config?.template_mode || 'card')
const navBuiltin = computed(() => (appStore.config?.nav_config as { builtin?: Record<string, boolean> } | undefined)?.builtin)
const blogEnabled = computed(() => navBuiltin.value?.blog !== false)
const noticeEnabled = computed(() => navBuiltin.value?.notice !== false)
const latestSectionVisible = computed(() => blogEnabled.value || noticeEnabled.value)
const isListMode = computed(() => templateMode.value === 'list')
const isHomeRoute = computed(() => route.name === 'home')

// ==================== 套餐 / 背书 / FAQ 文案 ====================
/** benefits 是字符串数组：tm 只取长度，逐条走 t() 的常规解析（预编译 AST 下同样成立） */
const benefitsOf = (key: string): string[] => {
  const list = tm(key) as unknown
  return Array.isArray(list) ? list.map((_, index) => t(`${key}.${index}`)) : []
}

/** 订阅方案单选：默认落在运营推荐的那一档，点哪张卡就切到哪一档 */
const selectedPlan = ref<PlanKey>(POPULAR_PLAN)

/** 卡片按钮的第三态要按库存走：进页面拉一次目录（不轮询），拿不到就是未知 = 仍显示「订阅」。 */
const { stock } = usePlanStock()

const plans = computed(() =>
  PLAN_KEYS.map((key) => {
    const icons = PLAN_BENEFIT_ICONS[key]
    return {
      key,
      name: t(`home.plans.${key}.name`),
      title: t(`home.plans.${key}.title`),
      tagline: t(`home.plans.${key}.tagline`),
      price: formatPlanPrice(PLAN_PRICES_CENTS[key], siteCurrency.value, appStore.locale),
      benefits: benefitsOf(`home.plans.${key}.benefits`).map((text, index) => ({ text, icon: icons[index] ?? Check })),
      popular: key === POPULAR_PLAN,
    }
  }),
)

const evidence = computed(() => [
  { title: t('home.evidence.delivery.title'), description: t('home.evidence.delivery.description'), icon: Zap },
  { title: t('home.evidence.warranty.title'), description: t('home.evidence.warranty.description'), icon: ShieldCheck },
  { title: t('home.evidence.receipt.title'), description: t('home.evidence.receipt.description'), icon: ReceiptText },
])

const faq = computed(() => ['payment', 'arrival', 'switch', 'failure', 'refund', 'receipt'].map((key) => ({
  key,
  q: t(`home.faq.${key}.q`),
  a: t(`home.faq.${key}.a`),
})))

// ==================== Shared State ====================
const posts = ref<any[]>([])

const { shouldShow } = useAnnouncement()
const activeAnnouncement = ref<HomeAnnouncement | null>(null)
const announcementVisible = ref(false)

// ==================== Banner Carousel ====================
const {
  banners,
  bannerLoading,
  currentBannerIndex,
  bannerCount,
  heroImage,
  heroTitle,
  heroSubtitle,
  heroPrimaryButtonText,
  hasHeroLink,
  loadBanners,
  selectHeroBanner,
  goToHeroLink,
  onBannerTouchStart,
  onBannerTouchEnd,
  stopHeroAutoPlay,
} = useBannerCarousel()

const showNewsPanel = computed(() => latestSectionVisible.value && posts.value.length > 0)
const leadPost = computed(() => posts.value[0])
const postTypeIcon = (post: { type?: string }) => (post.type === 'notice' ? Bell : Newspaper)
const postTypeLabel = (post: { type?: string }) => (post.type === 'notice' ? t('nav.notice') : t('nav.blog'))
const bannerSizeClass = 'h-48 rounded-[6px] md:h-64 lg:h-80'

// ==================== SEO ====================
const route = useRoute()
const seoCategoryName = ref('')
usePageSeo({
  canonicalPath: () => route.path,
  title: () => {
    if (route.name === 'category-products') {
      return seoCategoryName.value || t('nav.products')
    }
    if (route.name === 'products') return t('nav.products')
    return undefined
  },
})

// ==================== Card Mode ====================
const formatDate = (dateString: string) => {
  if (!dateString) return ''
  return new Date(dateString).toLocaleDateString()
}

const loadLatestPosts = async () => {
  if (!latestSectionVisible.value) return
  try {
    const params: Record<string, unknown> = { page: 1, page_size: 4 }
    if (blogEnabled.value && !noticeEnabled.value) params.type = 'blog'
    if (!blogEnabled.value && noticeEnabled.value) params.type = 'notice'
    const response = await postAPI.list(params)
    posts.value = response.data.data || []
  } catch (error) {
    console.error('Failed to load posts:', error)
  }
}

// ==================== Lifecycle ====================
const showAnnouncementIfNeeded = () => {
  const announcement = appStore.config?.announcement as HomeAnnouncement | undefined
  if (announcement && shouldShow(announcement)) {
    activeAnnouncement.value = announcement
    announcementVisible.value = true
  }
}

onMounted(async () => {
  await appStore.loadConfig()
  await Promise.all([loadBanners(), loadLatestPosts()])
  showAnnouncementIfNeeded()
})

onUnmounted(() => {
  stopHeroAutoPlay()
})
</script>

<style scoped>
.banner-fade-enter-active,
.banner-fade-leave-active {
  transition: opacity 300ms ease;
}
.banner-fade-enter-from,
.banner-fade-leave-to {
  opacity: 0;
}

/* Safari 不给 <summary> 支持 list-none，箭头要单独关掉 */
summary::-webkit-details-marker {
  display: none;
}

/* 时长需与 useBannerCarousel 的自动轮播间隔(5s)一致 */
.hero-progress {
  transform-origin: left;
  animation: hero-progress 5s linear both;
}
@keyframes hero-progress {
  from { transform: scaleX(0); }
}
@media (prefers-reduced-motion: reduce) {
  .hero-progress { animation: none; }
}
</style>