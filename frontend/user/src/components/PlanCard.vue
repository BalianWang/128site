<template>
  <!-- 三张卡构成一个单选组：点卡片任意处或底部按钮都能切换选中，只有选中卡带墨色描边 -->
  <div
    class="flex h-full cursor-pointer flex-col rounded-[6px] border p-8 transition-colors"
    :class="selected ? 'border-foreground' : 'border-hairline hover:border-hairline-strong'"
    :data-selected="selected ? 'true' : 'false'"
    @click="emit('select')"
  >
    <div class="flex items-baseline justify-between gap-3">
      <h3 class="t-heading-m">{{ name }}</h3>
      <!-- 「最受欢迎」是运营标签，固定在 pro20；和「当前选中」是两件事，不再共用描边 -->
      <span v-if="popular" class="t-caption uppercase text-muted-foreground">
        {{ t('home.plans.popular') }}
      </span>
    </div>
    <p class="t-body mt-1 text-muted-foreground">{{ tagline }}</p>

    <ul class="mt-6 space-y-2.5">
      <li v-for="benefit in benefits" :key="benefit" class="t-body flex gap-2">
        <Check class="mt-1 h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        <span>{{ benefit }}</span>
      </li>
    </ul>

    <div class="mt-auto pt-8">
      <!-- 本期没有可售价格位：不编数字，只指向商品页 -->
      <p class="t-caption text-muted-foreground">{{ t('home.plans.priceTbd') }}</p>
      <Button v-if="selected" variant="default" size="2xl" as-child class="mt-3 w-full">
        <RouterLink to="/products">{{ t('home.plans.cta') }}</RouterLink>
      </Button>
      <Button v-else variant="outline" size="2xl" class="mt-3 w-full" @click.stop="emit('select')">
        {{ t('home.plans.select') }}
      </Button>
    </div>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { Check } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'

defineProps<{
  name: string
  tagline: string
  benefits: string[]
  popular?: boolean
  /** 是否为当前选中的订阅方案 */
  selected?: boolean
}>()

const emit = defineEmits<{
  select: []
}>()

const { t } = useI18n()
</script>