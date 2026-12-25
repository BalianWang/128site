import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

test('design page is dev-only and lazily loaded', () => {
  const main = read(new URL('../src/main.ts', import.meta.url))
  assert.match(main, /if \(import\.meta\.env\.DEV\)/)
  assert.match(main, /path:\s*['"]\/design['"]/)
  assert.match(main, /_design\.vue/)
})

test('design page covers every section the spec lists', () => {
  const page = read(new URL('../src/views/_design.vue', import.meta.url))
  for (const id of ['tokens', 'type', 'buttons', 'inputs', 'cards', 'plans', 'cover']) {
    assert.ok(page.includes(`id="${id}"`), `missing section #${id}`)
  }
})