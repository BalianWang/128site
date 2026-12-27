<template>
  <Teleport to="body">
    <div
      v-if="modelValue"
      class="fixed inset-0 z-[60] flex items-center justify-center p-4"
    >
      <div
        class="fixed inset-0 bg-foreground/40 backdrop-blur-sm"
        aria-hidden="true"
        @click="close"
      />
      <div
        ref="panelRef"
        role="dialog"
        aria-modal="true"
        :aria-labelledby="titleId"
        class="relative z-10 max-h-[calc(100dvh-64px)] w-[calc(100vw-32px)] max-w-[360px] overflow-y-auto rounded-2xl border border-border bg-card p-5"
        @click.stop
      >
        <div class="flex items-start justify-between gap-3">
          <!-- 标题左侧真实品牌图标（24px）：与标题基线（行盒中线）对齐，纯装饰不参与朗读 -->
          <div class="flex min-w-0 items-center gap-2">
            <QqGlyph v-if="channel === 'qq'" class="h-6 w-auto shrink-0" />
            <template v-else>
              <XhsGlyph class="h-6 w-6 shrink-0 dark:hidden" />
              <XhsGlyphDark class="hidden h-6 w-6 shrink-0 dark:block" />
            </template>
            <h2 :id="titleId" class="text-base font-semibold text-foreground">
              {{ titleText }}
            </h2>
          </div>
          <button
            ref="closeBtnRef"
            type="button"
            :aria-label="t('contactQr.close')"
            class="-mr-1 -mt-1 grid h-8 w-8 flex-none place-items-center rounded-[6px] text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground"
            @click="close"
          >
            <X class="h-4 w-4" />
          </button>
        </div>

        <div class="mt-4 flex justify-center rounded-[14px] border border-hairline p-4">
          <img
            :src="qrSrc"
            :alt="altText"
            loading="lazy"
            decoding="async"
            draggable="false"
            class="mx-auto block h-auto w-full max-w-[240px] object-contain"
          />
        </div>

        <p class="mt-4 text-sm leading-relaxed text-muted-foreground">{{ hintText }}</p>

        <template v-if="channel === 'qq'">
          <div class="mt-4 flex justify-center">
            <button
              type="button"
              class="inline-flex h-10 items-center gap-2 rounded-full border border-hairline bg-surface-soft px-5 text-sm font-medium text-foreground transition-colors hover:text-foreground"
              @click="copyLink"
            >
              {{ copied ? t('contactQr.qqCopied') : t('contactQr.qqCopy') }}
            </button>
          </div>
          <p class="mt-3 select-all break-all font-mono text-[11px] leading-relaxed text-muted-foreground">
            {{ qqLink }}
          </p>
        </template>
      </div>
    </div>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { X } from 'lucide-vue-next'
import { QqGlyph, XhsGlyph, XhsGlyphDark } from './BrandIcons'
import qqQr from '@/assets/contact/qq-service.webp'
import xhsQr from '@/assets/contact/xiaohongshu.jpg'

const props = defineProps<{
  modelValue: boolean
  channel: 'qq' | 'xhs'
}>()

const emit = defineEmits<{
  'update:modelValue': [value: boolean]
}>()

const { t } = useI18n()

const qqLink = 'https://qm.qq.com/q/NcvsKbyvIW'
const titleId = 'contact-qr-dialog-title'

const panelRef = ref<HTMLElement | null>(null)
const closeBtnRef = ref<HTMLButtonElement | null>(null)
const copied = ref(false)

let triggerEl: HTMLElement | null = null
let prevOverflow = ''
let copyTimer: number | undefined

const qrSrc = computed(() => (props.channel === 'qq' ? qqQr : xhsQr))
const titleText = computed(() => t(props.channel === 'qq' ? 'contactQr.qqTitle' : 'contactQr.xhsTitle'))
const hintText = computed(() => t(props.channel === 'qq' ? 'contactQr.qqHint' : 'contactQr.xhsHint'))
const altText = computed(() => t(props.channel === 'qq' ? 'contactQr.qqAlt' : 'contactQr.xhsAlt'))

const close = () => {
  emit('update:modelValue', false)
}

const focusableElements = (): HTMLElement[] => {
  const panel = panelRef.value
  if (!panel) return []
  return Array.from(
    panel.querySelectorAll<HTMLElement>(
      'button, a[href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
    ),
  )
}

const onKeydown = (e: KeyboardEvent) => {
  if (e.key === 'Escape') {
    e.preventDefault()
    close()
    return
  }
  if (e.key !== 'Tab') return

  const focusables = focusableElements()
  if (focusables.length === 0) {
    e.preventDefault()
    return
  }
  const first = focusables[0] as HTMLElement
  const last = focusables[focusables.length - 1] as HTMLElement
  const active = document.activeElement
  const inside = !!panelRef.value?.contains(active)
  if (e.shiftKey) {
    if (!inside || active === first) {
      e.preventDefault()
      last.focus()
    }
  } else if (!inside || active === last) {
    e.preventDefault()
    first.focus()
  }
}

const releaseScroll = () => {
  document.body.style.overflow = prevOverflow
  prevOverflow = ''
}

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

const copyLink = async () => {
  let ok = false
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(qqLink)
      ok = true
    }
  } catch {
    ok = false
  }
  if (!ok) {
    ok = legacyCopy(qqLink)
  }
  if (ok) {
    copied.value = true
    window.clearTimeout(copyTimer)
    copyTimer = window.setTimeout(() => {
      copied.value = false
    }, 1600)
  }
}

watch(
  () => props.modelValue,
  async (open) => {
    if (open) {
      triggerEl = document.activeElement as HTMLElement | null
      prevOverflow = document.body.style.overflow
      document.body.style.overflow = 'hidden'
      document.addEventListener('keydown', onKeydown)
      await nextTick()
      closeBtnRef.value?.focus()
    } else {
      releaseScroll()
      document.removeEventListener('keydown', onKeydown)
      triggerEl?.focus?.()
      triggerEl = null
    }
  },
)

onUnmounted(() => {
  window.clearTimeout(copyTimer)
  document.removeEventListener('keydown', onKeydown)
  releaseScroll()
})
</script>
