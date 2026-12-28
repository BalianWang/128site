<template>
  <!--
    单选组里的一张卡：整卡可点只是为了鼠标顺手，真正的控件是底部按钮
    （未选中「选择此方案」/ 选中「订阅」/ 选中且已售罄「联系客服补货」不可点），
    键盘与读屏走按钮，不额外造 role —— 卡片里已经有 RouterLink 和 Button，
    再声明 role="radio" 就成了 radio 套可交互元素。
    选中的是哪一档由按钮标签表达，可访问名里带上档位名，读屏不至于只念「订阅」。
    售罄档照样可以选中：不选中就永远看不到"联系客服补货"这个态。
  -->
  <div
    class="flex h-full cursor-pointer flex-col rounded-[6px] border p-7 transition-colors"
    :class="selected ? 'border-foreground' : 'border-hairline hover:border-hairline-strong'"
    @click="emit('select')"
  >
    <div class="flex items-baseline justify-between gap-3">
      <h3 class="t-label text-muted-foreground">{{ name }}</h3>
      <!-- 「最受欢迎」是运营标签，固定在推荐档；和「当前选中」是两件事，不共用描边 -->
      <span v-if="popular" class="t-caption uppercase text-muted-foreground">
        {{ t('home.plans.popular') }}
      </span>
    </div>

    <p class="t-heading-m mt-4">{{ title }}</p>
    <p class="t-body mt-1 text-muted-foreground">{{ tagline }}</p>

    <!-- 版式照官方套餐卡：按钮紧跟方案描述，价位在其下，权益列表收尾 -->
    <div class="mt-5">
      <!--
        选中 + 已知售罄：不给跳转入口，直接告诉买家去补货。这一态必须"真禁用"：
        disabled 挡鼠标与 Tab，aria-disabled 让读屏也念成不可用，可访问名里带上
        「当前无库存」，读屏不会只念一句"联系客服补货"。
        视觉上从墨色主按钮降级为 muted 描边（描边/文字都走 muted），别让点不动的按钮
        看起来像主操作；`disabled:opacity-100` 抵消基础变体给禁用态打的半透明，
        否则 muted 文字再叠一层会淡到看不清。
        `disabled:pointer-events-auto` 让 cursor-not-allowed 真的生效（基础变体默认
        pointer-events-none，鼠标会穿透到整卡、露出 pointer 手型并选中卡片），
        禁用的表单控件在浏览器里不派发 click，因此也不会触发任何请求或跳转。
      -->
      <Button
        v-if="soldOut && selected"
        variant="outline"
        size="2xl"
        class="w-full cursor-not-allowed border-hairline bg-transparent text-muted-foreground shadow-none hover:bg-transparent hover:text-muted-foreground disabled:pointer-events-auto disabled:opacity-100"
        disabled
        aria-disabled="true"
        :aria-label="t('common.planRestockAria', { name })"
        @click.stop
      >
        {{ t('common.planRestock') }}
      </Button>
      <Button v-else-if="selected" variant="default" size="2xl" as-child class="w-full">
        <!--
          订阅入口是充值页，不是商品中心：商品中心只卖 manual/auto 履约的普通商品，
          gpt_recharge 商品在那里加购会被 ErrFulfillmentInvalid 拒绝，点进去必然走不通。
          跳转目标（含把档位带进 query）由 planSubscribeTarget 统一给出。
        -->
        <RouterLink
          :to="planSubscribeTarget(planKey)"
          :aria-label="`${t('home.plans.cta')} · ${name}`"
          @click.stop
        >
          {{ t('home.plans.cta') }}
        </RouterLink>
      </Button>
      <Button
        v-else
        variant="outline"
        size="2xl"
        class="w-full"
        :aria-label="`${t('home.plans.select')} · ${name}`"
        @click.stop="emit('select')"
      >
        {{ t('home.plans.select') }}
      </Button>
    </div>

    <p class="t-heading-l mt-5">
      {{ price }}<span class="t-caption ml-1.5 align-baseline text-muted-foreground">{{ t('home.plans.perMonth') }}</span>
    </p>

    <ul class="mt-5 space-y-3">
      <li v-for="(benefit, index) in benefits" :key="index" class="t-body flex items-start gap-2.5">
        <component :is="benefit.icon ?? Check" class="mt-[3px] h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        <span>{{ benefit.text }}</span>
      </li>
    </ul>
  </div>
</template>

<script setup lang="ts">
import type { Component } from 'vue'
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { Check } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { planSubscribeTarget, type PlanAvailability, type PlanKey } from '../constants/plans'

const props = defineProps<{
  /** 档位 key，用于把选择带进购买链路（充值页按它预选） */
  planKey: PlanKey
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
  /**
   * 该档库存（来自充值目录的 available）。缺省 unknown = 未知，
   * 按钮照常是「订阅」，点击后由充值页的实时库存闸兜底。
   */
  availability?: PlanAvailability
}>()

const emit = defineEmits<{
  select: []
}>()

const { t } = useI18n()

/** 已知售罄：只有确认 available === 0 才算，unknown 不放这儿。 */
const soldOut = computed(() => props.availability === 'out')
</script>