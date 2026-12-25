<template>
  <div class="flex flex-col gap-2">
    <h2 class="t-heading-l">{{ title }}</h2>
    <p v-if="description" class="t-body text-muted-foreground">{{ description }}</p>
  </div>
</template>

<script setup lang="ts">
// 区块标题 + 描述。全站没有需要右侧动作的标题，所以不设 #action 槽（加了就是死 API）。
defineProps<{
  title: string
  description?: string
}>()
</script>