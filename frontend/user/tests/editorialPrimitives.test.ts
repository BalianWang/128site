import assert from 'node:assert/strict'
import test from 'node:test'
import { buttonVariants } from '../src/components/ui/button/variants.ts'
import { cn } from '../src/lib/utils.ts'
import { join } from 'node:path'
import { readSource, srcDir, walkByExt } from './helpers/fsWalk.ts'

const uiComponents = () => walkByExt(join(srcDir(), 'components/ui'), ['.vue', '.ts'])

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

test('no primitive anywhere paints a second focus ring', () => {
  // 守卫原来只覆盖 button/input/textarea，checkbox/switch/select 的 ring-ring + ring-[3px]
  // 就在网外漏成了「全局 outline + 蓝色 ring」双焦点
  const offenders = uiComponents().filter((f) => /ring-ring|ring-\[3px\]|ring-offset/.test(readSource(f)))
  assert.deepEqual(offenders, [])
})

test('ui/ primitives really are in the focus-ring sweep', () => {
  const scanned = uiComponents()
  for (const name of ['checkbox/Checkbox.vue', 'switch/Switch.vue', 'select/SelectTrigger.vue']) {
    assert.ok(scanned.some((f) => f.endsWith(name)), `${name} missing from the focus-ring sweep`)
  }
})

test('status badges use the *-soft token, not a fixed translucent tint', () => {
  // bg-danger/10 在暗色下拿不到令牌的 16% 浅底；必须走 --ui-*-soft
  const badge = readSource(new URL('../src/components/ui/badge/index.ts', import.meta.url))
  for (const tone of ['danger', 'success', 'warning', 'info']) {
    assert.match(badge, new RegExp(`bg-${tone}-soft`), `${tone} badge still hardcodes a tint`)
  }
  assert.match(badge, /bg-primary-soft/)
  assert.doesNotMatch(badge, /bg-(danger|destructive|success|warning|info)\/10/)
})
