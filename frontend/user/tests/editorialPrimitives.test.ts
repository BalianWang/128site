import assert from 'node:assert/strict'
import test from 'node:test'
import { buttonVariants } from '../src/components/ui/button/variants.ts'
import { cn } from '../src/lib/utils.ts'
import { readSource } from './helpers/fsWalk.ts'

test('button gains xl / 2xl without touching existing sizes', () => {
  assert.match(buttonVariants({ size: 'xl' }), /h-12/)
  assert.match(buttonVariants({ size: '2xl' }), /h-13/)
  assert.match(buttonVariants({ size: 'default' }), /h-9/)
  assert.match(buttonVariants({ size: 'lg' }), /h-10/)
})

test('base class keeps rounded-md; pill comes from the classic scope', () => {
  assert.match(buttonVariants(), /rounded-md/)
  assert.doesNotMatch(buttonVariants(), /rounded-full/)
})

test('outline variant uses the control border for 3:1 contrast', () => {
  assert.match(buttonVariants({ variant: 'outline' }), /border-\[color:var\(--ui-border-control\)\]/)
})

test('primitives do not paint a second focus ring', () => {
  // 全局 outline 已经压过 ring 工具，留着只会出现「墨环 + 蓝描边」双焦点
  assert.doesNotMatch(buttonVariants(), /ring-1|ring-ring/)
  const input = readSource(new URL('../src/components/ui/input/Input.vue', import.meta.url))
  assert.doesNotMatch(input, /ring-1|ring-ring/)
})
test('input keeps default geometry and only pill gets the control border', () => {
  const input = readSource(new URL('../src/components/ui/input/Input.vue', import.meta.url))
  assert.match(input, /rounded-md/)
  assert.match(input, /border-input/)
  assert.match(input, /shape === 'pill'/)
  assert.match(input, /border-\[color:var\(--ui-border-control\)\]/)
  assert.doesNotMatch(input, /ring-1|ring-ring/)
})

test('textarea stays a plain 6px field', () => {
  const textarea = readSource(new URL('../src/components/ui/textarea/Textarea.vue', import.meta.url))
  assert.match(textarea, /border-input/)
  assert.doesNotMatch(textarea, /shape/)
})
test('pill shape actually wins over the base field classes', () => {
  // 只断言类名出现是不够的：必须确认 tailwind-merge 真的把冲突的 h-9 / rounded-md / border-input 去掉了
  const merged = cn('h-9 rounded-md border border-input px-3', 'h-14 rounded-full border-[color:var(--ui-border-control)] px-5')
  assert.match(merged, /h-14/)
  assert.match(merged, /rounded-full/)
  assert.doesNotMatch(merged, /\bh-9\b/)
  assert.doesNotMatch(merged, /rounded-md/)
  assert.doesNotMatch(merged, /border-input/)
})
