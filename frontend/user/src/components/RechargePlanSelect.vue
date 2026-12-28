<script setup lang="ts">
/**
 * 充值页的套餐选择器：一个像表单字段的触发器 + 一个 listbox 面板。
 *
 * 为什么不用四张平铺卡：四档平铺在桌面端占满一行、在 375 上要滚三屏才能看到
 * 「联系方式」，而且套餐这种东西买家一次只买一档，单选语义用 select 更诚实。
 * 首页四张方案卡保持平铺不动（那是"挑档位"，信息密度本来就该高）。
 *
 * 可访问性走 ARIA combobox + listbox 组合（不是 native <select>）：
 * 焦点始终留在触发器上，用 aria-activedescendant 指向高亮项，
 * 上下键/Home/End 移动、Enter 选中、Esc 关闭不改选择、Tab 关闭并正常移走。
 */
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Check, ChevronDown } from 'lucide-vue-next'
import type { RechargePlanItem } from '../api'
import { planAvailability } from '../constants/plans'

const props = defineProps<{
  plans: RechargePlanItem[]
  selectedId: string | null
  /** 「选择套餐」那行标题的 id：触发器的可访问名由它提供，避免重复念一遍文案。 */
  labelId: string
  disabled?: boolean
}>()

const emit = defineEmits<{ (e: 'select', plan: RechargePlanItem): void }>()

const { t } = useI18n()

const open = ref(false)
const activeIndex = ref(0)
const root = ref<HTMLElement | null>(null)
const trigger = ref<HTMLButtonElement | null>(null)

const listId = 'recharge-plan-listbox'
const optionId = (index: number) => `recharge-plan-option-${props.plans[index]?.sku_id ?? index}`

const selectedPlan = computed<RechargePlanItem | null>(
  () => props.plans.find((plan) => plan.sku_id === props.selectedId) ?? null,
)
const selectedIndex = computed(() =>
  props.plans.findIndex((plan) => plan.sku_id === props.selectedId),
)
const activeId = computed(() =>
  open.value && props.plans[activeIndex.value] ? optionId(activeIndex.value) : undefined,
)

/**
 * 库存三态：in 不出标记、out 出「售罄」、unknown 出「库存待确认」。
 * 这里刻意用短标（gptRecharge.stockSoldOut）而不是首页卡片那句「该套餐暂时无库存」：
 * 四行同样一句长句在窄面板里会变成一列灰药丸，短标才扫得动。
 */
const stockState = (plan: RechargePlanItem) => planAvailability(plan.available)
const stockLabel = (plan: RechargePlanItem): string => {
  const state = stockState(plan)
  if (state === 'out') return t('gptRecharge.stockSoldOut')
  if (state === 'unknown') return t('gptRecharge.stockUnknown')
  return ''
}

const openPanel = () => {
  if (props.disabled || !props.plans.length) return
  open.value = true
  // 展开时高亮停在当前档；没选过就停在第一档
  activeIndex.value = selectedIndex.value >= 0 ? selectedIndex.value : 0
}

const closePanel = (refocus = true) => {
  if (!open.value) return
  open.value = false
  if (refocus) void nextTick(() => trigger.value?.focus())
}

const choose = (plan: RechargePlanItem) => {
  emit('select', plan)
  closePanel()
}

const moveActive = (delta: number) => {
  const count = props.plans.length
  if (!count) return
  // 不循环：到顶/到底就停住，符合 listbox 的常规预期（避免"按到底突然跳回第一项"）
  activeIndex.value = Math.min(count - 1, Math.max(0, activeIndex.value + delta))
}

const onKeydown = (event: KeyboardEvent) => {
  if (props.disabled) return
  const key = event.key
  if (!open.value) {
    if (key === 'ArrowDown' || key === 'ArrowUp' || key === 'Enter' || key === ' ') {
      event.preventDefault()
      openPanel()
    }
    return
  }
  switch (key) {
    case 'ArrowDown':
      event.preventDefault()
      moveActive(1)
      return
    case 'ArrowUp':
      event.preventDefault()
      moveActive(-1)
      return
    case 'Home':
      event.preventDefault()
      activeIndex.value = 0
      return
    case 'End':
      event.preventDefault()
      activeIndex.value = Math.max(0, props.plans.length - 1)
      return
    case 'Enter':
    case ' ': {
      event.preventDefault()
      const plan = props.plans[activeIndex.value]
      if (plan) choose(plan)
      return
    }
    case 'Escape':
      event.preventDefault()
      event.stopPropagation()
      closePanel()
      return
    case 'Tab':
      // 不拦默认行为：让焦点按正常顺序离开，但面板要收起来
      closePanel(false)
      return
    default:
  }
}

/** 点到面板外收起：用 pointerdown 而不是 click，按下即收起，不等抬手。 */
const onDocumentPointerDown = (event: PointerEvent | MouseEvent) => {
  const target = event.target as Node | null
  if (target && root.value?.contains(target)) return
  closePanel(false)
}

watch(open, (isOpen) => {
  if (typeof document === 'undefined') return
  if (isOpen) document.addEventListener('pointerdown', onDocumentPointerDown, true)
  else document.removeEventListener('pointerdown', onDocumentPointerDown, true)
})

// 目录重取后当前档可能整条消失：面板若开着，高亮退回到第一档，别指向不存在的项
watch(
  () => props.plans.length,
  () => {
    if (!open.value) return
    activeIndex.value = Math.min(activeIndex.value, Math.max(0, props.plans.length - 1))
  },
)

onBeforeUnmount(() => {
  if (typeof document !== 'undefined') {
    document.removeEventListener('pointerdown', onDocumentPointerDown, true)
  }
})
</script>

<template>
  <div ref="root" class="relative">
    <!--
      触发器必须读作「表单里的一个字段」：高度、圆角、描边、字号都与上面那个联系方式输入框同族，
      只有 hover/展开时描边加深一档 + 焦点环。别做成一坨墨色大按钮——它不是这个页面的主操作。
      aria-controls 只在展开时给：面板是 v-if 挂载，收起时不渲染 listbox，别留悬空的 id 引用。
    -->
    <button
      ref="trigger"
      type="button"
      role="combobox"
      aria-haspopup="listbox"
      :aria-expanded="open ? 'true' : 'false'"
      :aria-controls="open ? listId : undefined"
      :aria-activedescendant="activeId"
      :aria-labelledby="labelId"
      :disabled="disabled"
      class="flex h-11 w-full items-center gap-2 rounded-md border border-input bg-transparent px-3 text-left text-sm shadow-sm transition-colors hover:border-hairline-strong focus-visible:border-foreground/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-foreground/10 disabled:cursor-not-allowed disabled:opacity-50"
      :class="open ? 'border-foreground/40 ring-2 ring-foreground/10' : ''"
      @click="open ? closePanel() : openPanel()"
      @keydown="onKeydown"
    >
      <template v-if="selectedPlan">
        <span class="min-w-0 flex-1 truncate font-semibold">{{ selectedPlan.name || selectedPlan.sku_code }}</span>
        <span
          v-if="stockLabel(selectedPlan)"
          class="shrink-0 whitespace-nowrap rounded-full border border-hairline px-2 py-0.5 text-[11px] font-medium text-muted-foreground"
        >
          {{ stockLabel(selectedPlan) }}
        </span>
        <span class="shrink-0 whitespace-nowrap tabular-nums text-muted-foreground">
          {{ selectedPlan.price }}
          <span class="text-xs">{{ selectedPlan.currency }}</span>
        </span>
      </template>
      <span v-else class="min-w-0 flex-1 truncate text-muted-foreground">{{ t('gptRecharge.selectPlan') }}</span>
      <ChevronDown
        class="h-4 w-4 shrink-0 text-muted-foreground transition-transform"
        :class="open ? 'rotate-180' : ''"
        aria-hidden="true"
      />
    </button>

    <!--
      面板是浮层：脱离文档流压在下方卡片之上（z-30），所以卡片裁不到它；
      底色用 bg-card、描边用发丝线，圆角与卡片同族（rounded-2xl = 16px，不用带方括号的字面量，避开 classic 半径守卫），投影只用来"离开纸面一点点"。
    -->
    <div
      v-if="open"
      class="absolute left-0 right-0 z-30 mt-2 overflow-hidden rounded-2xl border border-hairline bg-card shadow-lg"
    >
      <ul :id="listId" role="listbox" :aria-label="t('gptRecharge.plansTitle')" class="max-h-72 overflow-y-auto p-1.5">
        <li
          v-for="(plan, index) in plans"
          :id="optionId(index)"
          :key="plan.sku_id"
          role="option"
          :aria-selected="plan.sku_id === selectedId ? 'true' : 'false'"
          class="flex cursor-pointer items-center gap-2 rounded-[10px] px-2.5 py-2.5 text-sm transition-colors"
          :class="index === activeIndex ? 'bg-foreground/[0.04]' : 'hover:bg-foreground/[0.04]'"
          @click="choose(plan)"
          @mouseenter="activeIndex = index"
        >
          <!-- 选中标记只留一个勾：不再叠加整行加粗或高亮底色 -->
          <span class="grid h-4 w-4 shrink-0 place-items-center" aria-hidden="true">
            <Check v-if="plan.sku_id === selectedId" class="h-3.5 w-3.5" />
          </span>
          <span class="min-w-0 flex-1 truncate">{{ plan.name || plan.sku_code }}</span>
          <span
            v-if="stockLabel(plan)"
            class="shrink-0 whitespace-nowrap rounded-full border border-hairline px-2 py-0.5 text-[11px] font-medium text-muted-foreground"
          >
            {{ stockLabel(plan) }}
          </span>
          <span class="shrink-0 whitespace-nowrap tabular-nums text-muted-foreground">
            {{ plan.price }}
            <span class="text-xs">{{ plan.currency }}</span>
          </span>
        </li>
      </ul>
    </div>
  </div>
</template>