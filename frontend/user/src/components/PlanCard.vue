<template>
  <!-- 四张卡构成一个单选组：点卡片任意处或底部按钮都能切换选中，只有选中卡带墨色描边 -->
  <div
    class="flex h-full cursor-pointer flex-col rounded-[6px] border p-7 transition-colors"
    :class="selected ? 'border-foreground' : 'border-hairline hover:border-hairline-strong'"
    :data-selected="selected ? 'true' : 'false'"
    @click="emit('select')"
  >
    <div class="flex items-baseline justify-between gap-3">
      <span class="t-label text-muted-foreground">{{ name }}</span>
      <!-- 「最受欢迎」是运营标签，固定在 Pro 100；和「当前选中」是两件事，不共用描边 -->
      <span v-if="popular" class="t-caption uppercase text-muted-foreground">
        {{ t('home.plans.popular') }}
      </span>
    </div>

    <p class="t-heading-m mt-4">{{ title }}</p>
    <p class="t-body mt-1 text-muted-foreground">{{ tagline }}</p>

    <!-- 版式照官方套餐卡：按钮紧跟方案描述，价位在其下，权益列表收尾 -->
    <div class="mt-5">
      <Button v-if="selected" variant="default" size="2xl" as-child class="w-full">
        <RouterLink to="/products">{{ t('home.plans.cta') }}</RouterLink>
      </Button>
      <Button v-else variant="outline" size="2xl" class="w-full" @click.stop="emit('select')">
        {{ t('home.plans.select') }}
      </Button>
    </div>

    <p class="t-heading-l mt-5">
      {{ price }}<span class="t-caption ml-1.5 align-baseline text-muted-foreground">{{ t('home.plans.perMonth') }}</span>
    </p>

    <ul class="mt-5 space-y-3">
      <li v-for="benefit in benefits" :key="benefit.text" class="t-body flex items-start gap-2.5">
        <component :is="benefit.icon ?? Check" class="mt-[3px] h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        <span>{{ benefit.text }}</span>
      </li>
    </ul>
  </div>
</template>

<script setup lang="ts">
import type { Component } from 'vue'
import { useI18n } from 'vue-i18n'
import { Check } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'

defineProps<{
  /** 套餐名，如 Plus / Pro 100 */
  name: string
  /** 方案一句话定位，如 前沿智能 */
  title: string
  /** 定位的补充说明 */
  tagline: string
  /** 已格式化的月费，含币种符号，由页面按档位传入 */
  price: string
  benefits: { text: string; icon?: Component }[]
  popular?: boolean
  /** 是否为当前选中的订阅方案 */
  selected?: boolean
}>()

const emit = defineEmits<{
  select: []
}>()

const { t } = useI18n()
</script>