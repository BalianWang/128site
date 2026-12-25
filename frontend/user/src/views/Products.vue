<template>
  <div class="products-page min-h-screen bg-background pb-16 pt-24 text-foreground">
    <div class="container mx-auto px-4 pb-8">
      <h1 class="t-display">{{ heading }}</h1>
    </div>
    <ProductCatalog home-route-name="products" @category-name="seoCategoryName = $event" />
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { usePageSeo } from '../composables/usePageSeo'
import ProductCatalog from '../components/ProductCatalog.vue'

const { t } = useI18n()
const route = useRoute()

const seoCategoryName = ref('')
// 分类页用当前分类名，列表页用「商品中心」：替代原来的 sr-only 标题
const heading = computed(() => seoCategoryName.value || t('nav.products'))
usePageSeo({
  canonicalPath: () => route.path,
  title: () => {
    if (route.name === 'category-products') {
      return seoCategoryName.value || t('nav.products')
    }
    return t('nav.products')
  },
})
</script>
