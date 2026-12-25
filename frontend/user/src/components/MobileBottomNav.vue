<template>
  <nav class="lg:hidden fixed bottom-0 left-0 right-0 z-40 border-t border-hairline bg-[var(--ui-bg-page)] theme-safe-bottom">
    <div class="flex items-stretch h-14">
      <router-link
        v-for="item in navItems"
        :key="item.path"
        :to="item.path"
        class="flex min-h-[44px] flex-1 flex-col items-center justify-center gap-0.5 text-xs transition-colors"
        :class="isActive(item.path) ? 'text-foreground font-semibold' : 'text-muted-foreground'"
      >
        <!-- Home -->
        <Home v-if="item.icon === 'home'" class="w-5 h-5" />
        <!-- Me -->
        <User v-else-if="item.icon === 'me'" class="w-5 h-5" />
        <span>{{ t(item.label) }}</span>
      </router-link>
    </div>
  </nav>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Home, User } from 'lucide-vue-next'
import { useUserAuthStore } from '../stores/userAuth'

const route = useRoute()
const { t } = useI18n()
const userAuthStore = useUserAuthStore()

const navItems = computed(() => [
  { path: '/', icon: 'home', label: 'bottomNav.home' },
  { path: userAuthStore.isAuthenticated ? '/me' : '/auth/login', icon: 'me', label: 'bottomNav.me' },
])

const isActive = (path: string) => {
  if (path === '/') return route.path === '/'
  return route.path.startsWith(path)
}
</script>
