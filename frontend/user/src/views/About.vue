<template>
  <div
    class="min-h-screen bg-background pb-16 pt-24 text-foreground">
    <div class="container mx-auto px-4 max-w-4xl">
      <div class="mb-6">
        <h1 class="text-[28px] font-bold md:text-[40px]">{{ heroTitle }}</h1>
        <p
          class="mt-2 max-w-2xl text-[17px] leading-relaxed text-muted-foreground">
          {{ heroSubtitle }}
        </p>
      </div>

      <div class="theme-float rounded-[6px] bg-card p-5 md:rounded-[6px] md:p-10">

        <div v-if="hasIntroduction" class="mb-10">
          <p class="text-muted-foreground text-lg leading-relaxed whitespace-pre-line">
            {{ introductionText }}
          </p>
        </div>

        <div v-if="hasServices" class="mb-10">
          <h2 v-if="servicesTitle" class="mb-4 text-[17px] font-bold">
            {{ servicesTitle }}
          </h2>
          <div class="grid grid-cols-1 gap-2 md:grid-cols-2">
            <div
              v-for="(service, index) in serviceItems"
              :key="`about-service-${index}`"
              class="flex items-start gap-3 rounded-2xl bg-secondary/60 p-4">
              <Check class="mt-0.5 h-5 w-5 shrink-0" :stroke-width="2.5" />
              <span class="text-muted-foreground">{{ service }}</span>
            </div>
          </div>
        </div>

        <div>
          <h2 v-if="contactTitle" class="mb-4 text-[17px] font-bold">
            {{ contactTitle }}
          </h2>
          <p v-if="contactText" class="text-muted-foreground mb-8 whitespace-pre-line">
            {{ contactText }}
          </p>
          <div class="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <button type="button"
              class="flex items-center justify-center gap-3 rounded-2xl bg-secondary px-6 py-4 text-foreground transition-colors hover:bg-foreground hover:text-background"
              @click="openDialog('qq')">
              <QqIcon class="w-6 h-6 text-muted-foreground" />
              <span class="font-semibold">{{ t('contactQr.qq') }}</span>
            </button>
            <button type="button"
              class="flex items-center justify-center gap-3 rounded-2xl bg-secondary px-6 py-4 text-foreground transition-colors hover:bg-foreground hover:text-background"
              @click="openDialog('xhs')">
              <XhsIcon class="w-6 h-6 text-muted-foreground" />
              <span class="font-semibold">{{ t('contactQr.xhs') }}</span>
            </button>
            <a v-if="contactConfig?.email" :href="`mailto:${contactConfig.email}`"
              class="flex items-center justify-center gap-3 rounded-2xl bg-secondary px-6 py-4 text-foreground transition-colors hover:bg-foreground hover:text-background">
              <Mail class="w-6 h-6 text-warning" />
              <span class="font-semibold">{{ t('footer.email') }}</span>
            </a>
            <a v-if="contactConfig?.support_url" :href="contactConfig.support_url"
              :target="contactConfig.support_url.startsWith('https://') ? '_blank' : undefined" rel="noopener noreferrer"
              class="flex items-center justify-center gap-3 rounded-2xl bg-secondary px-6 py-4 text-foreground transition-colors hover:bg-foreground hover:text-background">
              <Headphones class="w-6 h-6 text-info" />
              <span class="font-semibold">{{ t('footer.supportUrl') }}</span>
            </a>
          </div>
        </div>
      </div>
    </div>
  </div>
  <ContactQrDialog v-model="dialogOpen" :channel="dialogChannel" />
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Check, Mail, Headphones } from 'lucide-vue-next'
import { useAbout } from '../composables/useAbout'
import ContactQrDialog from '../components/ContactQrDialog.vue'
import { QqIcon, XhsIcon } from '../components/ContactIcons'

const { t } = useI18n()

const {
  contactConfig, heroTitle, heroSubtitle, introductionText, servicesTitle, contactTitle, contactText,
  serviceItems, hasIntroduction, hasServices,
} = useAbout()

const dialogOpen = ref(false)
const dialogChannel = ref<'qq' | 'xhs'>('qq')
const openDialog = (channel: 'qq' | 'xhs') => {
  dialogChannel.value = channel
  dialogOpen.value = true
}
</script>
