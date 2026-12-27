import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vitest/config'
import vue from '@vitejs/plugin-vue'

/**
 * 挂载级用例（tests-dom/）专用配置。
 * 纯逻辑用例仍走 `node --experimental-strip-types --test tests/*.test.ts`，
 * 两者由 package.json 的 `test` 串成一条命令，不需要记两套。
 */
export default defineConfig({
  plugins: [vue()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  test: {
    environment: 'happy-dom',
    include: ['tests-dom/**/*.test.ts'],
    restoreMocks: true,
  },
})