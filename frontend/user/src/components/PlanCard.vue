<template>
  <div class="flex h-full flex-col rounded-[6px] border p-8" :class="popular ? 'border-foreground' : 'border-hairline'">
    <div class="flex items-baseline justify-between gap-3">
      <span class="t-heading-m">{{ name }}</span>
      <span v-if="popular" class="t-caption uppercase tracking-wide text-muted-foreground">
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
      <Button variant="outline" size="2xl" as-child class="mt-3 w-full">
        <RouterLink to="/products">{{ t('home.plans.cta') }}</RouterLink>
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
}>()

const { t } = useI18n()
</script>