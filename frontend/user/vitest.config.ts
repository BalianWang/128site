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
    coverage: {
      provider: 'v8',
      reporter: ['text', 'json-summary'],
      reportsDirectory: 'coverage',
      include: ['src/api/gptRecharge.ts', 'src/constants/plans.ts'],
      // 纯逻辑测试由 Node test runner 执行；test:coverage 会按文件分别设置
      // 90% 阈值。这里只生成 DOM 集成测试的补充覆盖率，避免把仅由 node:test
      // 覆盖的分支误判为 DOM 套件未覆盖。
      thresholds: {
        lines: 0,
        branches: 0,
        functions: 0,
        statements: 0,
      },
    },
  },
})